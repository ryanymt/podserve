package operator

// loop.go is the informer loop that drives the reconcile (D7, operator.md "Runtime"): dynamic
// informers on ModelServices, Deployments, Pods and Jobs in the podserve namespace feed one
// rate-limited workqueue of ModelService names, and one worker calls Reconcile per name, re-adding
// it after the Result says so, or with the rate limiter's delay after an error.

import (
	"context"
	"log/slog"
	"sort"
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
	for _, h := range []struct {
		informer cache.SharedIndexInformer
		handler  cache.ResourceEventHandler
	}{
		{msInformer, byName.funcs()},
		{informers.ForResource(kube.Deployments).Informer(), byModelLabel.funcs()},
		{informers.ForResource(kube.Pods).Informer(), byModelLabel.funcs()},
		{informers.ForResource(kube.Jobs).Informer(), jobEnqueuer(msInformer.GetStore(), q)},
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
// repo annotation and revision label, reading the ModelServices from the informer's store.
func jobEnqueuer(store cache.Store, q workqueue.TypedRateLimitingInterface[string]) cache.ResourceEventHandlerFuncs {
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
	}
	return cache.ResourceEventHandlerFuncs{
		AddFunc:    match,
		UpdateFunc: func(_, newObj any) { match(newObj) },
		DeleteFunc: match,
	}
}

// work is the one worker: reconcile a name, re-add it as the Result says, or with the queue's rate
// limit after an error (an API call that failed).
func work(ctx context.Context, r *Reconciler, q workqueue.TypedRateLimitingInterface[string]) {
	for {
		name, shutdown := q.Get()
		if shutdown {
			return
		}
		res, err := r.Reconcile(ctx, name)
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
