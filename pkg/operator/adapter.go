package operator

// adapter.go is the pass of a base's LoRA adapters (v0.6, P08; docs/design/operator.md "Adapters"):
// one ReconcileAdapters looks after all the adapters of one base — it checks them on the Hub, fetches
// them with a fetch Job as a model's is fetched, keeps the base's two ConfigMaps (the held list its
// pods mount and the routes its router reads), pushes the list to the pods that are already up, and
// writes each Adapter's status. It is level-based, as Reconcile is, and never touches the base's
// ModelService, its Deployment or a gateway object, so nothing about an adapter restarts a pod, wakes
// a base or begins an attempt. It never blocks: a wait (the routers', the load balancer's) is a
// requeue, and nothing durable lives in the process's memory.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/render"
)

// AdaptersKey is the queue's key of a base's adapters: "adapters/" and the ModelService's name. No
// ModelService's name has a "/", so the loop's one worker tells the two kinds of pass apart.
func AdaptersKey(base string) string { return AdaptersKeyPrefix + base }

// adaptersOf is this process' memory of the base's adapters, made on first use. Only the loop's one
// worker uses it; a new process starts with none, and only waits longer or checks again for it.
func (r *Reconciler) adaptersOf(base string) *adapterMemory {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.adapters[base]
	if m == nil {
		m = &adapterMemory{
			checks:    map[string]adapterCheck{},
			off:       map[string]time.Time{},
			elsewhere: map[string]time.Time{},
			pushed:    map[string]time.Time{},
		}
		if r.adapters == nil {
			r.adapters = make(map[string]*adapterMemory)
		}
		r.adapters[base] = m
	}
	return m
}

// forgetAdapters drops what this process remembers of the base's adapters: its ModelService is gone.
func (r *Reconciler) forgetAdapters(base string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.adapters, base)
}

// adapterOutcome is the phase, reason and message the pass has decided for one adapter, before the
// status's own fields (observedGeneration and the rest) are put around it.
type adapterOutcome struct {
	phase   v1alpha1.AdapterPhase
	reason  string
	message string
}

// ReconcileAdapters runs one pass for the adapters of the ModelService base, as operator.md's
// numbered steps say, and returns how soon to look again. As with Reconcile, an adapter's own
// failure is a status, not an error.
func (r *Reconciler) ReconcileAdapters(ctx context.Context, base string) (Result, error) {
	now := r.Clock.Now()
	mem := r.adaptersOf(base)

	// 1. Read: the Adapters that exist and aren't being deleted, the ModelServices for the names,
	// and every base's two ConfigMaps. The base gone, or being deleted: its adapters wait as
	// BaseMissing, this process forgets the base's adapters, and the pass ends. Its ConfigMaps go
	// with it, by their owner reference; an Adapter has no owner reference, so it stays, and is
	// served again when a base of that name comes back.
	adapters, err := r.Kube.ListAdapters(ctx)
	if err != nil {
		return Result{}, err
	}
	models, err := r.Kube.List(ctx)
	if err != nil {
		return Result{}, err
	}
	at := slices.IndexFunc(models, func(m v1alpha1.ModelService) bool { return m.Name == base })
	if at < 0 || models[at].DeletionTimestamp != nil {
		return r.adaptersBaseMissing(ctx, adapters, base)
	}
	ms := &models[at]
	var mine []*v1alpha1.Adapter // the base's adapters, the oldest first
	for i := range adapters {
		if adapters[i].Spec.Base == base {
			mine = append(mine, &adapters[i])
		}
	}
	orderByAge(mine)
	all, err := r.Kube.BaseAdapters(ctx)
	if err != nil {
		return Result{}, err
	}
	b := all[base]

	def := ms.DeepCopy()
	v1alpha1.Default(def)
	v1alpha1.DefaultLoRA(def.Spec.LoRA)
	served := def.Spec.ServedModelName

	// 2. A base without spec.lora: its two ConfigMaps go (the routes first, so it stops routing
	// first) if the list showed either, and each of its adapters has failed. The pods restart
	// without LoRA (step 7 of the model's own pass); the old ones finish their requests.
	if def.Spec.LoRA == nil {
		if err := r.dropAdapterConfigMaps(ctx, ms, b); err != nil {
			return Result{}, err
		}
		out := adapterOutcome{phase: v1alpha1.AdapterFailed, reason: v1alpha1.AdapterBaseNoLoRA,
			message: fmt.Sprintf("its base %s serves no adapters; deploy the base again with --lora (spec.lora)", base)}
		for _, a := range mine {
			if err := r.writeAdapterStatus(ctx, a, adapterStatus(a, out, "", 0, 0, false, nil)); err != nil {
				return Result{}, err
			}
		}
		return Result{}, nil
	}

	// The platform settings everything later renders from, read while an adapter is to be served.
	var plat platform.Platform
	if len(mine) > 0 {
		data, err := r.Kube.PlatformData(ctx)
		if err != nil {
			if errors.Is(err, kube.ErrPlatformNotInitialised) {
				// No platform ConfigMap: all of them wait, and the pass ends there.
				out := adapterOutcome{phase: v1alpha1.AdapterPending, reason: ReasonPlatformNotInitialised, message: err.Error()}
				for _, a := range mine {
					if err := r.writeAdapterStatus(ctx, a, adapterStatus(a, out, "", 0, 0, false, nil)); err != nil {
						return Result{}, err
					}
				}
				return Result{RequeueAfter: RequeueReady}, nil
			}
			return Result{}, err
		}
		if plat, err = platform.FromData(data); err != nil {
			return Result{}, err
		}
	}
	baseRepo, err := platform.RepoFromSource(def.Spec.Model.Source)
	if err != nil {
		return Result{}, err
	}
	maxCPU := int(def.Spec.LoRA.MaxCPULoras)

	// The defaulted copy of every Adapter, its served name, and its restarted-at, by name — another
	// base's adapters matter here too (step 3).
	da := map[string]v1alpha1.Adapter{}
	servedOf := map[string]string{}    // the Adapter's name -> the name it is served as
	restartedOf := map[string]string{} // the served name -> its podserve.dev/restarted-at annotation
	for i := range adapters {
		d := adapters[i].DeepCopy()
		v1alpha1.DefaultAdapter(d)
		da[d.Name] = *d
		servedOf[d.Name] = d.Spec.ServedModelName
		restartedOf[d.Spec.ServedModelName] = d.Annotations[v1alpha1.AnnotationRestartedAt]
	}

	res := Result{}
	shortest := func(d time.Duration) {
		if d > 0 && (res.RequeueAfter == 0 || d < res.RequeueAfter) {
			res.RequeueAfter = d
		}
	}

	// 3. Refuse what needs no Hub: an invalid spec, or a name a model or an older adapter has.
	fail := map[string]adapterOutcome{} // the Adapter's name -> what keeps it from serving
	for _, a := range mine {
		if out, bad := refuseWithoutHub(a, da[a.Name], models, adapters, da); bad {
			fail[a.Name] = out
		}
	}

	// 4. Check each adapter left, once the base has a status.resolvedRevision, one a pass, the
	// oldest first. A refusal is Failed with its code and message; a Hub that doesn't answer is
	// HubUnavailable, asked again in 30 s — but an adapter that is being served is never taken down
	// by an unanswered check.
	checked, checkLeft := false, false
	outcome := map[string]adapterCheck{} // an answer that holds, by the Adapter's name
	// apply is what a check's answer means for the adapter, whether it was asked this pass or an
	// earlier one's answer still holds.
	apply := func(a *v1alpha1.Adapter, c adapterCheck) {
		outcome[a.Name] = c
		switch {
		case c.code == "":
		case c.code == ReasonHubUnavailable:
			if !servedAgainst(a, b.Held, servedOf[a.Name], plat.Bucket) {
				fail[a.Name] = adapterOutcome{phase: v1alpha1.AdapterPending, reason: c.code, message: c.message}
			} else {
				shortest(RequeueReady) // the unanswered check is asked again in 30 s
			}
		default:
			fail[a.Name] = adapterOutcome{phase: v1alpha1.AdapterFailed, reason: c.code, message: c.message}
		}
	}
	var token string
	tokenSet := false
	for _, a := range mine {
		if _, bad := fail[a.Name]; bad || ms.Status.ResolvedRevision == "" {
			continue // a check waits for the base's own resolution (and none is kept without it)
		}
		key := adapterCheckKey(a, baseRepo, ms, def.Spec.LoRA.MaxLoraRank)
		if c, ok := mem.checks[a.Name]; ok && c.key == key && (c.again.IsZero() || now.Before(c.again)) {
			apply(a, c)
			continue
		}
		if checked {
			checkLeft = true // one check a pass; with others left, the pass ends with Requeue
			continue
		}
		checked = true
		if !tokenSet {
			if token, err = r.hfToken(ctx, plat); err != nil {
				return Result{}, err
			}
			tokenSet = true
		}
		c := r.checkAdapter(ctx, ms, baseRepo, def.Spec.LoRA.MaxLoraRank, a, da[a.Name], key, token, now)
		mem.checks[a.Name] = c
		apply(a, c)
	}
	if checkLeft {
		res.Requeue = true
	}

	// A fetch that failed at this generation and restarted-at stays failed until one of them
	// changes; a refusal of the check's own, when there is one now, is fresher and wins.
	for _, a := range mine {
		if _, bad := fail[a.Name]; bad {
			continue
		}
		if stickyFetchFailed(a) {
			fail[a.Name] = adapterOutcome{phase: v1alpha1.AdapterFailed,
				reason: v1alpha1.AdapterFetchFailed, message: a.Status.Message}
		}
	}

	// 5. Places. The base takes maxCpuLoras adapters: the oldest of those no step has refused or
	// failed, its fetch included. The others have failed with TOO_MANY_ADAPTERS. When a place
	// frees, the next pass gives it to the oldest of them.
	placed := map[string]bool{}
	n := 0
	for _, a := range mine {
		if _, bad := fail[a.Name]; bad {
			continue
		}
		if n < maxCPU {
			placed[a.Name] = true
			n++
			continue
		}
		fail[a.Name] = adapterOutcome{phase: v1alpha1.AdapterFailed, reason: v1alpha1.AdapterTooMany,
			message: fmt.Sprintf("its base %s takes %d adapters (maxCpuLoras) and has them already", base, maxCPU)}
	}

	// The URI each placed adapter is served from: its check's answer; before that, its status's
	// revision while it is served there or its fetch runs. Any other waits for its check.
	uriOf := map[string]string{}
	for _, a := range mine {
		if !placed[a.Name] {
			continue
		}
		rev := ""
		if c, ok := outcome[a.Name]; ok && c.code == "" {
			rev = c.result.Revision
		} else if servedAgainst(a, b.Held, servedOf[a.Name], plat.Bucket) ||
			adapterDescribes(a) && a.Status.Phase == v1alpha1.AdapterCaching {
			rev = a.Status.ResolvedRevision // its check hasn't answered this process yet
		}
		if rev != "" {
			uriOf[a.Name] = platform.ModelURI(plat.Bucket, adapterRepo(a), rev)
		}
	}

	// 6. Fetch each adapter that passed and isn't on the held list at its URI, while the base is
	// Ready or Idle; until then it is Pending, BaseNotReady. The fetch is polled as step 6 of the
	// model's pass polls its own.
	up := ms.Status.Phase == v1alpha1.PhaseReady || ms.Status.Phase == v1alpha1.PhaseIdle
	fetched := map[string]string{} // the Adapter's name -> the URI its fetch completed at, this pass
	deletedJob := false
	if up {
		for _, a := range mine {
			if !placed[a.Name] {
				continue
			}
			c, passed := outcome[a.Name]
			if !passed || c.code != "" {
				continue // only an adapter its check passed is fetched, at the revision it gave
			}
			uri := uriOf[a.Name]
			if uri == "" || b.Held[servedOf[a.Name]] == uri {
				continue // not resolved yet, or already held
			}
			job, err := render.FetchJob(render.Input{
				Repo:              adapterRepo(a),
				Revision:          uriRevision(uri),
				Platform:          plat,
				FetchScratchBytes: hf.FetchScratchBytes(profile.Model{Files: c.adapter.Files}),
				Version:           r.Version,
			})
			if err != nil {
				return Result{}, err
			}
			state, err := r.Kube.FetchJobState(ctx, job.GetName())
			if err != nil {
				return Result{}, err
			}
			switch {
			case state.Phase == kube.JobFailed && stickyCaching(a, uriRevision(uri)):
				// This status saw its own Job running at this revision: the fetch has failed.
				fail[a.Name] = adapterOutcome{phase: v1alpha1.AdapterFailed, reason: v1alpha1.AdapterFetchFailed,
					message: "fetch job failed: " + state.Code}
			case state.Phase == kube.JobFailed:
				// An earlier Job's: delete it, so the next pass, 1 s later, fetches again.
				if err := r.Kube.DeleteFetchJob(ctx, job.GetName()); err != nil {
					return Result{}, err
				}
				deletedJob = true
			case state.Phase == kube.JobComplete:
				fetched[a.Name] = uri
			default: // running, or just applied
				if !state.Exists {
					if err := r.Kube.CreateFetchJob(ctx, job); err != nil {
						return Result{}, err
					}
				}
			}
		}
	}
	if deletedJob {
		shortest(RequeueRetry)
	}
	fetchedName := map[string]string{} // the same, by served name
	for _, a := range mine {
		if uri, ok := fetched[a.Name]; ok {
			fetchedName[servedOf[a.Name]] = uri
		}
	}

	// 7. Read the pods: the base's Ready pods and their reports, in pods' order. Their metrics only
	// while a name is leaving, and then only past the routers' wait (step 8).
	pods, err := r.Kube.ModelPods(ctx, base)
	if err != nil {
		return Result{}, err
	}
	ready := kube.ReadyPods(kube.Serving{Pods: pods})
	reports := make([]kube.PodReport, len(ready))
	if r.Launchers != nil {
		reports = r.Launchers.Reports(ctx, ready)
	} else {
		for i := range ready {
			reports[i].Pod = ready[i].GetName()
			reports[i].Err = errors.New("no launchers to read the reports")
		}
	}

	// Which of the held names are leaving: no adapter of the base has the name any more, or its
	// adapter is Failed for anything but LOAD_FAILED, or its adapter has been fetched at another
	// URI (a new revision: the old one serves until then).
	leaving := map[string]bool{}
	for name, uri := range b.Held {
		if isLeaving(name, uri, mine, servedOf, fail, fetchedName) {
			leaving[name] = true
		}
	}
	// The waits count from when this process first saw the name off the routes; a name of this
	// base's that another base's routes have holds its own entry back for RouterWait (step 10).
	for other, o := range all {
		if other != base {
			for _, name := range o.Routed {
				mem.elsewhere[name] = now
			}
		}
	}
	// A name that isn't leaving any more (its adapter came back) starts its next leave's waits anew.
	maps.DeleteFunc(mem.off, func(name string, _ time.Time) bool { return !leaving[name] })
	maps.DeleteFunc(mem.checks, func(name string, _ adapterCheck) bool {
		return !slices.ContainsFunc(mine, func(a *v1alpha1.Adapter) bool { return a.Name == name })
	})

	// 8. Leaving. Off the routes first (the write in step 11), then RouterWait, then off the held
	// list once no Ready pod uses it — or after LeaveLimit more, whatever the pods say. With no
	// Ready pod, the waits have nothing to wait for. A new revision takes its place on the held
	// list in the same write.
	var loads []kube.PodLoad
	for name := range leaving {
		if off, seen := mem.off[name]; seen && len(ready) > 0 &&
			now.Sub(off) >= RouterWait && now.Sub(off) < RouterWait+LeaveLimit && loads == nil && r.PodMetrics != nil {
			loads = r.PodMetrics.Read(ctx, ready)
		}
	}
	held := copyHeld(b.Held)
	completed := map[string]bool{}
	for name := range leaving {
		done := len(ready) == 0
		if off, seen := mem.off[name]; seen && !done {
			switch d := now.Sub(off); {
			case d >= RouterWait+LeaveLimit:
				done = true
			case d >= RouterWait:
				done = !podUses(loads, reports, name)
			}
		}
		if !done {
			continue
		}
		completed[name] = true
		if uri := fetchedName[name]; uri != "" {
			held[name] = uri // the new revision takes the old one's place in the same write
		} else {
			delete(held, name)
		}
		delete(mem.off, name)
	}

	// 9. Joining. An adapter the pass fetched enters the held list, unless its name is still
	// leaving there or the list has maxCpuLoras names.
	for _, a := range mine {
		if !placed[a.Name] {
			continue
		}
		name := servedOf[a.Name]
		uri := fetchedName[name]
		if uri == "" || held[name] == uri || leaving[name] || len(held) >= maxCPU {
			continue
		}
		held[name] = uri
	}

	// 10. The routes: the names that were on the held list when the pass read it, aren't leaving,
	// and that every Ready pod holds. With no Ready pod, all of them: that is how a request can
	// wake the base, whose pods load the list before they turn Ready. A pod whose report can't be
	// read changes nothing: a routed name stays, another waits. A name moves from one base to
	// another in two steps: it enters these routes only when no other base's routes have it, and
	// RouterWait after this process last saw one that did.
	// Nor does a name enter before its adapter's check has passed, in this process or, for one
	// that is being served, in the one before: a refused one that was leaving must not come back.
	passed := map[string]bool{}
	for _, a := range mine {
		if _, bad := fail[a.Name]; !bad && uriOf[a.Name] != "" {
			passed[servedOf[a.Name]] = true
		}
	}
	routed, waiting := computeRoutes(base, all, b, leaving, passed, ready, reports, mem, now)

	// 11. Write the ConfigMap that differs, the routes first, then the held list. Both exist from
	// the base's first pass on. Because a name enters the routes only from the list as read, the
	// routes never name an adapter the list doesn't.
	if err := r.writeAdapterConfigMaps(ctx, ms, base, served, held, routed, b); err != nil {
		return Result{}, err
	}
	for name := range leaving {
		if _, seen := mem.off[name]; !seen && !completed[name] {
			mem.off[name] = now // the routes went out, or were already without the name
		}
	}

	// 12. Push the whole held list to each Ready pod whose report differs from it. A pod with a
	// failed adapter is sent it again every LoadRetry, and at once for an adapter whose
	// restarted-at is new. A push that fails is logged, and the next pass sends it again.
	if r.Syncer != nil {
		if err := r.pushAdapters(ctx, mem, held, ready, reports, restartedOf, now); err != nil {
			slog.Warn(LogSyncFailed, "model", base, "err", err.Error())
			shortest(RequeueFetch)
		}
	}

	// 13. Write each Adapter's status that differs, and say how soon to look again.
	for _, a := range mine {
		out, ok := fail[a.Name]
		if !ok {
			out = deriveOutcome(a, placed[a.Name], uriOf[a.Name], servedOf[a.Name], fetchedName,
				b.Held, up, ms.Status.Phase, routed, reports, base)
		}
		rev, rank, size, have := "", int32(0), int64(0), false
		if c, ok := outcome[a.Name]; ok && c.code == "" {
			rev, rank, size, have = c.result.Revision, int32(c.result.Rank), c.result.SizeBytes, true
		}
		st := adapterStatus(a, out, rev, rank, size, have, podsHolding(servedOf[a.Name], b.Held, reports))
		if err := r.writeAdapterStatus(ctx, a, st); err != nil {
			return Result{}, err
		}
		switch {
		case out.phase == v1alpha1.AdapterCaching || out.phase == v1alpha1.AdapterLoading:
			shortest(RequeueFetch)
		case out.phase == v1alpha1.AdapterFailed && out.reason == v1alpha1.AdapterLoadFailed,
			out.phase == v1alpha1.AdapterPending && out.reason == ReasonHubUnavailable:
			shortest(RequeueReady)
		}
	}
	for name := range leaving {
		if _, on := held[name]; on {
			shortest(RequeueFetch) // leaving, and still on the held list
		}
	}
	if waiting {
		shortest(RequeueFetch) // a name waits for another base's routes to let it go
	}
	if len(ready) > 0 {
		shortest(RequeueReady) // a pod that turned Ready has the right list within 30 s
	}
	if res.Requeue {
		res.RequeueAfter = 0 // the shortest wins: at once
	}
	return res, nil
}

// adaptersBaseMissing is how a pass ends for a base that is gone, or being deleted (step 1): each of
// its adapters waits as BaseMissing, and the process forgets what it remembered of the base's
// adapters.
func (r *Reconciler) adaptersBaseMissing(ctx context.Context, adapters []v1alpha1.Adapter, base string) (Result, error) {
	out := adapterOutcome{phase: v1alpha1.AdapterPending, reason: v1alpha1.AdapterBaseMissing,
		message: "no model named " + base}
	for i := range adapters {
		a := &adapters[i]
		if a.Spec.Base != base {
			continue
		}
		if err := r.writeAdapterStatus(ctx, a, adapterStatus(a, out, "", 0, 0, false, nil)); err != nil {
			return Result{}, err
		}
	}
	r.forgetAdapters(base)
	return Result{}, nil
}

// refuseWithoutHub is step 3 for one adapter, the first refusal that applies: an invalid spec, or a
// name taken — its object name or its served name being a ModelService's, whatever that model's
// phase or age, or its served name being another Adapter's that is older. A model always wins, so
// that no adapter can take a name from a model; the object names of two Adapters can't be equal.
func refuseWithoutHub(a *v1alpha1.Adapter, d v1alpha1.Adapter, models []v1alpha1.ModelService,
	adapters []v1alpha1.Adapter, da map[string]v1alpha1.Adapter) (adapterOutcome, bool) {
	fail := func(reason, message string) (adapterOutcome, bool) {
		return adapterOutcome{phase: v1alpha1.AdapterFailed, reason: reason, message: message}, true
	}
	if problems := v1alpha1.ValidateAdapter(&d); len(problems) > 0 {
		return fail(v1alpha1.AdapterInvalidSpec, problems[0].Error())
	}
	for i := range models {
		m := models[i].DeepCopy()
		v1alpha1.Default(m)
		for _, name := range []struct{ adapter, model string }{{a.Name, m.Name}, {d.Spec.ServedModelName, m.Spec.ServedModelName}} {
			if name.adapter == name.model {
				return fail(v1alpha1.AdapterNameTaken, fmt.Sprintf("the name %s is taken by the model %s", name.model, m.Name))
			}
		}
	}
	for i := range adapters {
		o := &adapters[i]
		if o.Name == a.Name || da[o.Name].Spec.ServedModelName != d.Spec.ServedModelName {
			continue
		}
		if !o.CreationTimestamp.Equal(&a.CreationTimestamp) {
			if o.CreationTimestamp.Before(&a.CreationTimestamp) {
				return fail(v1alpha1.AdapterNameTaken, fmt.Sprintf("the name %s is taken by the adapter %s", d.Spec.ServedModelName, o.Name))
			}
			continue
		}
		if o.Name < a.Name { // the same age: the older object's name wins
			return fail(v1alpha1.AdapterNameTaken, fmt.Sprintf("the name %s is taken by the adapter %s", d.Spec.ServedModelName, o.Name))
		}
	}
	return adapterOutcome{}, false
}

// orderByAge puts the adapters the oldest first: by creationTimestamp, then by the object's name.
func orderByAge(as []*v1alpha1.Adapter) {
	sort.Slice(as, func(i, j int) bool {
		if !as[i].CreationTimestamp.Equal(&as[j].CreationTimestamp) {
			return as[i].CreationTimestamp.Before(&as[j].CreationTimestamp)
		}
		return as[i].Name < as[j].Name
	})
}

// adapterRepo is the ORG/ADAPTER of the adapter's source.
func adapterRepo(a *v1alpha1.Adapter) string {
	return strings.TrimPrefix(a.Spec.Source, "hf://")
}

// adapterDescribes says whether the Adapter's status describes this generation and restarted-at.
func adapterDescribes(a *v1alpha1.Adapter) bool {
	return a.Status.ObservedGeneration == a.Generation &&
		a.Status.RestartedAt == a.Annotations[v1alpha1.AnnotationRestartedAt]
}

// adapterCheckKey is everything an adapter's check depends on (operator.md, step 4): the Adapter's
// UID, generation and restarted-at, the base's repo and revision, and maxLoraRank. A new process, a
// base with another model or a new limit checks again.
func adapterCheckKey(a *v1alpha1.Adapter, baseRepo string, ms *v1alpha1.ModelService, maxRank int32) string {
	return fmt.Sprintf("%s/%d/%s/%s@%s/%d", a.UID, a.Generation,
		a.Annotations[v1alpha1.AnnotationRestartedAt], baseRepo, ms.Status.ResolvedRevision, maxRank)
}

// checkRevision is the revision the check asks for: the status's resolved revision while the status
// describes this generation and restarted-at; otherwise spec.revision, resolved again.
func checkRevision(a *v1alpha1.Adapter, d v1alpha1.Adapter) string {
	if adapterDescribes(a) && a.Status.ResolvedRevision != "" {
		return a.Status.ResolvedRevision
	}
	return d.Spec.Revision
}

// checkAdapter checks one adapter against its base (D-117), the answer kept under its key. A
// refusal is the code and message it gives; hf.ErrNotFound of either repo is NOT_FOUND;
// hf.ErrAccessDenied is GATED_NO_TOKEN; any other error is HubUnavailable, asked again in 30 s.
func (r *Reconciler) checkAdapter(ctx context.Context, ms *v1alpha1.ModelService, baseRepo string, maxRank int32,
	a *v1alpha1.Adapter, d v1alpha1.Adapter, key, token string, now time.Time) adapterCheck {
	aRead, res, ref, err := modelservice.CheckAdapter(ctx, r.Hubs(token), modelservice.AdapterCheck{
		Repo:         adapterRepo(a),
		Revision:     checkRevision(a, d),
		Base:         baseRepo,
		BaseRevision: ms.Status.ResolvedRevision,
		Request: profile.AdapterRequest{
			MaxLoraRank:       int(maxRank),
			AllowBaseMismatch: a.Spec.AllowBaseMismatch,
			HasToken:          token != "",
		},
	})
	c := adapterCheck{key: key, adapter: aRead, result: res}
	switch {
	case ref != nil:
		c.code, c.message = ref.Code, ref.Message
	case errors.Is(err, hf.ErrNotFound):
		repo, rev := repoAt(err, adapterRepo(a), checkRevision(a, d))
		c.code, c.message = v1alpha1.AdapterNotFound, fmt.Sprintf("%s@%s not found on the Hugging Face Hub", repo, rev)
	case errors.Is(err, hf.ErrAccessDenied):
		repo, _ := repoAt(err, adapterRepo(a), "")
		c.code = string(profile.GatedNoToken)
		c.message = fmt.Sprintf("fetching %s failed: %s", repo, profile.GatedNoToken)
	case err != nil:
		c.code, c.message = ReasonHubUnavailable, err.Error()
		c.again = now.Add(checkAgain)
	}
	return c
}

// checkAgain is how much later an adapter whose check met a Hub error is asked again (operator.md,
// step 4: "asked again in 30 s").
const checkAgain = 30 * time.Second

// repoAt names the repo a Hub error was about, as far as the error says: the reading `CheckAdapter`
// does wraps it with the repo and revision it was reading.
func repoAt(err error, repo, rev string) (string, string) {
	var e *modelservice.RepoError
	if errors.As(err, &e) {
		return e.Repo, e.Revision
	}
	return repo, rev
}

// servedAgainst says whether an adapter that is being served counts as passed until its check says
// otherwise (operator.md, step 4): it is on the held list at the URI of its status.resolvedRevision,
// its status describes this generation and restarted-at, and it isn't Failed for anything but
// LOAD_FAILED, nor still waiting for its first check.
func servedAgainst(a *v1alpha1.Adapter, held map[string]string, served, bucket string) bool {
	if a.Status.ResolvedRevision == "" ||
		held[served] != platform.ModelURI(bucket, adapterRepo(a), a.Status.ResolvedRevision) {
		return false
	}
	if !adapterDescribes(a) {
		return false
	}
	switch a.Status.Phase {
	case v1alpha1.AdapterFailed:
		return a.Status.Reason == v1alpha1.AdapterLoadFailed
	case v1alpha1.AdapterPending: // one refused before an operator restart waits for its check like this
		return a.Status.Reason != "" && a.Status.Reason != ReasonHubUnavailable
	}
	return true
}

// stickyFetchFailed says whether the adapter's fetch failed at this generation and restarted-at:
// FETCH_FAILED stays until either changes.
func stickyFetchFailed(a *v1alpha1.Adapter) bool {
	return adapterDescribes(a) && a.Status.Phase == v1alpha1.AdapterFailed && a.Status.Reason == v1alpha1.AdapterFetchFailed
}

// stickyCaching says whether the adapter's status saw its fetch Job running at this revision, so
// that the Job's failure is this status's own.
func stickyCaching(a *v1alpha1.Adapter, sha string) bool {
	return adapterDescribes(a) && a.Status.Phase == v1alpha1.AdapterCaching && a.Status.ResolvedRevision == sha
}

// uriRevision is the commit SHA at the end of a platform.ModelURI.
func uriRevision(uri string) string {
	rest := strings.TrimSuffix(uri, "/")
	if i := strings.LastIndexByte(rest, '/'); i >= 0 {
		return rest[i+1:]
	}
	return rest
}

// isLeaving is step 8's leaving: a name on the held list leaves when no adapter of the base has it,
// or its adapter is Failed for anything but LOAD_FAILED, or its adapter has been fetched at another
// URI (a new revision: the old one serves until then).
func isLeaving(name, uri string, mine []*v1alpha1.Adapter, servedOf map[string]string,
	fail map[string]adapterOutcome, fetched map[string]string) bool {
	var a *v1alpha1.Adapter
	for _, m := range mine {
		if servedOf[m.Name] == name {
			a = m
			break
		}
	}
	if a == nil {
		return true // no adapter of the base has the name
	}
	if out, bad := fail[a.Name]; bad && out.phase == v1alpha1.AdapterFailed && out.reason != v1alpha1.AdapterLoadFailed {
		return true
	}
	if newURI, away := fetched[name]; away && newURI != uri {
		return true
	}
	return false
}

// podUses says whether any Ready pod has a request that runs or waits on the adapter. A pod whose
// report or metrics can't be read counts as using it.
func podUses(loads []kube.PodLoad, reports []kube.PodReport, name string) bool {
	for i := range reports {
		if reports[i].Err != nil {
			return true
		}
		if i >= len(loads) {
			return true // the metrics were never read: it counts as using it
		}
		if loads[i].Err != nil {
			return true
		}
		if loads[i].Uses(name) {
			return true
		}
	}
	return false
}

// computeRoutes is step 10: the held names, as they were read, that aren't leaving and that every
// Ready pod holds. It also says whether a name was held back from these routes by another base's.
func computeRoutes(base string, all map[string]kube.BaseAdapters, b kube.BaseAdapters, leaving, passed map[string]bool,
	ready []unstructured.Unstructured, reports []kube.PodReport, mem *adapterMemory, now time.Time) ([]string, bool) {
	readable, holds := 0, map[string]int{}
	for _, rep := range reports {
		if rep.Err != nil {
			continue // a report that can't be read changes nothing
		}
		readable++ // a pod from before spec.lora is readable, and holds nothing
		for _, ra := range rep.Adapters {
			if ra.State == "loaded" && b.Held[ra.Name] == ra.URI {
				holds[ra.Name]++
			}
		}
	}
	waiting := false
	var routed []string
	for _, name := range sortedKeys(b.Held) {
		if leaving[name] {
			continue
		}
		wasRouted := slices.Contains(b.Routed, name)
		switch {
		case len(ready) == 0: // all of them: that is how a request can wake the base
		case readable == 0:
			if !wasRouted {
				continue // another waits
			}
		case holds[name] == readable && readable == len(ready): // every Ready pod holds it
		case holds[name] == readable && wasRouted: // an unreadable pod changes nothing: a routed name stays
		default:
			continue // a readable pod that doesn't hold it takes it off the routes; a name not there waits
		}
		if !wasRouted {
			if !passed[name] {
				continue
			}
			// A name enters these routes only when no other base's routes have it, and RouterWait
			// after this process last saw one that did.
			if onAnotherBase(name, base, all) {
				waiting = true
				continue
			}
			if seen, ok := mem.elsewhere[name]; ok && now.Sub(seen) < RouterWait {
				waiting = true
				continue
			}
		}
		routed = append(routed, name)
	}
	return routed, waiting
}

// onAnotherBase says whether another base's routes have the name.
func onAnotherBase(name, base string, all map[string]kube.BaseAdapters) bool {
	for b, o := range all {
		if b != base && slices.Contains(o.Routed, name) {
			return true
		}
	}
	return false
}

// sortedKeys is m's keys, sorted.
func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// copyHeld is a writable copy of a held list.
func copyHeld(m map[string]string) map[string]string {
	out := make(map[string]string, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// deriveOutcome is the phase of a placed adapter nothing has failed: held and routed and the base up
// is Ready or Idle; held but not routed is Loading, as is one that was fetched but whose name is
// still on the held list at another URI, or whose join waits for a place on the list; one whose
// fetch Job runs is Caching; one whose check hasn't answered is Pending; and while the base isn't
// up, one that passed is Pending, BaseNotReady.
func deriveOutcome(a *v1alpha1.Adapter, placed bool, uri, served string, fetched, heldAsRead map[string]string,
	up bool, phase v1alpha1.Phase, routed []string, reports []kube.PodReport, base string) adapterOutcome {
	if !placed {
		return adapterOutcome{phase: v1alpha1.AdapterPending} // not one of those the base takes
	}
	if uri == "" {
		return adapterOutcome{phase: v1alpha1.AdapterPending} // not checked yet (no reason)
	}
	if !up {
		return adapterOutcome{phase: v1alpha1.AdapterPending, reason: v1alpha1.AdapterBaseNotReady,
			message: fmt.Sprintf("its base %s isn't up yet (%s)", base, phaseOrPending(phase))}
	}
	if heldURI := heldAsRead[served]; heldURI == uri {
		if pod, why, bad := loadFailedBy(served, uri, reports); bad {
			return adapterOutcome{phase: v1alpha1.AdapterFailed, reason: v1alpha1.AdapterLoadFailed,
				message: pod + ": " + why}
		}
		if slices.Contains(routed, served) {
			if phase == v1alpha1.PhaseIdle {
				return adapterOutcome{phase: v1alpha1.AdapterIdle}
			}
			return adapterOutcome{phase: v1alpha1.AdapterReady}
		}
		return adapterOutcome{phase: v1alpha1.AdapterLoading}
	}
	if _, done := fetched[served]; done {
		return adapterOutcome{phase: v1alpha1.AdapterLoading} // fetched; its join waits for its name's leave or a place
	}
	return adapterOutcome{phase: v1alpha1.AdapterCaching} // its fetch Job runs
}

// phaseOrPending is a ModelService's phase as the BaseNotReady message names it: Pending for none.
func phaseOrPending(phase v1alpha1.Phase) string {
	if phase == "" {
		return string(v1alpha1.PhasePending)
	}
	return string(phase)
}

// loadFailedBy is the first Ready pod that reports the adapter failed, in pods' order, and why.
func loadFailedBy(served, uri string, reports []kube.PodReport) (string, string, bool) {
	for _, rep := range reports {
		if rep.Err != nil {
			continue
		}
		for _, ra := range rep.Adapters {
			if ra.Name == served && ra.URI == uri && ra.State == "failed" {
				return rep.Pod, ra.Error, true
			}
		}
	}
	return "", "", false
}

// podsHolding are the Ready pods whose report has the name loaded at the held list's URI, sorted, 8
// at most.
func podsHolding(name string, held map[string]string, reports []kube.PodReport) []string {
	uri := held[name]
	var out []string
	for _, rep := range reports {
		if rep.Err != nil || uri == "" {
			continue
		}
		for _, ra := range rep.Adapters {
			if ra.Name == name && ra.URI == uri && ra.State == "loaded" {
				out = append(out, rep.Pod)
				break
			}
		}
	}
	sort.Strings(out)
	return out[:min(len(out), 8)] // the CRD's MaxItems
}

// adapterStatus is step 13's status for one adapter: always with observedGeneration and
// restartedAt; resolvedRevision, rank and sizeBytes from its check, or kept from its status while
// that describes this generation and restarted-at, and dropped when a new one begins, until its
// check. pods are the Ready pods that hold it.
func adapterStatus(a *v1alpha1.Adapter, out adapterOutcome, rev string, rank int32, size int64,
	checked bool, holding []string) v1alpha1.AdapterStatus {
	st := v1alpha1.AdapterStatus{
		Phase:              out.phase,
		Reason:             out.reason,
		Message:            out.message,
		ObservedGeneration: a.Generation,
		RestartedAt:        a.Annotations[v1alpha1.AnnotationRestartedAt],
		Pods:               holding,
	}
	if checked {
		st.ResolvedRevision, st.Rank, st.SizeBytes = rev, rank, size
	} else if adapterDescribes(a) {
		st.ResolvedRevision, st.Rank, st.SizeBytes = a.Status.ResolvedRevision, a.Status.Rank, a.Status.SizeBytes
	}
	return st
}

// writeAdapterStatus writes an Adapter's status through /status, only when it differs.
func (r *Reconciler) writeAdapterStatus(ctx context.Context, a *v1alpha1.Adapter, st v1alpha1.AdapterStatus) error {
	if reflect.DeepEqual(st, a.Status) {
		return nil
	}
	return r.Kube.UpdateAdapterStatus(ctx, a.Name, st)
}

// writeAdapterConfigMaps applies the routes and then the held list, each only when it differs from
// what the pass read. Both exist from the base's first pass on.
func (r *Reconciler) writeAdapterConfigMaps(ctx context.Context, ms *v1alpha1.ModelService, base, served string,
	held map[string]string, routed []string, b kube.BaseAdapters) error {
	pairs := sortedPairs(held)
	wantRouted := append([]string(nil), routed...)
	sort.Strings(wantRouted)
	needRoutes := !b.HasRoutes || b.BaseModel != served || !slices.Equal(b.Routed, wantRouted)
	needList := !b.HasList || !slices.Equal(sortedPairs(b.Held), pairs)
	if !needRoutes && !needList {
		return nil
	}
	lists, routes := render.AdapterConfigMaps(base, served, pairs, wantRouted, ownerOf(ms))
	var objs []*unstructured.Unstructured
	if needRoutes {
		u, err := asChild(routes, "v1", "ConfigMap")
		if err != nil {
			return err
		}
		objs = append(objs, u)
	}
	if needList {
		u, err := asChild(lists, "v1", "ConfigMap")
		if err != nil {
			return err
		}
		objs = append(objs, u)
	}
	return r.Kube.ApplyChildren(ctx, objs...)
}

// sortedPairs is a held list as render takes it, sorted by served name.
func sortedPairs(held map[string]string) []render.HeldAdapter {
	out := make([]render.HeldAdapter, 0, len(held))
	for n, uri := range held {
		out = append(out, render.HeldAdapter{Name: n, URI: uri})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// dropAdapterConfigMaps deletes the base's two ConfigMaps (the routes first) if the list showed
// either. DeleteOwned leaves ones another owner controls alone.
func (r *Reconciler) dropAdapterConfigMaps(ctx context.Context, ms *v1alpha1.ModelService, b kube.BaseAdapters) error {
	if !b.HasRoutes && !b.HasList {
		return nil
	}
	return r.Kube.DeleteOwned(ctx, ms.UID, render.AdapterConfigMapRefs(ms.Name)...)
}

// pushAdapters is step 12: the whole held list to each Ready pod whose report differs from it; a
// pod with a failed adapter is sent it again every LoadRetry, and at once when that adapter has a
// restarted-at the pod wasn't sent the list under. A pod whose report has no adapters, from before
// spec.lora, isn't sent any. The error names the first pod that failed.
func (r *Reconciler) pushAdapters(ctx context.Context, mem *adapterMemory, held map[string]string,
	ready []unstructured.Unstructured, reports []kube.PodReport, restartedOf map[string]string, now time.Time) error {
	maps.DeleteFunc(mem.pushed, func(key string, _ time.Time) bool {
		pod, _, _ := strings.Cut(key, "\x00")
		return !slices.ContainsFunc(ready, func(p unstructured.Unstructured) bool { return p.GetName() == pod })
	})
	// pushed is keyed by the pod, the adapter's name and its restarted-at: when the pod was last sent the list with it.
	sentAs := func(pod, name string) string { return pod + "\x00" + name + "\x00" + restartedOf[name] }
	want := sortedPairs(held)
	var pods []unstructured.Unstructured
	for i, rep := range reports {
		if rep.Err != nil || rep.Adapters == nil {
			continue
		}
		push := !slices.Equal(reportPairs(rep.Adapters), want)
		for _, ra := range rep.Adapters {
			if ra.State != "failed" || push {
				continue
			}
			last, sent := mem.pushed[sentAs(rep.Pod, ra.Name)]
			push = !sent || now.Sub(last) >= LoadRetry
		}
		if push {
			pods = append(pods, ready[i])
		}
	}
	if len(pods) == 0 {
		return nil
	}
	if err := r.Syncer.SyncAdapters(ctx, pods, render.AdapterList(want)); err != nil {
		return err
	}
	for _, p := range pods {
		for _, h := range want {
			mem.pushed[sentAs(p.GetName(), h.Name)] = now
		}
	}
	return nil
}

// reportPairs is a pod's report as a held list, for comparing the two as sets of names and URIs.
func reportPairs(report []kube.ReportAdapter) []render.HeldAdapter {
	out := make([]render.HeldAdapter, 0, len(report))
	for _, ra := range report {
		out = append(out, render.HeldAdapter{Name: ra.Name, URI: ra.URI})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
