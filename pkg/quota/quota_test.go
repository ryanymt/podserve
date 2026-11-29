package quota_test

// Parked spine test (P03 T1) for P03 T2: `git mv` it to pkg/quota/quota_test.go, unchanged. It pins
// every function of pkg/quota's contract (pkg/quota/types.go) to docs/design/cli.md's quota lines,
// on gcloud output recorded from the dev project (testdata/quota/regions-us-central1.json,
// project-info.json) and synthetic variants of it (short, zero, missing).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/catalog"
	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/quota"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	root, err := hffixture.Root() // .../testdata/hf
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(root), "quota", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func region(t *testing.T, name string) quota.Region {
	t.Helper()
	r, err := quota.Parse(fixture(t, name))
	if err != nil {
		t.Fatalf("Parse(%s): %v", name, err)
	}
	return r
}

func find(r quota.Region, metric string) (quota.Quota, bool) {
	for _, q := range r.Quotas {
		if q.Metric == metric {
			return q, true
		}
	}
	return quota.Quota{}, false
}

// ---- parsing -------------------------------------------------------------------------------------

func TestParseTheRecordedRegion(t *testing.T) {
	r := region(t, "regions-us-central1.json")
	if r.Name != "us-central1" || len(r.Quotas) != 113 {
		t.Fatalf("name %q, %d quotas; want us-central1, 113", r.Name, len(r.Quotas))
	}
	for _, m := range []string{"NVIDIA_L4_GPUS", "PREEMPTIBLE_NVIDIA_L4_GPUS"} {
		if q, ok := find(r, m); !ok || q.Limit != 16 || q.Usage != 0 {
			t.Errorf("%s: %+v (found %v), want limit 16, usage 0", m, q, ok)
		}
	}
	if q, ok := find(r, "PREEMPTIBLE_NVIDIA_A100_80GB_GPUS"); !ok || q.Limit != 0 {
		t.Errorf("PREEMPTIBLE_NVIDIA_A100_80GB_GPUS: %+v (found %v), want limit 0", q, ok)
	}
	if _, ok := find(r, "PREEMPTIBLE_NVIDIA_H100_GPUS"); ok {
		t.Error("the recording lists no H100 metric (testdata/quota/NOTES.md)")
	}
}

// project-info has the same shape. It lists no GPU metric, which is why podserve checks no
// project-wide GPU quota (GPUS_ALL_REGIONS isn't there).
func TestParseTheRecordedProjectInfo(t *testing.T) {
	r := region(t, "project-info.json")
	if r.Name != "my-project" || len(r.Quotas) == 0 {
		t.Fatalf("name %q, %d quotas", r.Name, len(r.Quotas))
	}
	for _, q := range r.Quotas {
		if strings.Contains(q.Metric, "GPU") {
			t.Errorf("project-info lists %s", q.Metric)
		}
	}
}

func TestParseRejectsWhatIsNotAnObject(t *testing.T) {
	for _, in := range []string{
		"ERROR: (gcloud.compute.regions.describe) Could not fetch resource:",
		"[]",
		"",
	} {
		if _, err := quota.Parse([]byte(in)); err == nil {
			t.Errorf("Parse(%q): no error", in)
		}
	}
}

// ---- small helpers ---------------------------------------------------------------------------------

func TestCapacityOf(t *testing.T) {
	if quota.CapacityOf(true) != quota.Spot || quota.CapacityOf(false) != quota.OnDemand {
		t.Error("CapacityOf(true) must be Spot, CapacityOf(false) OnDemand")
	}
}

func TestMetricForEveryCatalogueType(t *testing.T) {
	cat, err := profile.LoadCatalog(catalog.GPUsYAML)
	if err != nil {
		t.Fatal(err)
	}
	if got := quota.MetricFor(cat, "nvidia-l4", quota.Spot); got != "PREEMPTIBLE_NVIDIA_L4_GPUS" {
		t.Errorf("nvidia-l4 spot: %q", got)
	}
	if got := quota.MetricFor(cat, "nvidia-l4", quota.OnDemand); got != "NVIDIA_L4_GPUS" {
		t.Errorf("nvidia-l4 on-demand: %q", got)
	}
	for _, g := range cat.GPUs {
		spot, od := quota.MetricFor(cat, g.Type, quota.Spot), quota.MetricFor(cat, g.Type, quota.OnDemand)
		if spot == "" || od == "" || spot != "PREEMPTIBLE_"+od {
			t.Errorf("%s: spot %q, on-demand %q; want both, spot = PREEMPTIBLE_ + on-demand", g.Type, spot, od)
		}
	}
	if got := quota.MetricFor(cat, "nvidia-b200", quota.Spot); got != "" {
		t.Errorf("unknown type: %q, want \"\"", got)
	}
}

func TestConfigValue(t *testing.T) {
	for in, want := range map[string]string{
		"my-project\n":      "my-project",
		"  us-central1 \n":  "us-central1",
		"":                  "",
		"\n":                "",
		"(unset)\n":         "",
		"europe-west4\r\n":  "europe-west4",
		"other-project-123": "other-project-123",
	} {
		if got := quota.ConfigValue([]byte(in)); got != want {
			t.Errorf("ConfigValue(%q) = %q, want %q", in, got, want)
		}
	}
}

// ---- why a gcloud run gave no answer ---------------------------------------------------------------

func TestGcloudWhy(t *testing.T) {
	long := strings.Repeat("é", 250) // runes, not bytes
	cases := []struct {
		name   string
		stderr string
		err    error
		want   string
	}{
		{"not installed", "", &exec.Error{Name: "gcloud", Err: exec.ErrNotFound}, "gcloud not found"},
		{"timed out", "", fmt.Errorf("gcloud: %w", context.DeadlineExceeded), "gcloud timed out after 10s"},
		{"timed out with output", "Some output\n", fmt.Errorf("gcloud: %w", context.DeadlineExceeded), "gcloud timed out after 10s"},
		// recorded with gcloud 592 (P03 T1)
		{"no such project", "ERROR: (gcloud.compute.regions.describe) Could not fetch resource:\n - The resource 'projects/nope' was not found\n\n",
			errors.New("exit status 1"), "gcloud: Could not fetch resource: - The resource 'projects/nope' was not found"},
		{"no such region", "ERROR: (gcloud.compute.regions.describe) Could not fetch resource:\n - Invalid value for field 'region': 'nowhere-1'. Unknown region.\n\n",
			errors.New("exit status 1"), "gcloud: Could not fetch resource: - Invalid value for field 'region': 'nowhere-1'. Unknown region."},
		{"no credentials", "ERROR: (gcloud.compute.regions.describe) Could not fetch resource:\n - Request had insufficient authentication scopes.\n",
			errors.New("exit status 1"), "gcloud: Could not fetch resource: - Request had insufficient authentication scopes."},
		{"nothing on stderr", "", errors.New("exit status 1"), "gcloud: exit status 1"},
		{"only blank lines", "\n  \n", errors.New("exit status 2"), "gcloud: exit status 2"},
		{"cut at 200", long, errors.New("exit status 1"), "gcloud: " + strings.Repeat("é", 199) + "…"},
		{"exactly 200", strings.Repeat("a", 200), errors.New("exit status 1"), "gcloud: " + strings.Repeat("a", 200)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := quota.GcloudWhy([]byte(c.stderr), c.err); got != c.want {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
		})
	}
}

// ---- checking -----------------------------------------------------------------------------------

func req(c quota.Capacity, metric string, need int64) quota.Request {
	return quota.Request{Project: "my-project", Region: "us-central1", Capacity: c, Metric: metric, Need: need}
}

const (
	spotL4 = "PREEMPTIBLE_NVIDIA_L4_GPUS"
	odL4   = "NVIDIA_L4_GPUS"
)

func TestEvaluate(t *testing.T) {
	cases := []struct {
		name    string
		fixture string
		req     quota.Request
		want    quota.Check
	}{
		{"enough", "regions-us-central1.json", req(quota.Spot, spotL4, 1),
			quota.Check{Verdict: quota.VerdictEnough, Project: "my-project", Region: "us-central1", Capacity: quota.Spot,
				Metric: spotL4, Need: 1, Limit: 16, Usage: 0, Free: 16}},
		{"enough on demand, 8", "regions-us-central1.json", req(quota.OnDemand, odL4, 8),
			quota.Check{Verdict: quota.VerdictEnough, Project: "my-project", Region: "us-central1", Capacity: quota.OnDemand,
				Metric: odL4, Need: 8, Limit: 16, Usage: 0, Free: 16}},
		{"free equals need", "regions-short.json", req(quota.Spot, spotL4, 1),
			quota.Check{Verdict: quota.VerdictEnough, Project: "my-project", Region: "us-central1", Capacity: quota.Spot,
				Metric: spotL4, Need: 1, Limit: 16, Usage: 15, Free: 1}},
		{"short", "regions-short.json", req(quota.Spot, spotL4, 2),
			quota.Check{Verdict: quota.VerdictShort, Project: "my-project", Region: "us-central1", Capacity: quota.Spot,
				Metric: spotL4, Need: 2, Limit: 16, Usage: 15, Free: 1}},
		{"short, none free", "regions-short.json", req(quota.OnDemand, odL4, 1),
			quota.Check{Verdict: quota.VerdictShort, Project: "my-project", Region: "us-central1", Capacity: quota.OnDemand,
				Metric: odL4, Need: 1, Limit: 16, Usage: 16, Free: 0}},
		{"zero", "regions-zero.json", req(quota.Spot, spotL4, 1),
			quota.Check{Verdict: quota.VerdictZero, Project: "my-project", Region: "us-central1", Capacity: quota.Spot,
				Metric: spotL4, Need: 1, Limit: 0, Usage: 0, Free: 0}},
		{"zero, A100 80GB recorded", "regions-us-central1.json", req(quota.Spot, "PREEMPTIBLE_NVIDIA_A100_80GB_GPUS", 8),
			quota.Check{Verdict: quota.VerdictZero, Project: "my-project", Region: "us-central1", Capacity: quota.Spot,
				Metric: "PREEMPTIBLE_NVIDIA_A100_80GB_GPUS", Need: 8}},
		{"metric missing", "regions-missing.json", req(quota.Spot, spotL4, 1),
			quota.Check{Verdict: quota.VerdictNotChecked, Project: "my-project", Region: "us-central1", Capacity: quota.Spot,
				Metric: spotL4, Need: 1, Why: "us-central1 lists no PREEMPTIBLE_NVIDIA_L4_GPUS quota"}},
		{"H100 not listed", "regions-us-central1.json", req(quota.Spot, "PREEMPTIBLE_NVIDIA_H100_GPUS", 8),
			quota.Check{Verdict: quota.VerdictNotChecked, Project: "my-project", Region: "us-central1", Capacity: quota.Spot,
				Metric: "PREEMPTIBLE_NVIDIA_H100_GPUS", Need: 8, Why: "us-central1 lists no PREEMPTIBLE_NVIDIA_H100_GPUS quota"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.req.Evaluate(region(t, c.fixture)); got != c.want {
				t.Errorf("got  %+v\nwant %+v", got, c.want)
			}
		})
	}
}

// The region in messages is the request's: gcloud was asked for it.
func TestEvaluateNamesTheRequestedRegion(t *testing.T) {
	r := quota.Request{Project: "p", Region: "europe-west4", Capacity: quota.Spot, Metric: "NO_SUCH_METRIC", Need: 1}
	if got := r.Evaluate(region(t, "regions-us-central1.json")); got.Why != "europe-west4 lists no NO_SUCH_METRIC quota" {
		t.Errorf("why %q", got.Why)
	}
}

// gcloud prints the numbers as floats; the check rounds them to the nearest integer.
func TestEvaluateRoundsTheNumbers(t *testing.T) {
	reg := quota.Region{Name: "us-central1", Quotas: []quota.Quota{{Metric: spotL4, Limit: 15.9999, Usage: 2.0001}}}
	got := req(quota.Spot, spotL4, 1).Evaluate(reg)
	if got.Limit != 16 || got.Usage != 2 || got.Free != 14 || got.Verdict != quota.VerdictEnough {
		t.Errorf("%+v", got)
	}
	// usage above the limit (a lowered limit): free is 0, never negative
	reg.Quotas[0] = quota.Quota{Metric: spotL4, Limit: 4, Usage: 6}
	if got := req(quota.Spot, spotL4, 1).Evaluate(reg); got.Free != 0 || got.Verdict != quota.VerdictShort {
		t.Errorf("over the limit: %+v", got)
	}
}

func TestNotChecked(t *testing.T) {
	got := req(quota.Spot, spotL4, 2).NotChecked("gcloud not found")
	want := quota.Check{Verdict: quota.VerdictNotChecked, Project: "my-project", Region: "us-central1", Capacity: quota.Spot,
		Metric: spotL4, Need: 2, Why: "gcloud not found"}
	if got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestFromGcloud(t *testing.T) {
	r := req(quota.Spot, spotL4, 1)
	if got := r.FromGcloud(fixture(t, "regions-us-central1.json"), nil, nil); got != r.Evaluate(region(t, "regions-us-central1.json")) {
		t.Errorf("a good run: %+v", got)
	}
	stderr := []byte("ERROR: (gcloud.compute.regions.describe) Could not fetch resource:\n - The resource 'projects/nope' was not found\n")
	got := r.FromGcloud(nil, stderr, errors.New("exit status 1"))
	if got != r.NotChecked("gcloud: Could not fetch resource: - The resource 'projects/nope' was not found") {
		t.Errorf("a failed run: %+v", got)
	}
	// a failed run's stdout is not read, even if it parses
	if got := r.FromGcloud(fixture(t, "regions-us-central1.json"), nil, fmt.Errorf("gcloud: %w", context.DeadlineExceeded)); got != r.NotChecked("gcloud timed out after 10s") {
		t.Errorf("a timed-out run: %+v", got)
	}
	got = r.FromGcloud([]byte("Updates are available for some Google Cloud CLI components."), nil, nil)
	if got.Verdict != quota.VerdictNotChecked || !strings.HasPrefix(got.Why, "unreadable gcloud output: ") || got.Need != 1 {
		t.Errorf("output that isn't JSON: %+v", got)
	}
}

// ---- what the CLI prints -------------------------------------------------------------------------

func checks(t *testing.T) map[string]quota.Check {
	t.Helper()
	return map[string]quota.Check{
		"enough":       req(quota.Spot, spotL4, 1).Evaluate(region(t, "regions-us-central1.json")),
		"short":        req(quota.Spot, spotL4, 2).Evaluate(region(t, "regions-short.json")),
		"zero":         req(quota.Spot, spotL4, 1).Evaluate(region(t, "regions-zero.json")),
		"notChecked":   req(quota.Spot, spotL4, 1).NotChecked("gcloud timed out after 10s"),
		"onDemand":     req(quota.OnDemand, odL4, 1).Evaluate(region(t, "regions-short.json")),
		"zeroOnDemand": req(quota.OnDemand, odL4, 2).Evaluate(region(t, "regions-zero.json")),
	}
}

func TestText(t *testing.T) {
	want := map[string]string{
		"enough":       "spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 0, free 16, need 1",
		"short":        "spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)",
		"zero":         "spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 0, in use 0, free 0, need 1 (no quota)",
		"notChecked":   "not checked (gcloud timed out after 10s)",
		"onDemand":     "on-demand NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 16, free 0, need 1 (short by 1)",
		"zeroOnDemand": "on-demand NVIDIA_L4_GPUS in us-central1, project my-project: limit 0, in use 0, free 0, need 2 (no quota)",
	}
	for name, c := range checks(t) {
		if got := c.Text(); got != want[name] {
			t.Errorf("%s:\n got  %q\n want %q", name, got, want[name])
		}
	}
}

func TestWarning(t *testing.T) {
	want := map[string]string{
		"enough":       "",
		"short":        "warning: quota: spot PREEMPTIBLE_NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 15, free 1, need 2 (short by 1)",
		"zero":         "",
		"notChecked":   "warning: quota: not checked (gcloud timed out after 10s)",
		"onDemand":     "warning: quota: on-demand NVIDIA_L4_GPUS in us-central1, project my-project: limit 16, in use 16, free 0, need 1 (short by 1)",
		"zeroOnDemand": "",
	}
	for name, c := range checks(t) {
		if got := c.Warning(); got != want[name] {
			t.Errorf("%s:\n got  %q\n want %q", name, got, want[name])
		}
	}
}

func TestRefusalMessage(t *testing.T) {
	want := map[string]string{
		"enough":       "",
		"short":        "",
		"zero":         "project my-project has no PREEMPTIBLE_NVIDIA_L4_GPUS quota in us-central1 (limit 0); request it, or try on-demand with --spot=false",
		"notChecked":   "",
		"onDemand":     "",
		"zeroOnDemand": "project my-project has no NVIDIA_L4_GPUS quota in us-central1 (limit 0); request it, or try spot with --spot=true",
	}
	for name, c := range checks(t) {
		if got := c.RefusalMessage(); got != want[name] {
			t.Errorf("%s:\n got  %q\n want %q", name, got, want[name])
		}
	}
	if quota.RefusalCode != "NO_GPU_QUOTA" {
		t.Errorf("RefusalCode %q", quota.RefusalCode)
	}
}
