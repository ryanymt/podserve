package kube

// fetch.go manages the per-revision fetch Job.

import (
	"context"
	"encoding/json"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ryanymt/podserve/pkg/platform"
)

// fetchEvent is the fetch Job's final event, written as one JSON line to the pod's termination log
// (platform.md): {"event":"done"|"cached"|...}, with "code" only on errors and "bytes" only on a
// done event, the size of what the fetch copied.
type fetchEvent struct {
	Event string `json:"event"`
	Code  string `json:"code"`
	Bytes int64  `json:"bytes"`
}

// jobPhase says where a fetch Job is. A Job without status yet counts as running.
type jobPhase int

const (
	jobRunning jobPhase = iota
	jobComplete
	jobFailed
)

// phaseOfJob classifies a Job: succeeded (a succeeded count or a Complete condition) wins, then a
// Failed condition.
func phaseOfJob(u *unstructured.Unstructured) jobPhase {
	if conditionStatus(u.Object, "Complete") == string(corev1.ConditionTrue) {
		return jobComplete
	}
	if n, _, _ := unstructured.NestedInt64(u.Object, "status", "succeeded"); n > 0 {
		return jobComplete
	}
	if conditionStatus(u.Object, "Failed") == string(corev1.ConditionTrue) {
		return jobFailed
	}
	return jobRunning
}

// EnsureFetchJob makes sure the revision's fetch Job has completed: a completed Job with this name
// already there -> FetchReused, without creating anything; a running one -> wait for it; a failed
// one -> delete it, then create it again; none -> create it. While waiting it reports StageFetch
// once. When the Job succeeds, the outcome comes from its pod's termination message
// ({"event":"cached"} -> FetchCached, anything else -> FetchCopied). When it fails, the error is a
// *FetchError with the code from the failed pod's termination message.
func (c *Client) EnsureFetchJob(ctx context.Context, job *batchv1.Job) (FetchOutcome, error) {
	clk, poll, timeout := c.waitParams()
	progress := newProgress(c)
	name := job.GetName()

	// First make sure a Job that isn't already finished exists under this name: a completed one is
	// reused as it is, a failed one is deleted so that the next pass can create it again.
	for {
		got, err := c.jobs().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			u, err := toUnstructured(job)
			if err != nil {
				return "", err
			}
			u.SetAPIVersion("batch/v1")
			u.SetKind("Job")
			if _, err := c.apply(ctx, Jobs, platform.Namespace, u); err != nil {
				return "", err
			}
			break
		}
		if err != nil {
			return "", err
		}
		switch phaseOfJob(got) {
		case jobComplete:
			return FetchReused, nil
		case jobFailed:
			if err := c.jobs().Delete(ctx, name, deleteBackground()); err != nil && !apierrors.IsNotFound(err) {
				return "", err
			}
			continue
		}
		break
	}
	progress.reach(StageFetch)

	// Then wait for the Job to finish; its pod's termination message says how it went.
	start := clk.Now()
	for {
		got, err := c.jobs().Get(ctx, name, metav1.GetOptions{})
		if err != nil && !transient(err) {
			return "", err
		}
		if err != nil { // the API server was briefly unavailable: keep waiting, until the timeout
			if clk.Now().Sub(start) >= timeout {
				return "", &TimeoutError{Stage: StageFetch, After: timeout}
			}
			clk.Sleep(poll)
			continue
		}
		switch phaseOfJob(got) {
		case jobComplete:
			ev, err := c.terminationEvent(ctx, got)
			if err != nil {
				return "", err
			}
			if ev != nil && ev.Event == "cached" {
				return FetchCached, nil
			}
			return FetchCopied, nil
		case jobFailed:
			code := "UNKNOWN"
			ev, err := c.terminationEvent(ctx, got)
			if err != nil {
				return "", err
			}
			if ev != nil && ev.Code != "" {
				code = ev.Code
			}
			return "", &FetchError{Code: code}
		}
		if clk.Now().Sub(start) >= timeout {
			return "", &TimeoutError{Stage: StageFetch, After: timeout}
		}
		clk.Sleep(poll)
	}
}

// terminationEvent reads the fetch Job's pod termination message (the dynamic client cannot read
// logs; platform.md), parsed as the fetch job's final event. Only pods owned by this Job (its UID)
// count: an earlier Job of the same name may have left pods behind. Of those, the one that
// terminated last wins. It returns nil when no such pod carries a parsable message.
func (c *Client) terminationEvent(ctx context.Context, job *unstructured.Unstructured) (*fetchEvent, error) {
	pods, err := c.pods().List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job.GetName()})
	if err != nil {
		return nil, err
	}
	var best *fetchEvent
	var bestAt string
	for i := range pods.Items {
		if !ownedBy(&pods.Items[i], job.GetUID()) {
			continue
		}
		statuses, found, _ := unstructured.NestedSlice(pods.Items[i].Object, "status", "containerStatuses")
		if !found {
			continue
		}
		for _, s := range statuses {
			cs, ok := s.(map[string]any)
			if !ok {
				continue
			}
			terminated, found, _ := unstructured.NestedMap(cs, "state", "terminated")
			if !found {
				continue
			}
			var ev fetchEvent
			if json.Unmarshal([]byte(firstString(terminated, "message")), &ev) != nil {
				continue
			}
			if at := firstString(terminated, "finishedAt"); best == nil || at > bestAt { // RFC 3339 sorts as text
				best, bestAt = &ev, at
			}
		}
	}
	return best, nil
}

// ownedBy reports whether obj has an owner reference to uid.
func ownedBy(obj *unstructured.Unstructured, uid types.UID) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.UID == uid {
			return true
		}
	}
	return false
}

// deleteBackground deletes dependents too. The API default for batch/v1 Jobs is to orphan their pods
// (and with them the fetch Job's volume): found live in P01 T11.
func deleteBackground() metav1.DeleteOptions {
	p := metav1.DeletePropagationBackground
	return metav1.DeleteOptions{PropagationPolicy: &p}
}

// FetchJobState reads the fetch Job named name once, without waiting or changing anything: whether
// it exists, its phase, and for a finished Job what its pod's termination message says (the
// operator's poll; docs/design/operator.md, step 6). A complete Job's Outcome is FetchCached or
// FetchCopied, and a copied one's Bytes is its done event's "bytes" (0 when the event has none); a
// failed Job's Code is its error code, or "UNKNOWN".
func (c *Client) FetchJobState(ctx context.Context, name string) (FetchJobState, error) {
	got, err := c.jobs().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return FetchJobState{}, nil
	}
	if err != nil {
		return FetchJobState{}, err
	}
	st := FetchJobState{Exists: true, Phase: JobRunning}
	switch phaseOfJob(got) {
	case jobComplete:
		st.Phase, st.Outcome = JobComplete, FetchCopied
		ev, err := c.terminationEvent(ctx, got)
		if err != nil {
			return FetchJobState{}, err
		}
		if ev != nil && ev.Event == "cached" {
			st.Outcome = FetchCached // a cached fetch copied nothing, so it has no bytes
		} else if ev != nil {
			st.Bytes = ev.Bytes
		}
	case jobFailed:
		st.Phase, st.Code = JobFailed, "UNKNOWN"
		ev, err := c.terminationEvent(ctx, got)
		if err != nil {
			return FetchJobState{}, err
		}
		if ev != nil && ev.Code != "" {
			st.Code = ev.Code
		}
		st.FailedAt = conditionTime(got.Object, "Failed")
	}
	return st, nil
}

// CreateFetchJob server-side applies a fetch Job (render.FetchJob), as EnsureFetchJob does.
func (c *Client) CreateFetchJob(ctx context.Context, job *batchv1.Job) error {
	u, err := toUnstructured(job)
	if err != nil {
		return err
	}
	u.SetAPIVersion("batch/v1")
	u.SetKind("Job")
	_, err = c.apply(ctx, Jobs, platform.Namespace, u)
	return err
}

// DeleteFetchJob deletes a fetch Job and its pods; a Job that is already gone is not an error.
func (c *Client) DeleteFetchJob(ctx context.Context, name string) error {
	if err := c.jobs().Delete(ctx, name, deleteBackground()); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// conditionTime is the lastTransitionTime of obj's status condition of the given type, zero when
// there is none or it doesn't parse.
func conditionTime(obj map[string]any, kind string) time.Time {
	conds, _, _ := unstructured.NestedSlice(obj, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok || firstString(m, "type") != kind {
			continue
		}
		t, err := time.Parse(time.RFC3339, firstString(m, "lastTransitionTime"))
		if err != nil {
			return time.Time{}
		}
		return t
	}
	return time.Time{}
}
