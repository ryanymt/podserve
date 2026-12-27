// Package operator is podserve's v0.2 operator (docs/design/operator.md): the level-triggered
// reconcile of one ModelService (T14), the informer loop that drives it (T15), the TCP forwarder to
// the Gateway (D12), the HTTP responder behind the catch-all route (D19), and the readiness probe
// through the Gateway (D11).
//
// Spine file (P03 T10): types, constants, the Role, and the contract of each function. T14
// implements the reconcile in reconcile.go:
//
//	// Reconcile runs one pass for the ModelService name, exactly as operator.md's numbered steps
//	// say: read, the attempt, a stopped attempt, validate, plan, fetch, children, classify, route,
//	// and failing an attempt. It takes at most one step that changes something, writes the status
//	// only when it changed, and returns how soon to look again. It never blocks beyond one probe.
//	// An error is for the loop to log and retry (an API call that failed); a model's own failure is
//	// a Failed status, not an error.
//	func (r *Reconciler) Reconcile(ctx context.Context, name string) (Result, error)
//
// T15 implements the rest, in loop.go, forward.go, responder.go and probe.go:
//
//	// Run starts the informers (ModelServices, Deployments, Pods, Jobs, and the Gateway) and one
//	// worker over a rate-limited workqueue, enqueueing as operator.md "Runtime" says, until ctx ends.
//	func Run(ctx context.Context, r *Reconciler, informers dynamicinformer.DynamicSharedInformerFactory) error
//
//	// Forward accepts TCP connections on l until ctx ends, then closes l and returns nil. For each
//	// connection it calls target(): "" closes the connection at once and logs NoAddressLog at warn
//	// level; otherwise it dials target (HOST:PORT; the binary passes the Gateway's address + ":80")
//	// with a 10 s timeout and copies bytes both ways until either side closes (D12). A failed dial
//	// is logged and closes the connection.
//	func Forward(ctx context.Context, l net.Listener, target func() string, log *slog.Logger) error
//
//	// Responder is the HTTP handler behind the catch-all route: its answers are operator.md's table,
//	// word for word, each with ResponderHeader. models() lists the ModelServices it knows.
//	func Responder(models func() []Model) http.Handler
//
//	// HTTPProber is the Prober the binary uses: operator.md "The readiness probe", over client.
//	// address is the Gateway's address, optionally with :PORT (tests); the request goes to
//	// http://<address> plus the path, with the body, that platform.ReadyRequest gives for the model's kind
//	// (v0.5), Content-Type application/json, with a ProbeTimeout deadline.
//	func HTTPProber(client *http.Client) Prober
//
// P05 adds (docs/design/operator.md): how a start is recorded (D9), Ready after a streak of probes (D12),
// the start deadline's node grace (D13), the replica count and its floor (D15, D16), the sleep and the
// wake (idle.go; D5-D8), and the operator's own metrics (metrics.go; D10). The constants, reasons,
// messages and in-memory state they need are below.
//
// P06 adds (v0.4, docs/design/operator.md): the label pool (D16: the operator's own pod stands in a model's
// pool while the model has no Ready pod, and the sleep's five steps), the warm node's buffer (D6), and
// ModelCache (D7, D13). Spine file (P06 T3): the Role's new rules, the fields, constants, messages and the
// Launchers interface. T12 builds the label pool and the warm node (label.go, idle.go, reconcile.go,
// responder.go, probe.go); T13 builds ModelCache (modelcache.go, pkg/kube's report and fetch readers).
//
// P08 adds (v0.6, docs/design/operator.md "Adapters", "The responder"): the pass of a base's LoRA adapters and
// the responder's part of them. Spine file (P08 T3): the constants, the types, the fields and the Role. T10
// implements, in adapter.go and loop.go:
//
//	// AdaptersKey is the queue's key of a base's adapters: "adapters/" and the ModelService's name.
//	func AdaptersKey(base string) string
//
//	// ReconcileAdapters runs one pass for the adapters of the ModelService base, as operator.md's numbered steps
//	// say, and returns how soon to look again. As with Reconcile, an adapter's own failure is a status, not an error.
//	func (r *Reconciler) ReconcileAdapters(ctx context.Context, base string) (Result, error)
//
// and T11, in responder.go:
//
//	// WithAdapters has the responder know the adapters: it lists them, and answers a request naming one.
//	func WithAdapters(adapters func() []Adapter) ResponderOption
package operator

import (
	"context"
	"sync"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/gcp"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/profile"
)

// Result says when the loop should reconcile the same name again: 0 means not until something
// changes (an informer event), otherwise after RequeueAfter. Requeue true with RequeueAfter 0 means
// at once.
type Result struct {
	Requeue      bool
	RequeueAfter time.Duration
}

// Requeue intervals (operator.md).
const (
	RequeueNow     = 0 * time.Second  // with Requeue true: a new attempt, a fresh plan
	RequeueFetch   = 5 * time.Second  // caching, deploying, routing
	RequeueReady   = 30 * time.Second // a Ready model, a stop that failed, a platform not initialised
	RequeueRetry   = 1 * time.Second  // after deleting an old failed fetch Job
	DefaultTimeout = 30 * time.Minute // the start timeout when the annotation is missing or invalid
	ProbeTimeout   = 10 * time.Second
	CauseInterval  = time.Minute // between two autoscaler-log queries about the same event (D16, P05 V5)
	CauseWindow    = time.Hour   // how long before the event a query looks
	LogTailLines   = 20
)

// What P05 counts and waits for (operator.md; the numbers are T1's, P05 evidence/t1-spike).
const (
	// ReadyStreak probes in a row must reach the model, the last at least ReadyStreakSpan after the
	// first, before the model is Ready (D12): the load balancer's parts don't learn a route together,
	// and answers still flapped after four good ones in four seconds.
	ReadyStreak     = 4
	ReadyStreakSpan = 15 * time.Second
	// DrainStreak probes in a row must reach the responder, over DrainStreakSpan, before a model that
	// is going idle has no route left (D6).
	DrainStreak     = 4
	DrainStreakSpan = 15 * time.Second
	// DrainLimit ends a drain whose route never seems to go. The slowest seen took 5 min 54 s.
	DrainLimit = 10 * time.Minute
	// NodeGrace is the least time a start has left once its node has arrived (D13).
	NodeGrace = 15 * time.Minute
)

// The label pool and the sleep (v0.4, P06 D16; operator.md "The label pool", "Sleep"; the numbers are T1's).
const (
	// LabelStreak probes in a row must reach the model, the last at least LabelStreakSpan after the
	// first, while the label is on and a pod of the newest template is Ready, before the label comes off
	// (the route review's R5). The same numbers as ReadyStreak, counted on their own.
	LabelStreak     = 4
	LabelStreakSpan = 15 * time.Second
	// PoolWait is the sleep's wait from GoingIdle to the drain when this process has had an answer
	// through the model's pool within PoolMemory, PoolWaitNew otherwise: the load balancer took 12-25 s to
	// send to the operator in a zone the pool had used, and 104 s to more than 167 s in a new one.
	PoolWait    = 60 * time.Second
	PoolWaitNew = 300 * time.Second
	PoolMemory  = 6 * time.Hour
	// DrainAnswerLimit is how long after the drain the operator's answers may take to come (DrainStreak
	// of them over DrainStreakSpan) before the sleep is cancelled (step 5).
	DrainAnswerLimit = 60 * time.Second
	// PoolSweepInterval is how often the stray labels are swept, after the sweep at start (R4).
	PoolSweepInterval = 10 * time.Minute
)

// v0.4's log lines (operator.md "The label pool", "Sleep", "ModelCache"), word for word.
const (
	// LogNoPodName is logged once, at WARN, when the operator starts without POD_NAME.
	LogNoPodName = "POD_NAME is not set: the operator stands in no model's pool, and no model goes to sleep"
	// LogPoolSilent is logged at WARN, with the model, when a sleep is cancelled at step 5.
	LogPoolSilent = "the operator's answers through the model's pool didn't come after the drain; the model stays up"
	// LogSweepFailed is logged at WARN, with err, when a sweep of the pool's labels fails; the next one
	// tries again.
	LogSweepFailed = "sweeping the pool labels on the operator's pod"
	// LogNoModelCache is logged once, at WARN, when the cluster doesn't serve ModelCaches.
	LogNoModelCache = "this cluster has no ModelCache resource; run podserve init from v0.4 to install it: no cache is recorded"
	// LogModelCacheFailed is logged at WARN, with the model, the cache's name and err, when a ModelCache
	// can't be read or written. The pass goes on: the record is never a reason for a model to wait.
	LogModelCacheFailed = "recording the model's cache"
)

// Adapters (v0.6, P08; operator.md "Adapters").
const (
	// AdaptersKeyPrefix begins the queue's key of a base's adapters; no ModelService's name has a "/".
	AdaptersKeyPrefix = "adapters/"
	// RouterWait is how long a name is off a base's routes before anything counts on it: both router replicas follow a
	// change in 0.9 to 1.2 s (P08 T1).
	RouterWait = 5 * time.Second
	// LeaveLimit is how much longer a leaving adapter waits for its requests: the load balancer ends one at 300 s.
	LeaveLimit = 300 * time.Second
	// LoadRetry is how often a pod that couldn't load an adapter is asked again.
	LoadRetry = 5 * time.Minute
	// LogSyncFailed is logged at WARN, with the base's name in model and err, when a pod didn't take its list.
	LogSyncFailed = "sending a base's pods their adapters"
)

// Reasons the operator adds to v0.1's (docs/design/cli.md, waiting reasons).
const (
	ReasonRouteNotReady          = "RouteNotReady"
	ReasonPlatformNotInitialised = "PlatformNotInitialised"
	ReasonHubUnavailable         = "HubUnavailable"
	// ReasonGoingIdle is the reason of a Ready model that is going to sleep (P05 D6): the operator stands
	// in its pool and the sleep's steps run (v0.4, D16; until v0.3 its route was deleted). It is the only
	// record of that state, so that a restarted operator goes on with it.
	ReasonGoingIdle = "GoingIdle"
)

// Messages, word for word (operator.md).
const (
	MsgNoAddress    = "the gateway has no address yet"
	MsgResponderHit = "the gateway sent the request to podserve's responder (%d): no route to the model yet" // %d: the status
	MsgOtherStatus  = "the gateway answered %d"
	MsgTransport    = "the gateway didn't answer: %s"
	NoAddressLog    = "gateway podserve/podserve-gateway has no address yet"
	AddressLog      = "gateway podserve/podserve-gateway has an address" // once, when it comes back (P05)
	// MsgSettling is RouteNotReady's message while the probes reach the model and the streak isn't
	// complete (D12). It has no count, since a status that changes starts the next pass at once.
	MsgSettling  = "the gateway reaches the model; checking that it keeps reaching it"
	MsgGoingIdle = "no request for %s; going to sleep" // %s: spec.autoscaling.idleAfter as the (defaulted) spec has it
	// The responder's words for a model with minReplicas 0 (P05 D6, D7). %s: the served model name.
	MsgModelWaking    = "The model '%s' was asleep and is starting, which takes minutes; retry in a moment."
	MsgModelGoingIdle = "The model '%s' was going to sleep and stays up for this request; retry in a moment."
	// MsgModelNotReady is the responder's model_not_ready for any other deployed model (v0.4, the route
	// review's R14: through the pool a model being loaded is routed, so v0.3's "deployed but not routed yet"
	// is no longer true). %s: the served model name, then the phase (Pending when empty).
	MsgModelNotReady = "The model '%s' isn't ready to answer yet (phase %s); retry in a moment."
	// MsgNoCapacityBuffer is the Invalid failure of a model with a warm node on a cluster that doesn't serve
	// CapacityBuffers (v0.4, P06 D6), as step 4 words a problem: PATH: MESSAGE.
	MsgNoCapacityBuffer = "spec.autoscaling.warmNode: this cluster doesn't serve CapacityBuffers (autoscaling.x-k8s.io/v1beta1), which the warm node needs"
	CauseQuota          = " (autoscaler: a scale-up%s hit a quota; this model counts against %s in %s)" // %s: " in <ZONE>" or "", the metric, the region
	// CauseQuotaSpot is CauseQuota for a spot model (D16, D3; P03 T19 finding 5): the operator can't
	// read quota values, so it names both metrics. %s: " in <ZONE>" or "", the spot metric, the
	// region, the on-demand metric.
	CauseQuotaSpot   = " (autoscaler: a scale-up%s hit a quota; this model counts against %s in %s, or %s if the project has no preemptible quota)"
	CauseQuotaNoMetr = " (autoscaler: a scale-up%s hit a quota)"
	CauseNoCapacity  = " (autoscaler: no capacity for a scale-up%s)"
)

// Clock is injected so tests run without waiting.
type Clock interface {
	Now() time.Time
}

// Hubs builds the Hub client planning uses, with the HF token read from Secret Manager ("" for none).
type Hubs func(token string) modelservice.Hub

// Prober sends the readiness probe through the Gateway (D11, operator.md "The readiness probe").
type Prober interface {
	// Probe sends the request a model of kind answers (platform.ReadyRequest; "" is a text model; v0.5).
	Probe(ctx context.Context, address, kind, servedName string) ProbeResult
}

// ProbeResult is one probe's outcome. Reached is true only for HTTP 200 without ResponderHeader.
// Responder is true when the answer has ResponderHeader, whatever its value or status: the operator answered,
// through the catch-all or the model's pool (P05 D6; v0.4). Pool is true when that value is
// platform.ResponderPool: the operator answered through the model's pool (v0.4, D16). A timeout is neither:
// a busy model can keep a probe waiting longer than that. Message is RouteNotReady's message when not
// Reached (MsgResponderHit, MsgOtherStatus or MsgTransport, filled in).
type ProbeResult struct {
	Reached   bool
	Responder bool
	Pool      bool
	// Timeout (v0.4) is true when the request went out through the Gateway (written on a connection to it)
	// and no answer came before the deadline: a backend took it and kept it. The responder answers at once,
	// so that backend was a model pod, a busy one. Message is MsgTransport's. A connection that fails or is
	// refused isn't a timeout. T12 sets it (probe.go); the label's streak counts it (operator.md).
	Timeout bool
	Status  int // 0 for a transport error
	Message string
}

// Launchers is how the operator talks to its model pods' launchers on platform.LauncherPort (v0.4, P06
// D13, D16); *kube.HTTPLaunchers is the real one.
type Launchers interface {
	// Reports reads each pod's GET /report, in pods' order, under kube.LauncherDeadline.
	Reports(ctx context.Context, pods []unstructured.Unstructured) []kube.PodReport
	// Drain sends POST /drain to each pod (drain true) or POST /undrain (false); the error names the
	// first pod that failed. Every pod is asked.
	Drain(ctx context.Context, pods []unstructured.Unstructured, drain bool) error
}

// AdapterSyncer sends a base's pods the adapters they are to hold (v0.6, P08 D-114). It is an interface of its own, so
// that Launchers doesn't change; *kube.HTTPLaunchers is the real one (T9).
type AdapterSyncer interface {
	// SyncAdapters sends list, render.AdapterList's JSON, to POST /loras/sync of each pod's launcher, under
	// kube.LauncherDeadline; the error names the first pod that failed. Every pod is asked.
	SyncAdapters(ctx context.Context, pods []unstructured.Unstructured, list []byte) error
}

// Adapter is what the responder knows of one Adapter (v0.6).
type Adapter struct {
	Name       string // the Adapter's name
	ServedName string // spec.servedModelName, or the repo id when empty
	Base       string // spec.base, its ModelService's name
	Phase      v1alpha1.AdapterPhase
	Reason     string // status.reason
	Created    time.Time
}

// Model is what the responder knows of one ModelService (D19).
type Model struct {
	Name       string // the ModelService's name: what Requested and the metrics take
	ServedName string // spec.servedModelName, or the repo id when empty
	Phase      v1alpha1.Phase
	Reason     string // status.reason; ReasonGoingIdle for a model that is going to sleep
	// Start is the kind of the start under way: status.lastStart.kind while lastStart has no readyAt,
	// "" otherwise.
	Start   v1alpha1.StartKind
	Created time.Time
}

// Reconciler holds what Reconcile needs. Every field is required except Kube's Logs, Recorder, and
// PodMetrics, PodName and Launchers for models that never sleep. Kube's Discovery is v0.4's: without it
// the cluster serves no CapacityBuffer and no ModelCache.
type Reconciler struct {
	Kube    *kube.Client // its Logs field may be nil: a crash loop is then reported without its log
	GCP     gcp.API
	Hubs    Hubs
	Prober  Prober
	Clock   Clock
	Version string // podserve's version, for the fetch Job's PODSERVE_VERSION

	// PodMetrics reads the serving pods' vLLM metrics, for the idle check and the drain (P05 D5, D6).
	PodMetrics kube.PodMetrics
	// Recorder is told of each model's latest start, its wakes and its sleeps (P05 D10). nil: nobody is.
	Recorder Recorder

	// PodName is the operator's own pod, from POD_NAME (the downward API; v0.4, P06 D16): the label
	// pool's labels go on it. "" (a test, a local run): no label is patched and no model goes idle.
	PodName string
	// Launchers reads the model pods' launchers and drains them (v0.4, P06 D13, D16). nil: no report is
	// read and no model goes idle.
	Launchers Launchers

	// Syncer sends the pods their adapters (v0.6, P08). nil: the loop runs no adapters' pass.
	Syncer AdapterSyncer

	// adapters is what this process remembers of each base's adapters, by the base's name (v0.6). Only the loop's one
	// worker uses it; a new process starts with none, and only waits longer or checks again for it.
	adapters map[string]*adapterMemory

	// In-memory state, per process (operator.md): the plan of each attempt, keyed by
	// "<name>/<uid>/<generation>/<restartedAt>", and the last autoscaler query per model name, for
	// CauseInterval. Reconcile creates the maps on first use; mu guards all three.
	mu     sync.Mutex
	plans  map[string]plan
	causes map[string]causeMemo

	// cleaned holds the failed attempts whose gateway objects this process has deleted (operator.md,
	// step 3; P04 D2), keyed by attempt exactly as plans is, so a restarted model that fails again is
	// cleaned again. An attempt is added only once every delete has succeeded or found nothing to
	// delete, and never removed: step 3 then sends no request about those objects for it. A new
	// process starts empty and cleans every Failed model once, which is how a model that v0.2.0's
	// operator stopped gives its gateway objects back.
	cleaned map[string]bool

	// unscaled holds the attempts whose autoscaling objects this process has deleted (P05 D15), keyed
	// and kept as cleaned is: a model that doesn't scale out asks for them once per attempt.
	unscaled map[string]bool

	// memories is what this process remembers of each model between passes, by name (P05). Only the
	// loop's one worker uses it; a new process starts with none.
	memories map[string]*memory

	// requested holds when a client last asked for a model that was idle or going idle (Requested),
	// by name, until a pass has acted on it. The responder's goroutines write it, so it is read and
	// written under mu. enqueue is the loop's queue, set by Run; nil until then.
	requested map[string]time.Time
	enqueue   func(name string)

	// labels is what this process knows of the label pool's keys on its own pod, by model name (v0.4,
	// D16): true on, false off, absent unknown. A patch that went through, or the sweep's read, sets it;
	// a patch that failed makes it unknown. Guarded by mu.
	labels map[string]bool
	// pools holds, by model name, when this process last had an answer through the model's pool: a probe
	// answered with platform.ResponderPool, or a client's request the pool's responder answered
	// (PoolAnswered). The sleep waits PoolWait within PoolMemory of it, PoolWaitNew otherwise. forget
	// doesn't clear it. Guarded by mu.
	pools map[string]time.Time
	// buffers holds what this process knows of each model's warm-node buffer (D6), by name: true when it
	// may exist (this process applied it), false when it doesn't (a delete went through, or one found
	// nothing), absent unknown, which counts as may exist. Guarded by mu.
	buffers map[string]bool
	// served caches discovery's answer for a resource (CapacityBuffers, ModelCaches), once per process; a
	// discovery that failed is asked again by the next pass that needs it. Guarded by mu.
	served map[schema.GroupVersionResource]bool
	// cacheStarts holds, by model name, the start (lastStart.startedAt) whose ModelCache entry this
	// process has touched (T13, operator.md "ModelCache"). Guarded by mu.
	cacheStarts map[string]time.Time
	// noCacheLogged is set once LogNoModelCache has been logged: once per process. Guarded by mu.
	noCacheLogged bool
	// wants holds the label each model's running pass has decided (T12, label.go), by name, until Reconcile
	// applies it after a pass that returned no error. Guarded by mu.
	wants map[string]labelWant
}

// memory is what one process remembers of one model between passes. All of it may be lost: a restart
// only delays Ready or a sleep.
type memory struct {
	ready streak // the probes in a row that reached the model (D12)
	drain streak // the probes in a row that reached the responder (D6)
	// drainAt is when this process first saw the drain under way; zero when there is none.
	drainAt time.Time
	idle    idleClock
	// unread is true while the model's last metrics read had a pod that couldn't be read, so that the
	// WARN is logged once per change.
	unread bool

	// label is the label pool's own streak (v0.4, D16; the route review's R5): probes in a row that
	// reached the model while the label is on and a pod of the newest template is Ready.
	label streak
	// drainedAt is when this process told the launchers to drain (the sleep's step 4); zero before.
	drainedAt time.Time
	// finished is the finished-request sum at this process's first drain pass, if finishedSet, lowered
	// when the sum falls (a pod went or restarted): a sum above it cancels the drain (the sleep's step 3,
	// R11).
	finished    int64
	finishedSet bool

	// snap is the model's Pod snapshots as this process keeps them (v0.4, P06 T19; snapshot.go): what it has
	// seen frozen and since when, what it gave up and deleted, and the snapshot item it last wrote.
	snap snapshotMemory
}

// adapterMemory is what one process remembers of one base's adapters between passes (v0.6).
type adapterMemory struct {
	checks map[string]adapterCheck // the latest check of each Adapter, by its name
	// off is when this process first saw a leaving name off the base's routes, by served name.
	off map[string]time.Time
	// elsewhere is when this process last saw a name of this base's on another base's routes, by served name.
	elsewhere map[string]time.Time
	pushed    map[string]time.Time // the last push each pod took, by pod, adapter and restarted-at (pushAdapters)
}

// adapterCheck is one adapter's check (operator.md "Adapters", step 4). key is everything the answer depends on.
type adapterCheck struct {
	key           string
	adapter       profile.Adapter
	result        profile.AdapterResult
	code, message string // the refusal's, or HubUnavailable's; "" when the adapter passed
	// again is when to ask again after a Hub error; zero for an answer, which holds for as long as key does.
	again time.Time
}

// idleClock is how long a model has had nothing to do (D5). The zero value has seen nothing yet: the
// next reading starts it.
type idleClock struct {
	since time.Time // when something last moved
	total int64     // the Ready pods' finished requests, summed, at the last reading
}

// streak counts probes in a row with the same outcome.
type streak struct {
	n           int
	first, last time.Time
}

// add counts one more probe, at now.
func (s *streak) add(now time.Time) {
	if s.n == 0 {
		s.first = now
	}
	s.n, s.last = s.n+1, now
}

// done says whether the streak has at least n probes, the last at least span after the first.
func (s *streak) done(n int, span time.Duration) bool {
	return s.n >= n && s.last.Sub(s.first) >= span
}

// memoryOf is this process' memory of the model called name, made on first use.
func (r *Reconciler) memoryOf(name string) *memory {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.memories[name]
	if m == nil {
		m = &memory{}
		if r.memories == nil {
			r.memories = make(map[string]*memory)
		}
		r.memories[name] = m
	}
	return m
}

// serves says whether the cluster serves a resource (CapacityBuffers, ModelCaches), from discovery
// (Kube.Serves), asked once per process: the answer is kept in served. A discovery that fails is the
// caller's error and is asked again next time. T12 (the warm node's check) and T13 (ModelCache) both
// use it.
func (r *Reconciler) serves(gvr schema.GroupVersionResource) (bool, error) {
	r.mu.Lock()
	v, ok := r.served[gvr]
	r.mu.Unlock()
	if ok {
		return v, nil
	}
	v, err := r.Kube.Serves(gvr)
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.served == nil {
		r.served = map[schema.GroupVersionResource]bool{}
	}
	r.served[gvr] = v
	return v, nil
}

// forget drops everything this process remembers of the model called name between passes: for a new
// attempt, and for a model that is gone.
func (r *Reconciler) forget(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.memories, name)
	delete(r.requested, name)
}

// plan is one attempt's planning result, kept in memory (operator.md, step 5).
type plan struct {
	model  profile.Model
	result profile.Result
}

// Rules is the operator's Role in the podserve namespace: every verb on every kind it reads or
// writes, and no RBAC kinds (operator.md "What it watches and touches: the Role"). render turns it
// into the Role (T12); the reconcile tests check every action against it (T14).
var Rules = []rbacv1.PolicyRule{
	{APIGroups: []string{"podserve.dev"}, Resources: []string{"modelservices"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{"podserve.dev"}, Resources: []string{"modelservices/status"}, Verbs: []string{"get", "update", "patch"}},
	{APIGroups: []string{"podserve.dev"}, Resources: []string{"modelcaches"}, Verbs: []string{"get", "list", "watch", "create"}},
	{APIGroups: []string{"podserve.dev"}, Resources: []string{"modelcaches/status"}, Verbs: []string{"get", "update", "patch"}},
	{APIGroups: []string{"podserve.dev"}, Resources: []string{"adapters"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{"podserve.dev"}, Resources: []string{"adapters/status"}, Verbs: []string{"update"}},
	{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "watch", "patch", "delete"}},
	{APIGroups: []string{""}, Resources: []string{"pods/log"}, Verbs: []string{"get"}},
	{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"apps"}, Resources: []string{"deployments/scale"}, Verbs: []string{"get", "patch", "update"}},
	{APIGroups: []string{"apps"}, Resources: []string{"replicasets"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"monitoring.googleapis.com"}, Resources: []string{"podmonitorings"}, Verbs: []string{"get", "list", "watch", "create", "patch"}},
	{APIGroups: []string{"autoscaling"}, Resources: []string{"horizontalpodautoscalers"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"autoscaling.gke.io"}, Resources: []string{"autoscalingmetrics"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"inference.networking.k8s.io"}, Resources: []string{"inferencepools"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"gateway.networking.k8s.io"}, Resources: []string{"httproutes"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"gateway.networking.k8s.io"}, Resources: []string{"gateways"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{"networking.gke.io"}, Resources: []string{"healthcheckpolicies", "gcpbackendpolicies"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"autoscaling.x-k8s.io"}, Resources: []string{"capacitybuffers"}, Verbs: []string{"get", "create", "patch", "delete"}},
	{APIGroups: []string{"podsnapshot.gke.io"}, Resources: []string{"podsnapshots"}, Verbs: []string{"get", "list", "delete"}},
	{APIGroups: []string{"podsnapshot.gke.io"}, Resources: []string{"podsnapshotpolicies"}, Verbs: []string{"get", "create", "patch", "delete"}},
}

// Allows reports whether rules allow verb on resource (with its API group, and subresource as
// "resource/sub"). The reconcile tests use it on every action the fake cluster saw.
func Allows(rules []rbacv1.PolicyRule, group, resource, verb string) bool {
	for _, r := range rules {
		if contains(r.APIGroups, group) && contains(r.Resources, resource) && contains(r.Verbs, verb) {
			return true
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
