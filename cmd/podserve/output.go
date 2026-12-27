package main

// output.go holds what the commands print: plan's text and JSON documents, YAML documents
// (dry-run), and deploy's derived names.

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/catalog"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/quota"
)

// ---- plan -----------------------------------------------------------------------------------------

// modelJSON is plan's "model" object (docs/design/cli.md).
type modelJSON struct {
	Repo        string `json:"repo"`
	Revision    string `json:"revision"`
	PipelineTag string `json:"pipelineTag"`
	License     string `json:"license"`
	Gated       bool   `json:"gated"`
}

// refusalJSON is plan's "refusal" object.
type refusalJSON struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// planJSON is the -o json document: a model with either its profile or its refusal. A profile
// carries the quota check (docs/design/cli.md); a refusal runs no gcloud and has none.
type planJSON struct {
	Model   modelJSON       `json:"model"`
	Profile *profile.Result `json:"profile,omitempty"`
	Refusal *refusalJSON    `json:"refusal,omitempty"`
	Quota   *quota.Check    `json:"quota,omitempty"`
}

// printPlanJSON writes plan's JSON document, indented by two spaces. A refusal also exits 3, with
// nothing on stderr (docs/design/cli.md).
func printPlanJSON(out io.Writer, m profile.Model, res *profile.Result, ref *refusal, q *quota.Check) error {
	doc := planJSON{
		Model: modelJSON{
			Repo: m.Repo, Revision: m.Revision, PipelineTag: m.PipelineTag,
			License: m.License, Gated: m.Gated,
		},
		Profile: res,
		Quota:   q,
	}
	if ref != nil {
		doc.Profile = nil
		doc.Refusal = &refusalJSON{Code: ref.code, Message: ref.message}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	fmt.Fprintln(out, string(b))
	if ref != nil {
		return &exitError{code: exitRefused}
	}
	return nil
}

// printPlanText writes plan's text document (docs/design/cli.md): labels padded to 14 columns, GiB
// sizes to one decimal, the quota line after Deployable, then each warning.
func printPlanText(out io.Writer, m profile.Model, res profile.Result, q *quota.Check) {
	tag := m.PipelineTag
	if tag == "" {
		tag = "no pipeline tag"
	}
	license := m.License
	if license == "" {
		license = "unknown licence"
	}
	maxPos := 0
	if m.Config != nil {
		maxPos = m.Config.MaxPositionEmbeddings
	}
	if res.ModelMaxLen > 0 {
		maxPos = res.ModelMaxLen
	}
	fmt.Fprintf(out, "%-14s%s @ %s (%s, %s)\n", "Model:", m.Repo, shortSHA(m.Revision), tag, license)
	fmt.Fprintf(out, "%-14s%s (supported by vLLM %s)\n", "Architecture:", firstArch(m), catalog.VLLMVersion)
	kind := res.Kind
	if kind == "" {
		kind = profile.KindText
	}
	fmt.Fprintf(out, "%-14s%s, served at %s\n", "Kind:", kind, kindEndpoint[kind])
	if kind == profile.KindText || kind == profile.KindVision {
		parser := res.ToolParser
		if parser == "" {
			parser = "off (podserve knows no tool-call format for this model)"
		}
		fmt.Fprintf(out, "%-14s%s\n", "Tool calls:", parser)
	}
	weights := gib1(res.WeightsBytes) + " GiB"
	if res.Quantization != "" {
		weights += ", " + res.Quantization
	}
	fmt.Fprintf(out, "%-14s%s, served as %s\n", "Weights:", weights, res.Dtype)
	fmt.Fprintf(out, "%-14s%dx %s on %s (%s CPU, %s)\n", "GPU:",
		res.GPUCount, res.GPUType, res.Shape.MachineType, res.Shape.CPU, res.Shape.Memory)
	fmt.Fprintf(out, "%-14stensor-parallel %d\n", "Parallelism:", res.TensorParallelSize)
	fmt.Fprintf(out, "%-14s%d tokens (model maximum %d)\n", "Context:", res.MaxModelLen, maxPos)
	if res.NoKVCache {
		fmt.Fprintf(out, "%-14snone\n", "KV cache:")
	} else {
		fmt.Fprintf(out, "%-14s%s GiB, %d tokens, %d sequence(s) at full context\n", "KV cache:",
			gib1(res.KVCacheBytes), res.TokenCapacity, res.SeqsAtMaxLen)
	}
	if l := res.LoRA; l != nil { // v0.6: what the adapters' slots take, after KV cache
		fmt.Fprintf(out, "%-14s%s GiB, %d adapters at once, rank up to %d\n",
			"LoRA:", gib1(l.Bytes), l.MaxLoras, l.MaxLoraRank)
	}
	if res.Deployable {
		fmt.Fprintf(out, "%-14syes\n", "Deployable:")
	} else {
		fmt.Fprintf(out, "%-14sno (podserve deploys nvidia-l4 only)\n", "Deployable:")
	}
	fmt.Fprintf(out, "%-14s%s\n", "Quota:", q.Text())
	for _, w := range res.Warnings {
		fmt.Fprintf(out, "warning: %s\n", w)
	}
}

// kindEndpoint is where clients send requests to each kind (docs/design/cli.md, plan "Kind").
var kindEndpoint = map[profile.Kind]string{
	profile.KindText:   "/v1/chat/completions",
	profile.KindVision: "/v1/chat/completions (images inside the request)",
	profile.KindEmbed:  "/v1/embeddings",
	profile.KindRerank: "/v1/rerank",
}

// ---- an adapter (v0.6) ----------------------------------------------------------------------------

// adapterReadJSON is plan's "adapter" object beside a refusal: what was read of the repository
// (docs/design/cli.md, "An adapter").
type adapterReadJSON struct {
	Repo     string `json:"repo"`
	Revision string `json:"revision"`
	License  string `json:"license"`
	Gated    bool   `json:"gated"`
}

// adapterPlanJSON is plan's -o json document for an adapter: the check's answer, or what was read of
// the repository beside the refusal.
type adapterPlanJSON struct {
	Adapter any          `json:"adapter"`
	Refusal *refusalJSON `json:"refusal,omitempty"`
}

// printAdapterJSON writes it, indented by two spaces. A refusal also exits 3, with nothing on
// stderr, as a model's does (docs/design/cli.md).
func printAdapterJSON(out io.Writer, a profile.Adapter, res *profile.AdapterResult, ref *refusal) error {
	doc := adapterPlanJSON{}
	if ref != nil {
		doc.Adapter = adapterReadJSON{Repo: a.Repo, Revision: a.Revision, License: a.License, Gated: a.Gated}
		doc.Refusal = &refusalJSON{Code: ref.code, Message: ref.message}
	} else {
		doc.Adapter = res
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	fmt.Fprintln(out, string(b))
	if ref != nil {
		return &exitError{code: exitRefused}
	}
	return nil
}

// printAdapterText writes plan's text document for an adapter (docs/design/cli.md, "An adapter"):
// labels padded to 14 columns, the size as `status` writes one, then each warning. No quota line and
// no gcloud: an adapter takes no GPU of its own.
func printAdapterText(out io.Writer, res profile.AdapterResult, limit int) {
	license := res.License
	if license == "" {
		license = "unknown licence"
	}
	fmt.Fprintf(out, "%-14s%s @ %s (%s)\n", "Adapter:", res.Repo, shortSHA(res.Revision), license)
	base := res.Base
	if res.NamedBase != "" && !strings.EqualFold(res.NamedBase, res.Base) {
		base += " (made on " + res.NamedBase + ")"
	}
	fmt.Fprintf(out, "%-14s%s\n", "Base:", base)
	fmt.Fprintf(out, "%-14s%d (limit %d)\n", "Rank:", res.Rank, limit)
	fmt.Fprintf(out, "%-14s%s on %d layers\n", "Changes:", strings.Join(res.TargetModules, ", "), res.Layers)
	fmt.Fprintf(out, "%-14s%s\n", "Weights:", cacheSize(res.SizeBytes))
	for _, w := range res.Warnings {
		fmt.Fprintf(out, "warning: %s\n", w)
	}
}

// firstArch is the model's first architecture, "" when config.json names none.
func firstArch(m profile.Model) string {
	if m.Config == nil {
		return ""
	}
	if len(m.Config.Architectures) == 0 {
		return ""
	}
	return m.Config.Architectures[0]
}

// gib1 renders bytes as GiB to one decimal place: round half away from zero on the second digit,
// like the settings engine's own messages (pkg/profile's gib1).
func gib1(b int64) string {
	const gib = float64(int64(1) << 30)
	return fmt.Sprintf("%.1f", math.Floor(float64(b)/gib*10+0.5)/10)
}

// cacheSize is a cache's size as `status` and `caches` print it (docs/design/cli.md, status "The
// cache lines"): MiB below 1 GiB, otherwise GiB, to one decimal place, rounded half away from zero
// (1 MiB = 2^20 bytes, 1 GiB = 2^30; like gib1's rounding).
func cacheSize(b int64) string {
	const mib = float64(int64(1) << 20)
	const gib = float64(int64(1) << 30)
	if float64(b) < gib {
		return fmt.Sprintf("%.1f MiB", math.Floor(float64(b)/mib*10+0.5)/10)
	}
	return fmt.Sprintf("%.1f GiB", math.Floor(float64(b)/gib*10+0.5)/10)
}

// shortSHA is a commit SHA's first 12 characters.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// cut trims a message to 200 characters (runes) for one line of output: a longer one keeps its
// first 199 and ends with "…" (docs/design/cli.md, deploy "Waiting reasons"; the failure output, the
// stored status and podserve status carry the whole message).
func cut(msg string) string {
	r := []rune(msg)
	if len(r) <= 200 {
		return msg
	}
	return string(r[:199]) + "…"
}

// ---- YAML documents (dry-run) ---------------------------------------------------------------------

// toUnstructured converts any Kubernetes object to an *unstructured.Unstructured: an
// *unstructured.Unstructured is its own content, anything typed goes through the unstructured
// converter (docs/design/cli.md).
func toUnstructured(obj runtime.Object) (*unstructured.Unstructured, error) {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return &unstructured.Unstructured{Object: u.Object}, nil
	}
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	return &unstructured.Unstructured{Object: m}, nil
}

// yamlDoc renders one Kubernetes object as a YAML document.
func yamlDoc(obj runtime.Object) ([]byte, error) {
	u, err := toUnstructured(obj)
	if err != nil {
		return nil, err
	}
	return yaml.Marshal(u.Object)
}

// printYAMLDocs writes objects as YAML documents separated by ---.
func printYAMLDocs(out io.Writer, objs []runtime.Object) error {
	for i, obj := range objs {
		if i > 0 {
			fmt.Fprint(out, "---\n")
		}
		b, err := yamlDoc(obj)
		if err != nil {
			return failf(exitUnexpected, "%s", err)
		}
		if _, err := out.Write(b); err != nil {
			return failf(exitUnexpected, "%s", err)
		}
	}
	return nil
}

// dryRunOwner is the owner reference dry-run renders with: no real ModelService uid exists, so a
// zero uuid stands in (docs/design/cli.md).
func dryRunOwner(name string) metav1.OwnerReference {
	yes := true
	return metav1.OwnerReference{
		APIVersion:         v1alpha1.GroupVersion.String(),
		Kind:               v1alpha1.Kind,
		Name:               name,
		UID:                "00000000-0000-0000-0000-000000000000",
		Controller:         &yes,
		BlockOwnerDeletion: &yes,
	}
}

// ---- names ----------------------------------------------------------------------------------------

// checkOutput is the usage error for an -o/--output value other than exactly text or json (case
// sensitive: JSON is unknown), reported before any Hub, gcloud or cluster call runs
// (docs/design/cli.md, Output formats).
func checkOutput(value string) error {
	if value != "text" && value != "json" {
		return failf(exitUsage, "unknown output format %s; want text or json", value)
	}
	return nil
}

// derivedName is deploy's default ModelService name (docs/design/cli.md): the model part of the
// repo, lowercased, reduced to [a-z0-9-] with repeated '-' collapsed; then, in this order, trimmed
// of '-', given an m- prefix when it doesn't start with a letter, cut to 40 characters, and trimmed
// of '-' again — so the name always fits metadata.name (at most 40 characters, starting with a
// letter, not ending in '-'). Qwen/Qwen3-8B -> qwen3-8b, org/3B-model -> m-3b-model.
func derivedName(repo string) string {
	_, model, _ := strings.Cut(repo, "/")
	var b strings.Builder
	for _, r := range strings.ToLower(model) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := b.String()
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	s = strings.Trim(s, "-")
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		s = "m-" + s
	}
	if len(s) > 40 {
		s = s[:40]
	}
	return strings.TrimRight(s, "-")
}
