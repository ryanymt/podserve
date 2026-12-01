package quota_test

// Parked spine test (P03, after T19's finding 5) for T2b: `git mv` it to
// pkg/quota/fallback_test.go, unchanged. The spot fallback (D3; docs/design/cli.md, plan "Quota"):
// a project without preemptible quota runs spot VMs on the standard quota (Google; seen in P02's
// run 5a and P03 T19's B7). So for a spot request with Standard set, a spot metric listed with
// limit 0 makes the check the standard metric's, and only both limits at 0 refuse.

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"

	"github.com/ryanymt/podserve/pkg/quota"
)

func spotReq(need int64) quota.Request {
	return quota.Request{Project: "my-project", Region: "us-central1", Capacity: quota.Spot, Metric: spotL4, Standard: odL4, Need: need}
}

func onlyL4(preemptibleLimit, standardLimit, standardUsage float64, withStandard bool) quota.Region {
	r := quota.Region{Name: "us-central1", Quotas: []quota.Quota{{Metric: spotL4, Limit: preemptibleLimit}}}
	if withStandard {
		r.Quotas = append(r.Quotas, quota.Quota{Metric: odL4, Limit: standardLimit, Usage: standardUsage})
	}
	return r
}

func TestEvaluateSpotFallback(t *testing.T) {
	base := quota.Check{Project: "my-project", Region: "us-central1", Capacity: quota.Spot}
	with := func(c quota.Check, f func(*quota.Check)) quota.Check { f(&c); return c }
	cases := []struct {
		name string
		req  quota.Request
		reg  quota.Region
		want quota.Check
	}{
		{"preemptible 0, standard 16: the standard quota applies", spotReq(1), region(t, "regions-preemptible-zero.json"),
			with(base, func(c *quota.Check) {
				c.Verdict, c.Metric, c.FallbackFrom, c.Need, c.Limit, c.Usage, c.Free = quota.VerdictEnough, odL4, spotL4, 1, 16, 0, 16
			})},
		{"both 0: zero, after the fallback", spotReq(1), region(t, "regions-zero.json"),
			with(base, func(c *quota.Check) {
				c.Verdict, c.Metric, c.FallbackFrom, c.Need = quota.VerdictZero, odL4, spotL4, 1
			})},
		{"preemptible 16: no fallback", spotReq(1), region(t, "regions-us-central1.json"),
			with(base, func(c *quota.Check) {
				c.Verdict, c.Metric, c.Need, c.Limit, c.Free = quota.VerdictEnough, spotL4, 1, 16, 16
			})},
		{"short on the standard quota", spotReq(2), onlyL4(0, 16, 15, true),
			with(base, func(c *quota.Check) {
				c.Verdict, c.Metric, c.FallbackFrom, c.Need, c.Limit, c.Usage, c.Free = quota.VerdictShort, odL4, spotL4, 2, 16, 15, 1
			})},
		{"preemptible 0, standard not listed: not checked, naming the standard metric", spotReq(1), onlyL4(0, 0, 0, false),
			with(base, func(c *quota.Check) {
				c.Verdict, c.Metric, c.FallbackFrom, c.Need, c.Why = quota.VerdictNotChecked, odL4, spotL4, 1, "us-central1 lists no NVIDIA_L4_GPUS quota"
			})},
		{"preemptible not listed: not checked as before, no fallback", spotReq(1), region(t, "regions-missing.json"),
			with(base, func(c *quota.Check) {
				c.Verdict, c.Metric, c.Need, c.Why = quota.VerdictNotChecked, spotL4, 1, "us-central1 lists no PREEMPTIBLE_NVIDIA_L4_GPUS quota"
			})},
		{"no Standard: no fallback", req(quota.Spot, spotL4, 1), region(t, "regions-preemptible-zero.json"),
			with(base, func(c *quota.Check) {
				c.Verdict, c.Metric, c.Need = quota.VerdictZero, spotL4, 1
			})},
		{"on-demand ignores Standard", quota.Request{Project: "my-project", Region: "us-central1", Capacity: quota.OnDemand,
			Metric: odL4, Standard: odL4, Need: 1}, region(t, "regions-zero.json"),
			quota.Check{Verdict: quota.VerdictZero, Project: "my-project", Region: "us-central1", Capacity: quota.OnDemand, Metric: odL4, Need: 1}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.req.Evaluate(c.reg); got != c.want {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}

func TestSpotFallbackLines(t *testing.T) {
	enough := spotReq(1).Evaluate(region(t, "regions-preemptible-zero.json"))
	short := spotReq(2).Evaluate(onlyL4(0, 16, 15, true))
	zero := spotReq(1).Evaluate(region(t, "regions-zero.json"))
	missing := spotReq(1).Evaluate(onlyL4(0, 0, 0, false))

	text := map[string][2]string{ // name: Text, Warning
		"enough": {"spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in us-central1, project my-project: limit 16, in use 0, free 16, need 1", ""},
		"short": {"spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)",
			"warning: quota: spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)"},
		"zero":    {"spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in us-central1, project my-project: limit 0, in use 0, free 0, need 1 (no quota)", ""},
		"missing": {"not checked (us-central1 lists no NVIDIA_L4_GPUS quota)", "warning: quota: not checked (us-central1 lists no NVIDIA_L4_GPUS quota)"},
	}
	for name, c := range map[string]quota.Check{"enough": enough, "short": short, "zero": zero, "missing": missing} {
		if got := c.Text(); got != text[name][0] {
			t.Errorf("%s Text:\n got  %q\n want %q", name, got, text[name][0])
		}
		if got := c.Warning(); got != text[name][1] {
			t.Errorf("%s Warning:\n got  %q\n want %q", name, got, text[name][1])
		}
	}

	if got, want := zero.RefusalMessage(), "project my-project has no PREEMPTIBLE_NVIDIA_L4_GPUS or NVIDIA_L4_GPUS quota in us-central1 (both limits 0); request either one"; got != want {
		t.Errorf("both limits 0:\n got  %q\n want %q", got, want)
	}
	for name, c := range map[string]quota.Check{"enough": enough, "short": short, "missing": missing} {
		if got := c.RefusalMessage(); got != "" {
			t.Errorf("%s refuses: %q", name, got)
		}
	}
	// Without Standard, a spot limit of 0 refuses as before.
	if got, want := req(quota.Spot, spotL4, 1).Evaluate(region(t, "regions-preemptible-zero.json")).RefusalMessage(),
		"project my-project has no PREEMPTIBLE_NVIDIA_L4_GPUS quota in us-central1 (limit 0); request it, or try on-demand with --spot=false"; got != want {
		t.Errorf("no Standard:\n got  %q\n want %q", got, want)
	}
}

// plan -o json's "quota" object keeps its keys: "metric" says which quota applies.
func TestSpotFallbackJSON(t *testing.T) {
	b, err := json.Marshal(spotReq(1).Evaluate(region(t, "regions-preemptible-zero.json")))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(doc))
	for k := range doc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if want := []string{"capacity", "free", "limit", "metric", "need", "project", "region", "usage", "verdict", "why"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("keys %v, want %v", keys, want)
	}
	if doc["metric"] != odL4 || doc["capacity"] != "spot" || doc["verdict"] != "enough" {
		t.Errorf("%v", doc)
	}
}
