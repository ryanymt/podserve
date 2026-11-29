package quota_test

// The unlimited-quota clamp (P03 T2): gcloud prints 9.223372036854776e+18 for an unlimited metric
// (testdata/quota/NOTES.md), and converting that float64 to int64 overflows. No catalogued GPU
// metric is unlimited, so the parked test doesn't cover it; these do.

import (
	"math"
	"testing"

	"github.com/ryanymt/podserve/pkg/quota"
)

// Evaluate clamps the rounded limit to math.MaxInt64 instead of overflowing.
func TestEvaluateClampsAnUnlimitedLimit(t *testing.T) {
	reg := quota.Region{Name: "us-central1",
		Quotas: []quota.Quota{{Metric: "X", Limit: 9.223372036854776e+18, Usage: 0}}}
	got := quota.Request{Project: "my-project", Region: "us-central1", Capacity: quota.Spot,
		Metric: "X", Need: 8}.Evaluate(reg)
	if got.Limit != math.MaxInt64 || got.Free != math.MaxInt64 || got.Usage != 0 {
		t.Errorf("limit %d, in use %d, free %d; want math.MaxInt64, 0, math.MaxInt64 (no overflow)",
			got.Limit, got.Usage, got.Free)
	}
	if got.Verdict != quota.VerdictEnough {
		t.Errorf("verdict %q, want enough", got.Verdict)
	}
	if want, text := "spot X in us-central1, project my-project: limit 9223372036854775807, in use 0, free 9223372036854775807, need 8", got.Text(); text != want {
		t.Errorf("Text():\n got  %q\n want %q", text, want)
	}
}

// The same, from the bytes gcloud actually prints: the number as a JSON float literal.
func TestParseClampsAnUnlimitedLimit(t *testing.T) {
	reg, err := quota.Parse([]byte(`{"name": "us-central1", "quotas": [{"metric": "X", "limit": 9.223372036854776e+18, "usage": 0.0}]}`))
	if err != nil {
		t.Fatal(err)
	}
	got := quota.Request{Project: "my-project", Region: "us-central1", Capacity: quota.OnDemand,
		Metric: "X", Need: 1}.Evaluate(reg)
	if got.Limit != math.MaxInt64 || got.Free != math.MaxInt64 || got.Verdict != quota.VerdictEnough {
		t.Errorf("%+v; want limit and free math.MaxInt64, enough", got)
	}
}
