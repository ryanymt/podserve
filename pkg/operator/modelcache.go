package operator

// modelcache.go records what is cached for each model revision in its ModelCache (docs/design/operator.md
// "ModelCache"; v0.4, P06 D7, D13): the weights from the fetch, and each engine configuration's compile cache
// from its pods' launchers. The snapshot item is snapshot.go's (T19).
//
// Neither hook ever fails a pass (operator.md): a ModelCache that can't be read or written is logged at WARN
// (LogModelCacheFailed, with the model and the cache's name) and the pass goes on, and a cluster that serves
// no ModelCache is logged once per process (LogNoModelCache) and records nothing at all.

import (
	"context"
	"log/slog"
	"reflect"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

// recordFetch is called by step 6 once st.Fetch says what this pass found (running, failed, or complete:
// reused, cached or copied), before the pass writes the status. It records the weights' state on the
// revision's ModelCache, and for a copied fetch puts the Job's bytes (state.Bytes) in st.Fetch.Bytes.
func (r *Reconciler) recordFetch(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, state kube.FetchJobState) {
	if st.Fetch == nil {
		return
	}
	// Only a copied fetch has bytes, and only when its done event says how many (operator.md).
	if st.Fetch.Outcome == v1alpha1.FetchCopied && state.Bytes > 0 {
		st.Fetch.Bytes = state.Bytes
	}
	repo, err := platform.RepoFromSource(ms.Spec.Model.Source)
	if err != nil {
		return // the pass validated the source at step 4; this can't happen
	}
	now := metav1.NewTime(r.Clock.Now())
	r.writeCache(ctx, ms, repo, st.ResolvedRevision, func(s *v1alpha1.ModelCacheStatus) {
		w := v1alpha1.CachedWeights{UpdatedAt: now}
		switch st.Fetch.Outcome {
		case v1alpha1.FetchRunning:
			w.State = v1alpha1.CachePending
		case v1alpha1.FetchFailed:
			w.State, w.Code = v1alpha1.CacheFailed, st.Fetch.Code
		case v1alpha1.FetchCopied:
			w.State = v1alpha1.CachePresent
			if state.Bytes > 0 {
				w.Bytes = state.Bytes
			}
		default: // cached or reused: present
			w.State = v1alpha1.CachePresent
		}
		if w.Bytes == 0 && s.Weights != nil {
			// The recorded size stays through every outcome (v0.5): a revision's files never change,
			// and a second model of it, or a redeploy after the Job has expired, fetches again and
			// finds them there. A copied fetch with a size replaces it above.
			w.Bytes = s.Weights.Bytes
		}
		if s.Weights != nil && s.Weights.State == w.State && s.Weights.Bytes == w.Bytes && s.Weights.Code == w.Code {
			return // already as recorded: a fetch that runs for minutes writes once at each end, not at every poll
		}
		s.Weights = &w
	})
}

// recordCaches is called by step 8 right after the pass has read the model's serving objects, before any
// status write of steps 8 and 9. It sets st.CacheKey (render.CacheKey(in), the pods' podserve.dev/cache-key
// label, with the compile cache on or off), and while a start is under way (st.LastStart without readyAt)
// touches the revision's ModelCache entry for that key and records the launchers' reports on it.
func (r *Reconciler) recordCaches(ctx context.Context, ms *v1alpha1.ModelService, st *v1alpha1.ModelServiceStatus, in render.Input, serving kube.Serving) {
	key := render.CacheKey(in)
	st.CacheKey = key // every pass of step 8 writes it, started or not (operator.md)
	if st.LastStart == nil || st.LastStart.ReadyAt != nil {
		return // a Ready model's pass reads no report and makes no ModelCache request
	}
	startedAt := st.LastStart.StartedAt.Time
	first := !r.startTouched(ms.Name, startedAt)
	// The reports of the model's running pods that have started (none started: no read); a pod that can't
	// be read, or whose report is for another key ("" with the cache off, an older template), says nothing.
	var item *v1alpha1.CachedItem
	if r.Launchers != nil {
		var started []unstructured.Unstructured
		for _, pod := range kube.RunningPods(serving) {
			if kube.PodStarted(pod) {
				started = append(started, pod)
			}
		}
		if len(started) > 0 {
			item = compileItem(key, r.Launchers.Reports(ctx, started))
		}
	}
	if !first && item == nil {
		return // nothing this pass could change, so much as a read of the ModelCache
	}
	now := metav1.NewTime(r.Clock.Now())
	change := func(s *v1alpha1.ModelCacheStatus) {
		if s.Weights == nil {
			// A revision fetched before v0.4 has its attempt's step 6 behind it, and step 8 runs only once
			// the weights are in the bucket: its first write records them present, with no bytes (operator.md).
			s.Weights = &v1alpha1.CachedWeights{State: v1alpha1.CachePresent, UpdatedAt: now}
		}
		if !first && !entryChanged(s.FindEntry(key), item) {
			return // the entry is already as this pass would leave it: not even touched
		}
		e := s.Entry(key, now) // to the front, lastUsedAt now
		e.GPUType = in.Profile.GPUType
		if entryChanged(e, item) { // a rejected compile cache stays as it is
			stored := *item
			if stored.Bytes == 0 && e.CompileCache != nil && e.CompileCache.State == stored.State {
				stored.Bytes = e.CompileCache.Bytes // a report without bytes keeps the bytes
			}
			stored.UpdatedAt = now
			e.CompileCache = &stored
		}
	}
	if r.writeCache(ctx, ms, in.Repo, in.Revision, change) && first {
		r.noteStartTouched(ms.Name, startedAt) // remembered only once the write went through
	}
}

// entryChanged says whether the reports' item is news for the key's entry as the status has it (nil
// when there is none): item says something of what is stored, and not what the entry already records.
func entryChanged(e *v1alpha1.CacheEntry, item *v1alpha1.CachedItem) bool {
	if item == nil { // off, pending and error, and every pod unread or of another key: nothing to say
		return false
	}
	if e != nil && e.CompileCache != nil && e.CompileCache.State == v1alpha1.CacheRejected {
		return false // a rejected compile cache stays as it is until removed by hand (operator.md)
	}
	return e == nil || e.CompileCache == nil || e.CompileCache.State != item.State ||
		(item.Bytes > 0 && e.CompileCache.Bytes != item.Bytes) || e.CompileCache.Message != item.Message
}

// compileItem is what a round of reports makes out for the key, the strongest report winning:
// rejected, then present, then pending, then absent (operator.md). nil: none of them does.
func compileItem(key string, reports []kube.PodReport) *v1alpha1.CachedItem {
	var best *v1alpha1.CachedItem
	for _, pr := range reports {
		if pr.Err != nil || pr.Report.CacheKey != key {
			continue
		}
		var item v1alpha1.CachedItem
		switch pr.Report.CompileCache.State {
		case "hit", "stored", "exists":
			item.State = v1alpha1.CachePresent
			if b := pr.Report.CompileCache.Bytes; b > 0 {
				item.Bytes = b
			}
		case "miss":
			item.State = v1alpha1.CachePending // vLLM is compiling, and the launcher stores it next
		case "not-stored":
			item.State = v1alpha1.CacheAbsent
		case "rejected":
			item.State, item.Message = v1alpha1.CacheRejected, pr.Report.CompileCache.Error
		default: // off, pending, error: nothing of what is stored
			continue
		}
		if best == nil || itemStrength(item.State) > itemStrength(best.State) {
			best = &item
		}
	}
	return best
}

// itemStrength ranks the item states the strongest-report rule compares.
func itemStrength(s v1alpha1.CacheState) int {
	switch s {
	case v1alpha1.CacheRejected:
		return 3
	case v1alpha1.CachePresent:
		return 2
	case v1alpha1.CachePending:
		return 1
	default: // absent
		return 0
	}
}

// writeCache is the ModelCache write behind both hooks: it reads the revision's ModelCache — creating
// it, with its spec and no owner reference, when there is none (a status given with a create is dropped,
// so the status is written below, through /status) — lets change set the status as this pass records it,
// and writes it only when it changed, reading once more in the same pass on a conflict. It is false,
// with LogModelCacheFailed, when the record can't be made this pass; a cluster that serves no ModelCache
// logs LogNoModelCache once and records nothing.
func (r *Reconciler) writeCache(ctx context.Context, ms *v1alpha1.ModelService, repo, revision string, change func(*v1alpha1.ModelCacheStatus)) bool {
	name := platform.ModelCacheName(repo, revision)
	served, err := r.serves(kube.ModelCaches)
	if err != nil {
		r.cacheFailed(ms, name, err)
		return false
	}
	if !served {
		r.logNoCache()
		return false
	}
	// The ModelCache as the API server has it, made when there is none.
	read := func() (*v1alpha1.ModelCache, error) {
		mc, err := r.Kube.GetModelCache(ctx, name)
		if err != nil || mc != nil {
			return mc, err
		}
		return r.Kube.CreateModelCache(ctx, &v1alpha1.ModelCache{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: platform.Namespace},
			Spec:       v1alpha1.ModelCacheSpec{Repo: repo, Revision: revision},
		})
	}
	for tries := 0; ; tries++ {
		mc, err := read()
		if err != nil {
			r.cacheFailed(ms, name, err)
			return false
		}
		before := mc.Status.DeepCopy()
		change(&mc.Status)
		if reflect.DeepEqual(before, &mc.Status) {
			return true // the status is already as recorded: no write
		}
		if _, err := r.Kube.UpdateModelCacheStatus(ctx, mc); err == nil {
			return true
		} else if !apierrors.IsConflict(err) || tries > 0 {
			r.cacheFailed(ms, name, err)
			return false
		}
		// A conflict: the status is read again in the same pass, once.
	}
}

// cacheFailed is the WARN that keeps a ModelCache problem from ever being a reason for a model to wait.
func (r *Reconciler) cacheFailed(ms *v1alpha1.ModelService, name string, err error) {
	slog.Warn(LogModelCacheFailed, "model", ms.Name, "cache", name, "err", err)
}

// logNoCache is LogNoModelCache, once per process: without the resource nothing can be recorded, and
// the message is worth seeing only the first time.
func (r *Reconciler) logNoCache() {
	r.mu.Lock()
	first := !r.noCacheLogged
	r.noCacheLogged = true
	r.mu.Unlock()
	if first {
		slog.Warn(LogNoModelCache)
	}
}

// startTouched says whether this process has already touched the ModelCache entry of the model's start
// begun at startedAt (operator.md, "ModelCache"): its later passes read reports only to change something.
func (r *Reconciler) startTouched(name string, startedAt time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cacheStarts[name] == startedAt
}

// noteStartTouched remembers that the entry of the start begun at startedAt has been touched, so a
// pass that finds nothing new reads no ModelCache at all.
func (r *Reconciler) noteStartTouched(name string, startedAt time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cacheStarts == nil {
		r.cacheStarts = make(map[string]time.Time)
	}
	r.cacheStarts[name] = startedAt
}
