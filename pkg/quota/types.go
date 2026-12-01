// Package quota is the GPU quota check of `podserve plan` and `deploy` (docs/design/cli.md, plan
// "Quota" and deploy "Quota preflight"; P03 D1-D3). It reads what
// `gcloud compute regions describe REGION --format=json` printed and says, for the GPUs a deploy
// needs, which regional quota applies, its limit, its usage and the room left. It runs nothing
// itself: the CLI runs gcloud (with stdin closed and a timeout) and hands the output here, so every
// line the check prints is pinned by tests on recorded output (testdata/quota/).
//
// Spine file (P03 T1): types, constants and the contract of each function. T2 implements the
// functions in quota.go:
//
//	// Parse reads `gcloud compute regions describe REGION --format=json` (or `gcloud compute
//	// project-info describe --format=json`, which has the same shape). Fields other than name and
//	// quotas are ignored; output that isn't a JSON object is an error.
//	func Parse(b []byte) (Region, error)
//
//	// CapacityOf is Spot for true, OnDemand for false.
//	func CapacityOf(spot bool) Capacity
//
//	// MetricFor is the catalogue's metric for a GPU type at a capacity, "" for an unknown type.
//	func MetricFor(cat profile.Catalog, gpuType string, c Capacity) string
//
//	// ConfigValue is what `gcloud config get-value KEY` printed on stdout: trimmed, and "" when it
//	// is empty or "(unset)".
//	func ConfigValue(stdout []byte) string
//
//	// GcloudWhy says why a gcloud run gave no answer, as the "not checked" reason:
//	//   - errors.Is(err, exec.ErrNotFound): "gcloud not found";
//	//   - errors.Is(err, context.DeadlineExceeded): "gcloud timed out after 10s" (Timeout);
//	//   - otherwise "gcloud: " + its stderr folded: each line trimmed, empty lines dropped, joined
//	//     with one space, a leading "ERROR: (gcloud.<COMMAND>) " removed, and cut like a reason line
//	//     (more than 200 characters keeps the first 199 and ends with "…"). With nothing on
//	//     stderr, "gcloud: " + err.Error().
//	func GcloudWhy(stderr []byte, err error) string
//
//	// NotChecked is the request's Check with VerdictNotChecked and the reason; the numbers are 0.
//	func (r Request) NotChecked(why string) Check
//
//	// Evaluate checks the request against a region's quotas. A missing metric is not checked, with
//	// the reason "<REGION> lists no <METRIC> quota" (REGION is r.Region). Otherwise Limit and Usage
//	// are the metric's, rounded to the nearest integer; Free is max(0, Limit-Usage); and the
//	// verdict is VerdictZero when Limit is 0, VerdictShort when Free < Need, else VerdictEnough.
//	//
//	// The spot fallback (D3, P03 T19 finding 5): for Spot with Standard set, when Metric is listed
//	// with a limit of 0, the check is of Standard instead, exactly as above, with Metric set to
//	// Standard and FallbackFrom to the request's Metric (Capacity stays Spot). A project without
//	// preemptible quota runs spot VMs on standard quota. A Metric that isn't listed is not checked,
//	// as before, with no fallback.
//	func (r Request) Evaluate(reg Region) Check
//
//	// FromGcloud is the check for one regions-describe run: not checked with GcloudWhy when err is
//	// non-nil; not checked with "unreadable gcloud output: <PARSE ERROR>" when Parse fails;
//	// otherwise Evaluate.
//	func (r Request) FromGcloud(stdout, stderr []byte, err error) Check
//
//	// Text is what `plan` prints after its "Quota:" label (docs/design/cli.md):
//	//   <CAPACITY> <METRIC> in <REGION>, project <PROJECT>: limit <L>, in use <U>, free <F>, need <N>
//	// followed by " (short by <NEED-FREE>)" for VerdictShort and " (no quota)" for VerdictZero;
//	// and "not checked (<WHY>)" for VerdictNotChecked. After a spot fallback, " (no <FALLBACKFROM>
//	// quota)" follows <METRIC>:
//	//   spot NVIDIA_L4_GPUS (no PREEMPTIBLE_NVIDIA_L4_GPUS quota) in us-central1, project …
//	func (c Check) Text() string
//
//	// Warning is the line `deploy` prints on stdout before it creates anything: "warning: quota: "
//	// + Text() for VerdictShort and VerdictNotChecked, "" for VerdictEnough and VerdictZero.
//	func (c Check) Warning() string
//
//	// RefusalMessage is deploy's refusal message for VerdictZero, printed as
//	// "podserve: cannot serve <ORG/MODEL>: <MESSAGE> (NO_GPU_QUOTA)" with exit 3:
//	//   project <PROJECT> has no <METRIC> quota in <REGION> (limit 0); request it, or try <OTHER>
//	// where <OTHER> is "on-demand with --spot=false" for Spot and "spot with --spot=true" for
//	// OnDemand. After a spot fallback (both limits 0) it is instead:
//	//   project <PROJECT> has no <FALLBACKFROM> or <METRIC> quota in <REGION> (both limits 0); request either one
//	// "" for every other verdict.
//	func (c Check) RefusalMessage() string
package quota

import "time"

// Timeout bounds each gcloud run of the check (D3): `gcloud config get-value` and
// `gcloud compute regions describe`.
const Timeout = 10 * time.Second

// RefusalCode is deploy's refusal code when the needed quota's limit is 0 (exit 3).
const RefusalCode = "NO_GPU_QUOTA"

// The "not checked" reasons that don't come from a gcloud run.
const (
	NoProject = "no project: pass --project, or run gcloud config set project PROJECT"
	NoRegion  = "no region: pass --region, or run gcloud config set compute/region REGION"
)

// Capacity is how a node is bought: on spot, or on demand.
type Capacity string

const (
	Spot     Capacity = "spot"
	OnDemand Capacity = "on-demand"
)

// Quota is one entry of the "quotas" list gcloud prints. gcloud prints the numbers as floats
// (16.0); unlimited ones are 9.223372036854776e+18.
type Quota struct {
	Metric string  `json:"metric"`
	Limit  float64 `json:"limit"`
	Usage  float64 `json:"usage"`
}

// Region is the part of `gcloud compute regions describe REGION --format=json` the check reads.
type Region struct {
	Name   string  `json:"name"`
	Quotas []Quota `json:"quotas"`
}

// Request is one check: Need GPUs counted against Metric in Project's Region, bought at Capacity.
// Need is the profile's GPU count times the replicas (1 for `plan`).
type Request struct {
	Project  string
	Region   string
	Capacity Capacity
	Metric   string
	Need     int64
	// Standard is, for Spot, the GPU type's on-demand metric: a project without preemptible quota
	// (Metric's limit is 0) runs spot VMs on it (D3, P03 T19 finding 5). The CLI sets it to
	// MetricFor(cat, type, OnDemand) for every request; it is ignored for OnDemand, and "" means no
	// fallback.
	Standard string
}

// Verdict is what a check found.
type Verdict string

const (
	VerdictEnough     Verdict = "enough"      // Free >= Need
	VerdictShort      Verdict = "short"       // Limit > 0 and Free < Need: deploy warns
	VerdictZero       Verdict = "zero"        // Limit is 0: deploy refuses
	VerdictNotChecked Verdict = "not-checked" // no answer; Why says why: deploy warns
)

// Check is the result of one check. It is also `plan -o json`'s "quota" object, every key always
// present (docs/design/cli.md).
type Check struct {
	Verdict  Verdict  `json:"verdict"`
	Project  string   `json:"project"`
	Region   string   `json:"region"`
	Capacity Capacity `json:"capacity"`
	Metric   string   `json:"metric"`
	Need     int64    `json:"need"`
	Limit    int64    `json:"limit"`
	Usage    int64    `json:"usage"`
	Free     int64    `json:"free"`
	// Why is the reason for VerdictNotChecked, "" otherwise.
	Why string `json:"why"`
	// FallbackFrom is the spot metric whose limit was 0 when the check fell back to the standard
	// one (Metric); "" otherwise. Not in the JSON: "metric" already says which quota applies.
	FallbackFrom string `json:"-"`
}
