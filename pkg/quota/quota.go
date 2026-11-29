package quota

// P03 T2: the functions types.go's package comment contracts, over bytes the CLI hands in. The
// gcloud output shapes are recorded under testdata/quota/ (see its NOTES.md).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strings"

	"github.com/ryanymt/podserve/pkg/profile"
)

// Parse reads `gcloud compute regions describe REGION --format=json` (or `gcloud compute
// project-info describe --format=json`, which has the same shape). Fields other than name and
// quotas are ignored; output that isn't a JSON object is an error.
func Parse(b []byte) (Region, error) {
	var top any
	if err := json.Unmarshal(b, &top); err != nil {
		return Region{}, err
	}
	if _, ok := top.(map[string]any); !ok {
		return Region{}, errors.New("not a JSON object")
	}
	var r Region
	if err := json.Unmarshal(b, &r); err != nil {
		return Region{}, err
	}
	return r, nil
}

// CapacityOf is Spot for true, OnDemand for false.
func CapacityOf(spot bool) Capacity {
	if spot {
		return Spot
	}
	return OnDemand
}

// MetricFor is the catalogue's metric for a GPU type at a capacity, "" for an unknown type.
func MetricFor(cat profile.Catalog, gpuType string, c Capacity) string {
	for _, g := range cat.GPUs {
		if g.Type == gpuType {
			if c == Spot {
				return g.Quota.Spot
			}
			return g.Quota.OnDemand
		}
	}
	return ""
}

// ConfigValue is what `gcloud config get-value KEY` printed on stdout: trimmed, and "" when it is
// empty or "(unset)".
func ConfigValue(stdout []byte) string {
	v := strings.TrimSpace(string(stdout))
	if v == "(unset)" {
		return ""
	}
	return v
}

// GcloudWhy says why a gcloud run gave no answer, as the "not checked" reason:
//   - errors.Is(err, exec.ErrNotFound): "gcloud not found";
//   - errors.Is(err, context.DeadlineExceeded): "gcloud timed out after 10s" (Timeout);
//   - otherwise "gcloud: " + its stderr folded (foldStderr) and cut (cutReason). With nothing on
//     stderr, "gcloud: " + err.Error().
func GcloudWhy(stderr []byte, err error) string {
	if errors.Is(err, exec.ErrNotFound) {
		return "gcloud not found"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("gcloud timed out after %s", Timeout)
	}
	if folded := foldStderr(stderr); folded != "" {
		return "gcloud: " + cutReason(folded)
	}
	return "gcloud: " + err.Error()
}

// foldStderr folds gcloud's stderr into one reason line: each line trimmed, empty lines dropped,
// joined with one space, and a leading "ERROR: (gcloud.<COMMAND>) " removed.
func foldStderr(stderr []byte) string {
	lines := strings.Split(string(stderr), "\n")
	kept := make([]string, 0, len(lines))
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			kept = append(kept, l)
		}
	}
	folded := strings.Join(kept, " ")
	if strings.HasPrefix(folded, "ERROR: (gcloud.") {
		if i := strings.Index(folded, ") "); i >= 0 {
			folded = folded[i+len(") "):]
		}
	}
	return folded
}

// cutReason cuts a message like a reason line: more than 200 characters keeps the first 199 and
// ends with "…". Characters are runes, not bytes.
func cutReason(s string) string {
	r := []rune(s)
	if len(r) <= 200 {
		return s
	}
	return string(r[:199]) + "…"
}

// roundToInt64 rounds a gcloud number (a float64) to the nearest integer, clamped to the int64
// range: gcloud prints 9.223372036854776e+18 for an unlimited metric, which overflows int64.
func roundToInt64(f float64) int64 {
	r := math.Round(f)
	if r >= math.MaxInt64 {
		return math.MaxInt64
	}
	if r <= math.MinInt64 {
		return math.MinInt64
	}
	return int64(r)
}

// NotChecked is the request's Check with VerdictNotChecked and the reason; the numbers are 0.
func (r Request) NotChecked(why string) Check {
	return Check{
		Verdict:  VerdictNotChecked,
		Project:  r.Project,
		Region:   r.Region,
		Capacity: r.Capacity,
		Metric:   r.Metric,
		Need:     r.Need,
		Why:      why,
	}
}

// Evaluate checks the request against a region's quotas. A missing metric is not checked, with
// the reason "<REGION> lists no <METRIC> quota" (REGION is r.Region). Otherwise Limit and Usage
// are the metric's, rounded to the nearest integer; Free is max(0, Limit-Usage); and the
// verdict is VerdictZero when Limit is 0, VerdictShort when Free < Need, else VerdictEnough.
func (r Request) Evaluate(reg Region) Check {
	for _, q := range reg.Quotas {
		if q.Metric != r.Metric {
			continue
		}
		limit, usage := roundToInt64(q.Limit), roundToInt64(q.Usage)
		free := max(0, limit-usage)
		c := Check{
			Verdict:  VerdictEnough,
			Project:  r.Project,
			Region:   r.Region,
			Capacity: r.Capacity,
			Metric:   r.Metric,
			Need:     r.Need,
			Limit:    limit,
			Usage:    usage,
			Free:     free,
		}
		switch {
		case limit == 0:
			c.Verdict = VerdictZero
		case free < r.Need:
			c.Verdict = VerdictShort
		}
		return c
	}
	return r.NotChecked(fmt.Sprintf("%s lists no %s quota", r.Region, r.Metric))
}

// FromGcloud is the check for one regions-describe run: not checked with GcloudWhy when err is
// non-nil; not checked with "unreadable gcloud output: <PARSE ERROR>" when Parse fails;
// otherwise Evaluate.
func (r Request) FromGcloud(stdout, stderr []byte, err error) Check {
	if err != nil {
		return r.NotChecked(GcloudWhy(stderr, err))
	}
	reg, perr := Parse(stdout)
	if perr != nil {
		return r.NotChecked("unreadable gcloud output: " + perr.Error())
	}
	return r.Evaluate(reg)
}

// Text is what `plan` prints after its "Quota:" label (docs/design/cli.md):
//
//	<CAPACITY> <METRIC> in <REGION>, project <PROJECT>: limit <L>, in use <U>, free <F>, need <N>
//
// followed by " (short by <NEED-FREE>)" for VerdictShort and " (no quota)" for VerdictZero;
// and "not checked (<WHY>)" for VerdictNotChecked.
func (c Check) Text() string {
	if c.Verdict == VerdictNotChecked {
		return fmt.Sprintf("not checked (%s)", c.Why)
	}
	s := fmt.Sprintf("%s %s in %s, project %s: limit %d, in use %d, free %d, need %d",
		c.Capacity, c.Metric, c.Region, c.Project, c.Limit, c.Usage, c.Free, c.Need)
	switch c.Verdict {
	case VerdictShort:
		s += fmt.Sprintf(" (short by %d)", c.Need-c.Free)
	case VerdictZero:
		s += " (no quota)"
	}
	return s
}

// Warning is the line `deploy` prints on stdout before it creates anything: "warning: quota: "
// + Text() for VerdictShort and VerdictNotChecked, "" for VerdictEnough and VerdictZero.
func (c Check) Warning() string {
	switch c.Verdict {
	case VerdictShort, VerdictNotChecked:
		return "warning: quota: " + c.Text()
	default:
		return ""
	}
}

// RefusalMessage is deploy's refusal message for VerdictZero, printed as
// "podserve: cannot serve <ORG/MODEL>: <MESSAGE> (NO_GPU_QUOTA)" with exit 3:
//
//	project <PROJECT> has no <METRIC> quota in <REGION> (limit 0); request it, or try <OTHER>
//
// where <OTHER> is "on-demand with --spot=false" for Spot and "spot with --spot=true" for
// OnDemand. "" for every other verdict.
func (c Check) RefusalMessage() string {
	if c.Verdict != VerdictZero {
		return ""
	}
	other := "on-demand with --spot=false"
	if c.Capacity != Spot {
		other = "spot with --spot=true"
	}
	return fmt.Sprintf("project %s has no %s quota in %s (limit 0); request it, or try %s",
		c.Project, c.Metric, c.Region, other)
}
