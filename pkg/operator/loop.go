package operator

// loop.go is the informer loop that drives the reconcile (D7, operator.md "Runtime"): dynamic
// informers on ModelServices, Deployments, Pods and Jobs in the podserve namespace feed one
// rate-limited workqueue of ModelService names, and one worker calls Reconcile per name, re-adding
// it after the Result says so, or with the rate limiter's delay after an error.

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"

	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

// repoAnnotation names a fetch Job's ORG/MODEL (render.FetchJob sets it; the const there is
// unexported). With the revision label it identifies whose weights the Job is fetching.
const repoAnnotation = "podserve.dev/repo"

// Run starts the informers (ModelServices, Deployments, Pods, Jobs, and the Gateway) and one
// worker over a rate-limited workqueue, enqueueing as operator.md "Runtime" says, until ctx ends.
func Run(ctx context.Context, r *Reconciler, informers dynamicinformer.DynamicSharedInformerFactory) error {
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer q.ShutDown()
	// A client's request for a sleeping model starts a pass (Reconciler.Requested, P05 D7).
	r.setEnqueue(q.Add)

	// A change to a ModelService enqueues itself; one to a Deployment or Pod, the ModelService named
	// by its model label; one to a Job, every ModelService whose source and resolvedRevision match
	// the Job's repo annotation and revision label.
	msInformer := informers.ForResource(kube.ModelServices).Informer()
	byName := enqueuer{q: q, name: func(u *unstructured.Unstructured) string { return u.GetName() }}
	byModelLabel := enqueuer{q: q, name: func(u *unstructured.Unstructured) string {
		return u.GetLabels()[platform.ModelLabel]
	}}
	// v0.6: a base's adapters have a key of their own in the same queue, adapters/<BASE> (operator.md
	// "Adapters"). Without Reconciler.Syncer (a test, a local run) no such key is added, and the
	// Adapters resource is never asked for.
	var adStore cache.Store
	if r.Syncer != nil {
		adInformer := informers.ForResource(kube.Adapters).Informer()
		adStore = adInformer.GetStore()
		if _, err := adInformer.AddEventHandler(adapterKeys{q: q, base: adapterBase, all: everyBase(adStore), onGen: true}.funcs()); err != nil {
			return err
		}
		// A ModelService's own changes, its delete and its status included, start its adapters'
		// pass; its creation and deletion reach every base's, since a name can matter to another
		// base. A Pod's reach its model's the same way.
		if _, err := msInformer.AddEventHandler(adapterKeys{q: q, base: (*unstructured.Unstructured).GetName, all: everyBase(adStore)}.funcs()); err != nil {
			return err
		}
		if _, err := informers.ForResource(kube.Pods).Informer().AddEventHandler(adapterKeys{q: q, base: podModel}.funcs()); err != nil {
			return err
		}
	}
	for _, h := range []struct {
		informer cache.SharedIndexInformer
		handler  cache.ResourceEventHandler
	}{
		{msInformer, byName.funcs()},
		{informers.ForResource(kube.Deployments).Informer(), byModelLabel.funcs()},
		{informers.ForResource(kube.Pods).Informer(), byModelLabel.funcs()},
		{informers.ForResource(kube.Jobs).Informer(), jobEnqueuer(msInformer.GetStore(), adStore, q)},
	} {
		if _, err := h.informer.AddEventHandler(h.handler); err != nil {
			return err
		}
	}

	informers.Start(ctx.Done())
	for gvr, ok := range informers.WaitForCacheSync(ctx.Done()) {
		if !ok {
			slog.Warn("informers not synced; stopping", "gvr", gvr.String())
			return nil
		}
	}

	// v0.4 (D16, the route review's R4): the operator's pod gives up the pool labels of models that are
	// gone, before the first pass and every PoolSweepInterval after. Without POD_NAME there are none.
	if r.PodName == "" {
		slog.Warn(LogNoPodName)
	}
	sweepPoolLabels(ctx, r, msInformer.GetStore())
	go func() {
		t := time.NewTicker(PoolSweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				sweepPoolLabels(ctx, r, msInformer.GetStore())
			}
		}
	}()

	go work(ctx, r, q)

	<-ctx.Done()
	q.ShutDown()
	return nil
}

// sweepPoolLabels runs one sweep with the names of the ModelServices in store that aren't being deleted,
// sorted, and logs a failure (LogSweepFailed): the next sweep tries again.
func sweepPoolLabels(ctx context.Context, r *Reconciler, store cache.Store) {
	var names []string
	for _, obj := range store.List() {
		if u := asUnstructured(obj); u != nil && u.GetDeletionTimestamp() == nil {
			names = append(names, u.GetName())
		}
	}
	sort.Strings(names)
	if err := r.SweepPoolLabels(ctx, names); err != nil {
		slog.Warn(LogSweepFailed, "err", err.Error())
	}
}

// enqueuer adds to the workqueue the ModelService name an event's object names.
type enqueuer struct {
	q    workqueue.TypedRateLimitingInterface[string]
	name func(*unstructured.Unstructured) string
}

// funcs is the event handler: every kind of event enqueues the same name.
func (e enqueuer) funcs() cache.ResourceEventHandlerFuncs {
	handle := func(obj any) {
		u := asUnstructured(obj)
		if u == nil {
			return
		}
		if name := e.name(u); name != "" {
			e.q.Add(name)
		}
	}
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    handle,
		UpdateFunc: func(_, newObj any) { handle(newObj) },
		DeleteFunc: handle,
	}
}

// jobEnqueuer enqueues every ModelService whose source and resolvedRevision match a fetch Job's
// repo annotation and revision label, reading the ModelServices from the informer's store — and,
// when the operator has a syncer, the adapters' key of the base of every Adapter they match.
func jobEnqueuer(store, adStore cache.Store, q workqueue.TypedRateLimitingInterface[string]) cache.ResourceEventHandlerFuncs {
	match := func(obj any) {
		job := asUnstructured(obj)
		if job == nil {
			return
		}
		repo := job.GetAnnotations()[repoAnnotation]
		revision := job.GetLabels()[platform.RevisionLabel]
		if repo == "" || revision == "" {
			return
		}
		source := "hf://" + repo
		for _, item := range store.List() {
			ms, ok := item.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			specSource, _, _ := unstructured.NestedString(ms.Object, "spec", "model", "source")
			resolved, _, _ := unstructured.NestedString(ms.Object, "status", "resolvedRevision")
			if specSource == source && resolved == revision {
				q.Add(ms.GetName())
			}
		}
		if adStore != nil {
			for _, item := range adStore.List() {
				a, ok := item.(*unstructured.Unstructured)
				if !ok {
					continue
				}
				specSource, _, _ := unstructured.NestedString(a.Object, "spec", "source")
				resolved, _, _ := unstructured.NestedString(a.Object, "status", "resolvedRevision")
				if specSource == source && resolved == revision {
					q.Add(AdaptersKey(adapterBase(a)))
				}
			}
		}
	}
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    match,
		UpdateFunc: func(_, newObj any) { match(newObj) },
		DeleteFunc: match,
	}
}

// adapterKeys adds the adapters' keys an event adds (operator.md "Adapters", "The queue"): the key
// of the base the object names, and — for an Adapter's or a ModelService's creation or deletion, or
// an Adapter's generation change — the key of the base of every Adapter, since a name can matter to
// another base. A name that matters only to its own base's pass never waits for one of those.
type adapterKeys struct {
	q     workqueue.TypedRateLimitingInterface[string]
	base  func(*unstructured.Unstructured) string // the base whose adapters' key the object adds
	all   func() []string                         // the adapters' key of every Adapter's base
	onGen bool                                    // an update adds every base's key only on a generation change
}

// funcs is the event handler.
func (e adapterKeys) funcs() cache.ResourceEventHandlerFuncs {
	handle := func(obj any, everything bool) {
		u := asUnstructured(obj)
		if u == nil {
			return
		}
		if b := e.base(u); b != "" {
			e.q.Add(AdaptersKey(b))
		}
		if everything && e.all != nil {
			for _, k := range e.all() {
				e.q.Add(k)
			}
		}
	}
	return cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj any) { handle(obj, true) },
		UpdateFunc: func(oldObj, newObj any) {
			u := asUnstructured(newObj)
			if u == nil {
				return
			}
			old := asUnstructured(oldObj) // a resync's own event passes, as a model's does: the safety net
			handle(newObj, e.onGen && old != nil && old.GetGeneration() != u.GetGeneration())
		},
		DeleteFunc: func(obj any) { handle(obj, true) },
	}
}

// adapterBase is the base an Adapter is served by: spec.base.
func adapterBase(u *unstructured.Unstructured) string {
	b, _, _ := unstructured.NestedString(u.Object, "spec", "base")
	return b
}

// podModel is the model a pod serves: its podserve.dev/model label.
func podModel(u *unstructured.Unstructured) string {
	return u.GetLabels()[platform.ModelLabel]
}

// everyBase is the adapters' key of the base of every Adapter in the store.
func everyBase(store cache.Store) func() []string {
	return func() []string {
		var out []string
		for _, item := range store.List() {
			if u := asUnstructured(item); u != nil {
				if b := adapterBase(u); b != "" {
					out = append(out, AdaptersKey(b))
				}
			}
		}
		return out
	}
}

// work is the one worker: reconcile a name — a ModelService's pass, or, for a key that begins with
// the adapters' prefix, the pass of that base's adapters — re-add it as the Result says, or with the
// queue's rate limit after an error (an API call that failed).
func work(ctx context.Context, r *Reconciler, q workqueue.TypedRateLimitingInterface[string]) {
	for {
		name, shutdown := q.Get()
		if shutdown {
			return
		}
		var res Result
		var err error
		if base, ok := strings.CutPrefix(name, AdaptersKeyPrefix); ok {
			res, err = r.ReconcileAdapters(ctx, base)
		} else {
			res, err = r.Reconcile(ctx, name)
		}
		q.Done(name)
		if err != nil {
			slog.Error("reconciling", "model", name, "err", err.Error())
			q.AddRateLimited(name)
			continue
		}
		q.Forget(name)
		switch {
		case res.RequeueAfter > 0:
			q.AddAfter(name, res.RequeueAfter)
		case res.Requeue:
			q.Add(name)
		}
	}
}

// asUnstructured is an event's object, unwrapping the tombstone a delete missed by the watch
// delivers; nil when it is neither.
func asUnstructured(obj any) *unstructured.Unstructured {
	switch o := obj.(type) {
	case *unstructured.Unstructured:
		return o
	case cache.DeletedFinalStateUnknown:
		if u, ok := o.Obj.(*unstructured.Unstructured); ok {
			return u
		}
	}
	return nil
}
