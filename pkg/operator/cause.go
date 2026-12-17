package operator

// cause.go is why a scale-up failed or was refused, from the cluster autoscaler's log
// (docs/design/operator.md "The autoscaler's cause"), in the words a model's reason message ends with.

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/gcp"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/quota"
)

// causeEvent is the event an autoscaler query is about: the diagnosis' reason, pod, zones and time,
// enough to tell it from the next one (D16).
type causeEvent struct {
	reason kube.Reason
	pod    string
	zones  []string
	at     time.Time
}

// causeMemo is the model's last autoscaler query (D16): the event it was about, when the query was
// made, and what it found. A query that failed is remembered with no cause.
type causeMemo struct {
	event causeEvent
	at    time.Time
	cause gcp.Cause
}

// theSame reports whether ev is the event the memo was asked about: the same reason, pod and zones,
// and a time that Equal calls the same.
func (m causeMemo) theSame(ev causeEvent) bool {
	return m.event.reason == ev.reason && m.event.pod == ev.pod &&
		slices.Equal(m.event.zones, ev.zones) && m.event.at.Equal(ev.at)
}

// lastCause returns the model's last autoscaler query, if this process made one.
func (r *Reconciler) lastCause(name string) (causeMemo, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	memo, ok := r.causes[name]
	return memo, ok
}

// noteCause records the model's last autoscaler query.
func (r *Reconciler) noteCause(name string, memo causeMemo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.causes == nil {
		r.causes = make(map[string]causeMemo)
	}
	r.causes[name] = memo
}

// scaleUpCause is the autoscaler's cause for a failed or refused scale-up (D16), word for word, to
// add to the reason message; "" for none. With the memo of the model's last query, and now the
// pass' time:
//
//   - the same event (the same reason, pod, zones and time), and a cause was found: the memo's
//     cause, with no query, however long ago the query was;
//   - the same event with no cause found (a query that failed is remembered as one), or an event
//     that names no zone and differs from the memo's only in its time (a refusal the autoscaler
//     repeats): the memo's answer, and a query once CauseInterval has passed since the last one;
//   - any other event: a query at once, and never the last event's cause — also when the query
//     fails.
//
// The window asked about runs from CauseWindow before the event to now; an event with a zero time
// counts as now. A Logging error is logged, and the reason stays without a cause.
func (r *Reconciler) scaleUpCause(ctx context.Context, ms *v1alpha1.ModelService, plat platform.Platform,
	res profile.Result, d kube.Diagnosis, now time.Time,
) string {
	ev := causeEvent{reason: d.Reason, pod: d.Pod, zones: d.Zones, at: d.EventAt}
	memo, ok := r.lastCause(ms.Name)
	found := memo.cause.Kind != gcp.CauseNone
	ask := true // any other event is asked about at once
	if ok {
		switch {
		case memo.theSame(ev):
			// a cause that was found stands for its event, however old
			ask = !found && now.Sub(memo.at) >= CauseInterval
		case len(ev.zones) == 0 && len(memo.event.zones) == 0 &&
			memo.event.reason == ev.reason && memo.event.pod == ev.pod:
			// the same refusal, only its time having moved
			ask = now.Sub(memo.at) >= CauseInterval
		}
	}
	if !ask {
		return causeText(memo.cause, plat, res, ms)
	}
	from := now.Add(-CauseWindow)
	if !ev.at.IsZero() {
		from = ev.at.Add(-CauseWindow)
	}
	cause, err := r.GCP.ScaleUpCause(ctx, plat.Project, gcp.ScaleUpEvent{Pod: ev.pod, Zones: ev.zones, At: ev.at}, from, now)
	if err != nil {
		slog.Warn("cloud logging failed; the reason stays without its cause", "model", ms.Name, "err", err.Error())
	}
	r.noteCause(ms.Name, causeMemo{event: ev, at: now, cause: cause})
	return causeText(cause, plat, res, ms)
}

// causeText renders one Cause as operator.md's table gives it: the quota names its metric (the
// catalogue's for the profile's GPU type, spot unless the spec says otherwise), a stockout doesn't,
// and anything else says nothing. A spot model with both metrics names both (CauseQuotaSpot): the
// operator can't read quota values, and a spot limit of 0 runs on the standard one (D3, D16).
func causeText(c gcp.Cause, plat platform.Platform, res profile.Result, ms *v1alpha1.ModelService) string {
	zone := ""
	if c.Zone != "" {
		zone = " in " + c.Zone
	}
	switch c.Kind {
	case gcp.CauseQuota:
		spot := ms.Spec.Accelerator.Spot == nil || *ms.Spec.Accelerator.Spot
		cat, _, err := modelservice.Catalog()
		if err != nil {
			return fmt.Sprintf(CauseQuotaNoMetr, zone) // the embedded catalogue is broken; it names no metric
		}
		spotMetric, odMetric := quota.MetricFor(cat, res.GPUType, quota.Spot), quota.MetricFor(cat, res.GPUType, quota.OnDemand)
		if spot && spotMetric != "" && odMetric != "" {
			return fmt.Sprintf(CauseQuotaSpot, zone, spotMetric, plat.Region, odMetric)
		}
		if metric := quota.MetricFor(cat, res.GPUType, quota.CapacityOf(spot)); metric != "" {
			return fmt.Sprintf(CauseQuota, zone, metric, plat.Region)
		}
		return fmt.Sprintf(CauseQuotaNoMetr, zone)
	case gcp.CauseOutOfResources:
		return fmt.Sprintf(CauseNoCapacity, zone)
	default:
		return ""
	}
}
