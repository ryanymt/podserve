package operator_test

// Parked spine test (P05 T3) for T14: `git mv` it to pkg/operator/cause_test.go, unchanged. The autoscaler's
// cause is the event's own (docs/design/operator.md, "The autoscaler's cause"; P05 V5): which event is asked about,
// when it is asked about again, and over which window. It uses harness_v03_test.go.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/gcp"
)

// causeLog is the autoscaler's log: it answers by the event's zone, and keeps what it was asked.
type causeLog struct {
	*fakeGCP
	byZone map[string]gcp.Cause // "" for an event without zones
	err    error
	asked  []gcp.ScaleUpEvent
	from   time.Time
	to     time.Time
}

func (c *causeLog) ScaleUpCause(_ context.Context, project string, ev gcp.ScaleUpEvent, from, to time.Time) (gcp.Cause, error) {
	c.asked, c.from, c.to = append(c.asked, ev), from, to
	if c.err != nil || project != "my-project" {
		return gcp.Cause{}, c.err
	}
	zone := ""
	if len(ev.Zones) > 0 {
		zone = ev.Zones[0]
	}
	return c.byZone[zone], nil
}

const (
	zoneA = "us-central1-a"
	zoneB = "us-central1-b"
)

func noCapacity(zone string) gcp.Cause {
	return gcp.Cause{Kind: gcp.CauseOutOfResources, MessageID: gcp.MsgOutOfResources, Zone: zone, At: t0}
}

func failedIn(zone string) string {
	return "Node scale up in zones " + zone + " associated with this pod failed: GCE out of resources. Pod is at risk of not being scheduled."
}

// waitingForANode is Qwen3-8B with its one pod waiting for a node, 1 hour after t0, and the log it asks.
func waitingForANode(t *testing.T) (*harness, *causeLog) {
	t.Helper()
	h, _, _ := newStartHarness(t)
	log := &causeLog{fakeGCP: h.gcp, byZone: map[string]gcp.Cause{}}
	h.r.GCP = log
	h.toServing(qwen, qwenSource, withTimeout("12h", nil))
	h.reconcile(qwen)
	h.pods(fakekube.StageUnscheduled)
	h.clock.now = t0.Add(time.Hour)
	return h, log
}

func (h *harness) wantReason(when, reason, message string) {
	h.t.Helper()
	if st := h.status(qwen); st.Reason != reason || st.ReasonMessage != message {
		h.t.Errorf("%s:\n got %s %q\nwant %s %q", when, st.Reason, st.ReasonMessage, reason, message)
	}
}

func TestTheCauseIsTheEvents(t *testing.T) {
	h, log := waitingForANode(t)
	log.byZone[zoneA], log.byZone[zoneB] = noCapacity(zoneA), noCapacity(zoneB)
	inB := h.clock.now.Add(-10 * time.Second)
	h.event(0, "FailedScaleUp", failedIn(zoneB), inB)
	h.pass(0)
	h.wantReason("a stockout in b", "FailedScaleUp", failedIn(zoneB)+" (autoscaler: no capacity for a scale-up in us-central1-b)")
	if len(log.asked) != 1 {
		t.Fatalf("%d queries, want 1", len(log.asked))
	}
	ev := log.asked[0]
	if !strings.HasPrefix(ev.Pod, qwen+"-") || len(ev.Zones) != 1 || ev.Zones[0] != zoneB || !ev.At.Equal(inB) {
		t.Errorf("asked about %+v, want the event's pod, zone and time", ev)
	}
	if !log.from.Equal(inB.Add(-time.Hour)) || !log.to.Equal(h.clock.now) {
		t.Errorf("asked about %v to %v, want an hour before the event to now", log.from, log.to)
	}

	// The same event keeps its cause, with no further query, whatever the log has meanwhile.
	log.byZone[zoneB] = gcp.Cause{Kind: gcp.CauseQuota, MessageID: gcp.MsgQuotaExceeded, Zone: zoneB, At: t0}
	for i := 0; i < 10; i++ {
		h.pass(time.Minute)
		h.wantReason("the same event", "FailedScaleUp", failedIn(zoneB)+" (autoscaler: no capacity for a scale-up in us-central1-b)")
	}
	if len(log.asked) != 1 {
		t.Errorf("the same event was asked about %d times", len(log.asked))
	}

	// The autoscaler tries the next zone: the cause follows in the same pass, also seconds after the last query.
	h.event(0, "FailedScaleUp", failedIn(zoneA), h.clock.now)
	h.pass(5 * time.Second)
	h.wantReason("a stockout in a", "FailedScaleUp", failedIn(zoneA)+" (autoscaler: no capacity for a scale-up in us-central1-a)")
	log.byZone[zoneB] = gcp.Cause{}
	h.event(0, "FailedScaleUp", failedIn(zoneB), h.clock.now)
	h.pass(5 * time.Second)
	h.wantReason("in b again, not in the log yet", "FailedScaleUp", failedIn(zoneB))
	if len(log.asked) != 3 {
		t.Errorf("3 events, %d queries", len(log.asked))
	}
	h.checkRole()
}

// The log runs behind the events, and Cloud Logging can fail.
func TestACauseThatIsntThereYet(t *testing.T) {
	for name, set := range map[string]func(*causeLog, bool){
		"not in the log": func(l *causeLog, there bool) {
			if there {
				l.byZone[zoneB] = noCapacity(zoneB)
			}
		},
		"Cloud Logging fails": func(l *causeLog, there bool) {
			l.byZone[zoneB], l.err = noCapacity(zoneB), nil
			if !there {
				l.err = errors.New("cloud logging: HTTP 500")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, log := waitingForANode(t)
			set(log, false)
			h.event(0, "FailedScaleUp", failedIn(zoneB), h.clock.now)
			h.pass(0)
			h.wantReason("at first", "FailedScaleUp", failedIn(zoneB))
			set(log, true)
			h.pass(30 * time.Second)
			h.pass(29 * time.Second)
			if len(log.asked) != 1 {
				t.Errorf("asked %d times within a minute", len(log.asked))
			}
			h.pass(time.Second)
			h.wantReason("a minute later", "FailedScaleUp", failedIn(zoneB)+" (autoscaler: no capacity for a scale-up in us-central1-b)")
			h.pass(2 * time.Minute)
			if len(log.asked) != 2 {
				t.Errorf("asked %d times, want 2: once more after a minute, and not again", len(log.asked))
			}
		})
	}
}

// A refusal names no zone, and the autoscaler may repeat it every few seconds.
func TestTheCauseOfARefusal(t *testing.T) {
	const refused = "Pod didn't trigger scale-up: 3 in backoff after failed scale-up"
	h, log := waitingForANode(t)
	log.byZone[""] = noCapacity(zoneB)
	want := refused + " (autoscaler: no capacity for a scale-up in us-central1-b)"
	for i := 0; i < 6; i++ {
		h.event(0, "NotTriggerScaleUp", refused, h.clock.now)
		h.pass(10 * time.Second)
		h.wantReason("repeated", "NotTriggerScaleUp", want)
	}
	if len(log.asked) != 1 || log.asked[0].Zones != nil {
		t.Errorf("asked %d times within a minute, about %+v", len(log.asked), log.asked[0])
	}
	log.byZone[""] = noCapacity(zoneA)
	h.event(0, "NotTriggerScaleUp", refused, h.clock.now)
	h.pass(10 * time.Second)
	h.wantReason("a minute after the last query", "NotTriggerScaleUp", refused+" (autoscaler: no capacity for a scale-up in us-central1-a)")
	h.pass(10 * time.Minute)
	if len(log.asked) != 2 {
		t.Errorf("asked %d times, want 2: the refusal wasn't repeated since", len(log.asked))
	}

	// Another kind of event is another event, at once.
	log.byZone[zoneB] = noCapacity(zoneB)
	h.event(0, "FailedScaleUp", failedIn(zoneB), h.clock.now.Add(time.Second))
	h.pass(5 * time.Second)
	h.wantReason("then a failure", "FailedScaleUp", failedIn(zoneB)+" (autoscaler: no capacity for a scale-up in us-central1-b)")
}
