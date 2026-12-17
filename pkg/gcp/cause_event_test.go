package gcp

// Parked spine test (P05 T2) for T14: `git mv` it to pkg/gcp/cause_event_test.go, unchanged.
// ScaleUpCause answers about one event (V5): the failure in one of the event's zones, nearest to its time, or,
// for an event that names no zone, the latest failure before it. The log entries are P03 T9's
// recordings (testdata/gcp/): a stockout in zones c, a and b at 13:44:56, 13:45:11 and 13:45:25, and
// then scale-ups that worked at 13:49:58, 13:50:20 and 13:52:06.

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestScaleUpCauseMatchesTheEvent(t *testing.T) {
	at := func(h, m, s int) time.Time { return time.Date(2026, 11, 29, h, m, s, 0, time.UTC) }
	inZone := func(zone string, h, m, s, ns int) Cause {
		return Cause{Kind: CauseOutOfResources, MessageID: MsgOutOfResources, Zone: zone,
			At: time.Date(2026, 11, 29, h, m, s, ns, time.UTC)}
	}
	c44 := inZone("us-central1-c", 13, 44, 56, 255893660)
	a45 := inZone("us-central1-a", 13, 45, 11, 313546536)
	b45 := inZone("us-central1-b", 13, 45, 25, 260298402)
	for name, c := range map[string]struct {
		ev   ScaleUpEvent
		to   time.Time
		want Cause
	}{
		"the event's zone, not the latest result's": {ScaleUpEvent{stockPod, []string{"us-central1-a"}, at(13, 45, 11)}, at(13, 46, 0), a45},
		"another zone":                          {ScaleUpEvent{stockPod, []string{"us-central1-c"}, at(13, 44, 57)}, at(13, 46, 0), c44},
		"a scale-up that worked clears nothing": {ScaleUpEvent{stockPod, []string{"us-central1-b"}, at(13, 45, 26)}, at(13, 53, 0), b45},
		"the log entry comes after the event":   {ScaleUpEvent{stockPod, []string{"us-central1-b"}, at(13, 44, 30)}, at(13, 46, 0), b45},
		"too far apart to be the same failure":  {ScaleUpEvent{stockPod, []string{"us-central1-a"}, at(13, 50, 0)}, at(13, 53, 0), Cause{}},
		"several zones, as one event can name":  {ScaleUpEvent{stockPod, []string{"us-central1-b", "us-central1-a"}, at(13, 45, 12)}, at(13, 46, 0), a45},
		"a zone with no failure":                {ScaleUpEvent{stockPod, []string{"us-central1-f"}, at(13, 45, 26)}, at(13, 46, 0), Cause{}},
		"no zone: the latest failure":           {ScaleUpEvent{stockPod, nil, at(13, 45, 48)}, at(13, 46, 0), b45},
		"no zone, minutes later":                {ScaleUpEvent{stockPod, nil, at(13, 52, 30)}, at(13, 53, 0), b45},
		"no zone, before any failure":           {ScaleUpEvent{stockPod, nil, at(13, 40, 0)}, at(13, 46, 0), Cause{}},
		"another pod":                           {ScaleUpEvent{"no-such-pod", nil, at(13, 45, 48)}, at(13, 46, 0), Cause{}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &server{t: t, logEntries: recorded(t, "../../testdata/gcp/logging-autoscaler-out-of-resources.json")}
			cl, _ := newClient(t, s)
			got, err := cl.ScaleUpCause(context.Background(), project, c.ev, at(13, 38, 0), c.to)
			if err != nil || got != c.want {
				t.Errorf("\n got %+v, %v\nwant %+v", got, err, c.want)
			}
		})
	}
}

// Two failures in one zone, 70 s apart: the nearest in time is the event's, whichever came last.
func TestScaleUpCauseTheNearestInTime(t *testing.T) {
	decision := func(ts, id string) json.RawMessage {
		return json.RawMessage(`{"timestamp":"` + ts + `","jsonPayload":{"decision":{"eventId":"` + id +
			`","scaleUp":{"triggeringPods":[{"name":"p"}]}}}}`)
	}
	failure := func(ts, id, message string) json.RawMessage {
		return json.RawMessage(`{"timestamp":"` + ts + `","jsonPayload":{"resultInfo":{"results":[{"eventId":"` + id +
			`","errorMsg":{"messageId":"` + message + `","parameters":["https://www.googleapis.com/compute/v1/projects/p/zones/z-a/instanceGroups/g"]}}]}}}`)
	}
	s := &server{t: t, logEntries: []json.RawMessage{
		decision("2026-12-16T09:00:00Z", "one"), failure("2026-12-16T09:00:20Z", "one", MsgQuotaExceeded),
		decision("2026-12-16T09:01:10Z", "two"), failure("2026-12-16T09:01:30Z", "two", MsgOutOfResources),
	}}
	c, _ := newClient(t, s)
	from := time.Date(2026, 12, 16, 8, 59, 0, 0, time.UTC)
	for at, want := range map[int]CauseKind{21: CauseQuota, 91: CauseOutOfResources} {
		got, err := c.ScaleUpCause(context.Background(), project,
			ScaleUpEvent{Pod: "p", Zones: []string{"z-a"}, At: from.Add(time.Minute + time.Duration(at)*time.Second)}, from, from.Add(10*time.Minute))
		if err != nil || got.Kind != want {
			t.Errorf("an event at +%d s: got %+v, %v; want kind %s", at, got, err, want)
		}
	}
}
