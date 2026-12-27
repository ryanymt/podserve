package main

// status.go is `podserve status NAME [-o text|json]` (docs/design/cli.md): one model's record,
// shown from the status the operator wrote — and nothing else. From v0.2 (D13) the operator
// classifies the pods, so status reads no pods and no events; a Failed model shows the failure
// message the operator stored.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

// statusJSON is `status -o json`'s document: one object, no key omitted (docs/design/cli.md). The
// last three keys are v0.3's, cache v0.4's, lora v0.6's.
type statusJSON struct {
	Name          string                  `json:"name"`
	Source        string                  `json:"source"`
	Kind          string                  `json:"kind"`
	Quantization  string                  `json:"quantization"`
	ToolParser    string                  `json:"toolCallParser"`
	Revision      string                  `json:"revision"`
	GPUType       string                  `json:"gpuType"`
	GPUCount      int32                   `json:"gpuCount"`
	Spot          bool                    `json:"spot"`
	KVCache       *v1alpha1.KVCacheStatus `json:"kvCache"`
	EstimatedKV   int64                   `json:"estimatedKVCacheBytes"`
	Phase         string                  `json:"phase"`
	Stage         string                  `json:"stage"`
	Reason        string                  `json:"reason"`
	Message       string                  `json:"message"`
	Endpoint      string                  `json:"endpoint"`
	Replicas      int32                   `json:"replicas"`
	ReadyReplicas int32                   `json:"readyReplicas"`
	LastStart     *v1alpha1.LastStart     `json:"lastStart"`
	Cache         *cacheJSON              `json:"cache"`
	LoRA          *loraJSON               `json:"lora"`
}

// loraJSON is `status -o json`'s lora object (v0.6): spec.lora, and the names of the Adapters whose
// spec.base the model is, sorted, never null.
type loraJSON struct {
	MaxLoras    int32    `json:"maxLoras"`
	MaxLoraRank int32    `json:"maxLoraRank"`
	MaxCPULoras int32    `json:"maxCpuLoras"`
	Adapters    []string `json:"adapters"`
}

// cacheJSON is `status -o json`'s cache object (v0.4, P06 AC7): the ModelCache's name, the key the
// model's entry is stored under (status.cacheKey, "" for none), and its weights and entry's items
// as stored. Each of the three is null when absent.
type cacheJSON struct {
	Name         string                  `json:"name"`
	Key          string                  `json:"key"`
	Weights      *v1alpha1.CachedWeights `json:"weights"`
	CompileCache *v1alpha1.CachedItem    `json:"compileCache"`
	Snapshot     *v1alpha1.CachedItem    `json:"snapshot"`
}

func statusCmd(d deps) *cobra.Command {
	var output string
	cmd := &cobra.Command{
		Use:   "status NAME",
		Short: "Show a model's phase, current stage and the reason it is waiting or failed",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			name := args[0]
			ctx := cmd.Context()
			kc, err := clusterClient(d, 0, nil)
			if err != nil {
				return err
			}
			if _, err := kc.PlatformData(ctx); err != nil {
				if errors.Is(err, kube.ErrPlatformNotInitialised) {
					return failf(exitNotFound, "%s", kube.ErrPlatformNotInitialised)
				}
				return failf(exitUnexpected, "%s", err)
			}
			// NAME is looked up as a ModelService first, then as an Adapter (v0.6).
			ms, err := kc.Get(ctx, name)
			if err != nil && !errors.Is(err, kube.ErrNotFound) {
				return failf(exitUnexpected, "%s", err)
			}
			if err != nil {
				a, aerr := kc.GetAdapter(ctx, name)
				if aerr != nil {
					if errors.Is(aerr, kube.ErrNotFound) {
						return failf(exitNotFound, "no model named %s", name)
					}
					return failf(exitUnexpected, "%s", aerr)
				}
				return adapterStatus(ctx, kc, d, a, output)
			}
			r := statusOf(ms)
			if r.cache, err = cacheOf(ctx, kc, ms); err != nil {
				// Any other error reading the ModelCache is not a miss (that is nil, no error), so
				// it is unexpected (docs/design/cli.md, status "The cache lines").
				return failf(exitUnexpected, "%s", err)
			}
			if ms.Spec.LoRA != nil {
				names, err := adaptersWaitingFor(ctx, kc, ms.Name)
				if err != nil {
					return failf(exitUnexpected, "%s", err)
				}
				r.lora = &loraReport{spec: ms.Spec.LoRA, names: names}
			}
			if output == "json" {
				return printStatusJSON(d.Stdout, r)
			}
			printStatusText(d.Stdout, r)
			return nil
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "text", "output format: text or json")
	return cmd
}

// statusReport is one model as `podserve status` shows it: the record's display fields, and the
// status the operator wrote (stage, reason, message). For a Failed model the message is the stored
// failure, not the reason message.
type statusReport struct {
	name, source, revision string // revision is the resolved revision's first 12 characters
	hasProfile             bool
	kind, quant, parser    string                  // the status profile's, v0.5; kind "" with no profile
	estimate               int64                   // status.profile.kvCacheBytes, v0.5
	kvCache                *v1alpha1.KVCacheStatus // status.kvCache, the engine's real one (v0.5)
	gpuType                string
	gpuCount               int32
	spot                   bool
	phase, endpoint        string
	replicas, ready        int32                     // status.replicas and status.readyReplicas (v0.3)
	auto                   *v1alpha1.AutoscalingSpec // spec.autoscaling, for the Replicas line's bounds
	lastStart              *v1alpha1.LastStart       // status.lastStart, the latest start (v0.3)
	cache                  *cacheReport              // the revision's ModelCache, nil when there is none (v0.4)
	lora                   *loraReport               // spec.lora and the base's adapters, nil without it (v0.6)
	failed                 bool                      // phase Failed: the model is stopped, and the message is the stored one
	stage                  string                    // status.stage
	reason                 string                    // status.reason
	message                string                    // status.reasonMessage; a Failed model's status.message
}

// loraReport is a LoRA base's adapters (v0.6): spec.lora, and the names of the Adapters whose
// spec.base it is, sorted.
type loraReport struct {
	spec  *v1alpha1.LoRASpec
	names []string
}

// cacheReport is what the cache lines and -o json's cache hold (v0.4, P06 AC7): the ModelCache
// found for the model's repo and resolved revision, and what its entry for status.cacheKey keeps.
// nil when there is no ModelCache to show.
type cacheReport struct {
	name     string                  // the ModelCache's name
	key      string                  // status.cacheKey, "" for none
	weights  *v1alpha1.CachedWeights // status.weights as stored
	compile  *v1alpha1.CachedItem    // the key's entry's compile cache, nil when there is no entry
	snapshot *v1alpha1.CachedItem    // the key's entry's snapshot
}

// statusOf reads one model's record and its status as of now (docs/design/cli.md, "v0.2: from the
// status only"). A Failed model is stopped: its stage shows the stop when it has happened, and its
// reason line is the stored message.
func statusOf(ms *v1alpha1.ModelService) statusReport {
	r := statusReport{
		name:      ms.Name,
		source:    ms.Spec.Model.Source,
		revision:  shortSHA(ms.Status.ResolvedRevision),
		phase:     string(ms.Status.Phase),
		endpoint:  ms.Status.Endpoint,
		spot:      ms.Spec.Accelerator.Spot == nil || *ms.Spec.Accelerator.Spot, // nil is the spec default
		replicas:  ms.Status.Replicas,
		ready:     ms.Status.ReadyReplicas,
		auto:      ms.Spec.Autoscaling,
		lastStart: ms.Status.LastStart,
		failed:    ms.Status.Phase == v1alpha1.PhaseFailed,
		stage:     string(ms.Status.Stage),
		reason:    ms.Status.Reason,
		message:   ms.Status.ReasonMessage,
	}
	if p := ms.Status.Profile; p != nil {
		r.hasProfile, r.gpuType, r.gpuCount = true, p.GPUType, p.GPUCount
		r.kind, r.quant, r.parser, r.estimate = profileKind(p), p.Quantization, p.ToolCallParser, p.KVCacheBytes
	}
	r.kvCache = ms.Status.KVCache
	if r.failed {
		r.message = ms.Status.Message
	}
	return r
}

// cacheOf reads the ModelCache named for the model's repo and resolved revision (v0.4, P06 AC7),
// nil when there is none: a model with no revision yet reads nothing, and so does one on a cluster
// whose init predates v0.4 — both are a NotFound for the object or the resource, which
// GetModelCache reports as nil with no error (docs/design/cli.md, status "The cache lines").
func cacheOf(ctx context.Context, kc *kube.Client, ms *v1alpha1.ModelService) (*cacheReport, error) {
	sha := ms.Status.ResolvedRevision
	if sha == "" {
		return nil, nil // no revision yet: nothing to name the object after
	}
	repo, err := platform.RepoFromSource(ms.Spec.Model.Source)
	if err != nil {
		return nil, nil // a source that doesn't parse names no object either
	}
	mc, err := kc.GetModelCache(ctx, platform.ModelCacheName(repo, sha))
	if err != nil || mc == nil {
		return nil, err
	}
	c := &cacheReport{name: mc.Name, key: ms.Status.CacheKey, weights: mc.Status.Weights}
	if e := mc.Status.FindEntry(ms.Status.CacheKey); e != nil {
		c.compile, c.snapshot = e.CompileCache, e.Snapshot
	}
	return c, nil
}

// printStatusText writes the text document: label and value, the labels padded to 11 columns, a
// missing value as - (docs/design/cli.md).
func printStatusText(out io.Writer, r statusReport) {
	fmt.Fprintf(out, "%-11s%s\n", "Name:", orDash(r.name))
	fmt.Fprintf(out, "%-11s%s\n", "Model:", orDash(modelLine(r)))
	fmt.Fprintf(out, "%-11s%s\n", "Kind:", orDash(kindLine(r)))
	fmt.Fprintf(out, "%-11s%s\n", "GPU:", orDash(gpuLine(r)))
	fmt.Fprintf(out, "%-11s%s\n", "KV cache:", orDash(kvCacheLine(r)))
	if r.lora != nil { // v0.6: a LoRA base's adapters, after KV cache (docs/design/cli.md)
		fmt.Fprintf(out, "%-11s%s\n", "LoRA:", loraLine(r.lora))
	}
	fmt.Fprintf(out, "%-11s%s\n", "Phase:", orDash(r.phase))
	fmt.Fprintf(out, "%-11s%s\n", "Stage:", orDash(stageValue(r)))
	fmt.Fprintf(out, "%-11s%s\n", "Reason:", orDash(reasonValue(r)))
	fmt.Fprintf(out, "%-11s%s\n", "Endpoint:", orDash(r.endpoint))
	fmt.Fprintf(out, "%-11s%s\n", "Replicas:", orDash(replicasValue(r)))
	fmt.Fprintf(out, "%-11s%s\n", "Start:", orDash(startValue(r.lastStart)))
	cacheLines(out, r.cache)
}

// loraLine is the LoRA line of a base (v0.6): how many of its spec.lora.maxCpuLoras it holds, their
// names sorted, then how many may be in one batch and the rank they may have.
func loraLine(l *loraReport) string {
	s := fmt.Sprintf("%d of %d adapters", len(l.names), l.spec.MaxCPULoras)
	if len(l.names) > 0 {
		s += " (" + strings.Join(l.names, ", ") + ")"
	}
	return fmt.Sprintf("%s, %d at once, rank up to %d", s, l.spec.MaxLoras, l.spec.MaxLoraRank)
}

// cacheLines are the cache lines (v0.4, P06 AC7): Cache, Weights, Compile and Snapshot, after
// Start, printed only when the model's ModelCache exists — left out for a model with no revision
// yet, or on a cluster whose init predates v0.4 (docs/design/cli.md, status "The cache lines").
func cacheLines(out io.Writer, c *cacheReport) {
	if c == nil {
		return
	}
	fmt.Fprintf(out, "%-11s%s\n", "Cache:", cacheValue(c))
	fmt.Fprintf(out, "%-11s%s\n", "Weights:", orDash(weightsValue(c.weights)))
	fmt.Fprintf(out, "%-11s%s\n", "Compile:", orDash(entryValue(c.compile)))
	fmt.Fprintf(out, "%-11s%s\n", "Snapshot:", orDash(entryValue(c.snapshot)))
}

// cacheValue is the Cache line: the ModelCache's name, then " (key <KEY>)" with status.cacheKey
// when there is one.
func cacheValue(c *cacheReport) string {
	if c.key == "" {
		return c.name
	}
	return fmt.Sprintf("%s (key %s)", c.name, c.key)
}

// weightsValue is the Weights line from status.weights: the state, the size when bytes are known,
// then the fetch's error code (docs/design/cli.md, status "The cache lines").
func weightsValue(w *v1alpha1.CachedWeights) string {
	if w == nil {
		return ""
	}
	return cacheStateValue(string(w.State), w.Bytes, w.Code)
}

// entryValue is the Compile or Snapshot line from the key's entry's item: the state, the size when
// bytes are known, then the message saying why (docs/design/cli.md, status "The cache lines").
func entryValue(i *v1alpha1.CachedItem) string {
	if i == nil {
		return ""
	}
	return cacheStateValue(string(i.State), i.Bytes, i.Message)
}

// cacheStateValue is one cached thing's text: <STATE>, then ", <SIZE>" when bytes are known (above
// 0), then " (<NOTE>)" when there is one — the weights' code, an item's message.
func cacheStateValue(state string, bytes int64, note string) string {
	s := state
	if bytes > 0 {
		s += ", " + cacheSize(bytes)
	}
	if note != "" {
		s += " (" + note + ")"
	}
	return s
}

// modelLine is the source, @, and the resolved revision's first 12 characters; the revision is left
// out when the record has none yet.
func modelLine(r statusReport) string {
	if r.revision == "" {
		return r.source
	}
	return r.source + " @ " + r.revision
}

// kindLine is the Kind line (v0.5): the kind, then ", <QUANTIZATION>" and ", tool calls <PARSER>"
// when the status profile has them; "" with no profile.
func kindLine(r statusReport) string {
	s := r.kind
	if s == "" {
		return ""
	}
	if r.quant != "" {
		s += ", " + r.quant
	}
	if r.parser != "" {
		s += ", tool calls " + r.parser
	}
	return s
}

// kvCacheLine is the KV cache line (v0.5): what vLLM made against the profile's estimate, in GiB;
// "none" for an encoder; "" with no profile and nothing read.
func kvCacheLine(r statusReport) string {
	switch kv := r.kvCache; {
	case kv != nil && kv.None:
		return "none"
	case kv != nil && kv.Tokens > 0:
		return fmt.Sprintf("%s GiB, %d tokens (estimated %s GiB)", gib1(kv.Bytes), kv.Tokens, gib1(r.estimate))
	case !r.hasProfile:
		return ""
	case r.estimate == 0:
		return "none"
	}
	return fmt.Sprintf("not read yet (estimated %s GiB)", gib1(r.estimate))
}

// gpuLine is the recorded profile's GPU and capacity mode, "" when the record has no profile.
func gpuLine(r statusReport) string {
	if !r.hasProfile {
		return ""
	}
	mode := "on-demand"
	if r.spot {
		mode = "spot"
	}
	return fmt.Sprintf("%dx %s, %s", r.gpuCount, r.gpuType, mode)
}

// stageValue is where the model stands: the status's stage, shown as "stopped (replicas 0)" behind
// a Failed model the operator has stopped (D-027).
func stageValue(r statusReport) string {
	if r.failed && r.stage == string(v1alpha1.StageStopped) {
		return "stopped (replicas 0)"
	}
	return r.stage
}

// reasonValue is why the model is waiting or failed: the status's reason and message, or a Failed
// model's stored message. The message is never cut (docs/design/cli.md).
func reasonValue(r statusReport) string {
	if r.failed {
		return r.message
	}
	if r.reason == "" {
		return ""
	}
	return fmt.Sprintf("%s: %s", r.reason, r.message)
}

// replicasValue is the Replicas line (v0.3): "<READY> ready of <ASKED FOR>", from the status's
// counts, or "-" under list's rule — the stage empty or fetch, so no Deployment yet. A model with
// spec.autoscaling adds its bounds, and, with a minimum of 0, the idle period it sleeps after, as
// the spec has it or 15m (docs/design/cli.md, status "Replicas").
func replicasValue(r statusReport) string {
	if !countsShown(v1alpha1.Stage(r.stage)) {
		return ""
	}
	s := fmt.Sprintf("%d ready of %d", r.ready, r.replicas)
	if a := r.auto; a != nil {
		min := int32(1)
		if a.MinReplicas != nil {
			min = *a.MinReplicas
		}
		if min == 0 {
			idle := a.IdleAfter
			if idle == "" {
				idle = v1alpha1.DefaultIdleAfter
			}
			s += fmt.Sprintf(" (autoscaling 0-%d, idle after %s)", a.MaxReplicas, idle)
		} else {
			s += fmt.Sprintf(" (autoscaling %d-%d)", min, a.MaxReplicas)
		}
	}
	return s
}

// mmss is a duration as m:ss, the way deploy prints its times (docs/design/cli.md, status "Start").
func mmss(d time.Duration) string {
	return fmt.Sprintf("%d:%02d", int(d.Minutes()), int(d.Seconds())%60)
}

// startValue is the Start line (v0.3, P05 AC5): the model's latest start, from status.lastStart,
// "-" when there is none — as for a model v0.2.1's operator started. Finished, it is
// "<KIND>, <TIME> (<STAGE> <TIME>, …)", the first time from startedAt to readyAt and each stage's
// its seconds; running or never finished, "<KIND>, not ready yet (<STAGE> <TIME>, <STAGE>)", the
// last stage without a time unless the status has its seconds. With no stages, the parentheses and
// the space before them are left out. A finished start whose engine is set gets ", <ENGINE>" after
// its time (v0.4; docs/design/cli.md, status "Start").
func startValue(ls *v1alpha1.LastStart) string {
	if ls == nil {
		return ""
	}
	elapsed := "not ready yet"
	if ls.ReadyAt != nil {
		elapsed = mmss(ls.ReadyAt.Sub(ls.StartedAt.Time))
		if ls.Engine != "" {
			elapsed += ", " + string(ls.Engine)
		}
	}
	s := string(ls.Kind) + ", " + elapsed
	parts := make([]string, 0, len(ls.Stages))
	for _, st := range ls.Stages {
		if st.Seconds == nil {
			parts = append(parts, string(st.Stage))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s %s", st.Stage, mmss(time.Duration(*st.Seconds)*time.Second)))
	}
	if len(parts) > 0 {
		s += " (" + strings.Join(parts, ", ") + ")"
	}
	return s
}

// printStatusJSON writes one JSON object (docs/design/cli.md): the stage and reason as the status
// has them, the message as the reason's — a Failed model's stored failure instead — the counts and
// the latest start from v0.3, `lastStart` null when there is none, and the cache object from v0.4,
// null where the text leaves the cache lines out.
func printStatusJSON(out io.Writer, r statusReport) error {
	doc := statusJSON{
		Name:          r.name,
		Source:        r.source,
		Kind:          r.kind,
		Quantization:  r.quant,
		ToolParser:    r.parser,
		Revision:      r.revision,
		GPUType:       r.gpuType,
		GPUCount:      r.gpuCount,
		Spot:          r.spot,
		KVCache:       r.kvCache,
		EstimatedKV:   r.estimate,
		Phase:         r.phase,
		Stage:         r.stage,
		Reason:        r.reason,
		Message:       r.message,
		Endpoint:      r.endpoint,
		Replicas:      r.replicas,
		ReadyReplicas: r.ready,
		LastStart:     r.lastStart,
	}
	if c := r.cache; c != nil {
		doc.Cache = &cacheJSON{
			Name:         c.name,
			Key:          c.key,
			Weights:      c.weights,
			CompileCache: c.compile,
			Snapshot:     c.snapshot,
		}
	}
	if l := r.lora; l != nil { // v0.6: spec.lora and the base's adapters; null without it
		names := l.names
		if names == nil {
			names = []string{}
		}
		doc.LoRA = &loraJSON{
			MaxLoras:    l.spec.MaxLoras,
			MaxLoraRank: l.spec.MaxLoraRank,
			MaxCPULoras: l.spec.MaxCPULoras,
			Adapters:    names,
		}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	fmt.Fprintln(out, string(b))
	return nil
}
