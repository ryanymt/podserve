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
//	// http://<address>/v1/completions with Content-Type application/json and the body
//	// {"model":"<SERVED>","prompt":"ping","max_tokens":1}, with a ProbeTimeout deadline.
//	func HTTPProber(client *http.Client) Prober
package operator

import (
	"context"
	"sync"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"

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
	CauseInterval  = time.Minute // at most one autoscaler-log query per model per minute (D16)
	LogTailLines   = 20
)

// Reasons the operator adds to v0.1's (docs/design/cli.md, waiting reasons).
const (
	ReasonRouteNotReady          = "RouteNotReady"
	ReasonPlatformNotInitialised = "PlatformNotInitialised"
	ReasonHubUnavailable         = "HubUnavailable"
)

// Messages, word for word (operator.md).
const (
	MsgNoAddress    = "the gateway has no address yet"
	MsgResponderHit = "the gateway sent the request to podserve's responder (%d): no route to the model yet" // %d: the status
	MsgOtherStatus  = "the gateway answered %d"
	MsgTransport    = "the gateway didn't answer: %s"
	NoAddressLog    = "gateway podserve/podserve-gateway has no address yet"
	CauseQuota      = " (autoscaler: a scale-up%s hit a quota; this model counts against %s in %s)" // %s: " in <ZONE>" or "", the metric, the region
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
	Probe(ctx context.Context, address, servedName string) ProbeResult
}

// ProbeResult is one probe's outcome. Reached is true only for HTTP 200 without ResponderHeader.
// Message is RouteNotReady's message when not Reached (MsgResponderHit, MsgOtherStatus or
// MsgTransport, filled in).
type ProbeResult struct {
	Reached bool
	Status  int // 0 for a transport error
	Message string
}

// Model is what the responder knows of one ModelService (D19).
type Model struct {
	ServedName string // spec.servedModelName, or the repo id when empty
	Phase      v1alpha1.Phase
	Created    time.Time
}

// Reconciler holds what Reconcile needs. Every field is required except Logs.
type Reconciler struct {
	Kube    *kube.Client // its Logs field may be nil: a crash loop is then reported without its log
	GCP     gcp.API
	Hubs    Hubs
	Prober  Prober
	Clock   Clock
	Version string // podserve's version, for the fetch Job's PODSERVE_VERSION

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
}

// plan is one attempt's planning result, kept in memory (operator.md, step 5).
type plan struct {
	model  profile.Model
	result profile.Result
}

// causeMemo is the last autoscaler query for a model (D16), at most one per CauseInterval.
type causeMemo struct {
	at    time.Time
	cause gcp.Cause
}

// Rules is the operator's Role in the podserve namespace: every verb on every kind it reads or
// writes, and no RBAC kinds (operator.md "What it watches and touches: the Role"). render turns it
// into the Role (T12); the reconcile tests check every action against it (T14).
var Rules = []rbacv1.PolicyRule{
	{APIGroups: []string{"podserve.dev"}, Resources: []string{"modelservices"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{"podserve.dev"}, Resources: []string{"modelservices/status"}, Verbs: []string{"get", "update", "patch"}},
	{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{""}, Resources: []string{"pods/log"}, Verbs: []string{"get"}},
	{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"apps"}, Resources: []string{"replicasets"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"monitoring.googleapis.com"}, Resources: []string{"podmonitorings"}, Verbs: []string{"get", "list", "watch", "create", "patch"}},
	{APIGroups: []string{"inference.networking.k8s.io"}, Resources: []string{"inferencepools"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"gateway.networking.k8s.io"}, Resources: []string{"httproutes"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
	{APIGroups: []string{"gateway.networking.k8s.io"}, Resources: []string{"gateways"}, Verbs: []string{"get", "list", "watch"}},
	{APIGroups: []string{"networking.gke.io"}, Resources: []string{"healthcheckpolicies", "gcpbackendpolicies"}, Verbs: []string{"get", "list", "watch", "create", "patch", "delete"}},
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
