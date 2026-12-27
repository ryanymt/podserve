package main

// adapter.go is the LoRA adapter's own plan, manifest, deploy, wait and status (v0.6, P08 D-112,
// D-117, D-118; docs/design/cli.md, "An adapter" and "Deploying an adapter"). The check is
// modelservice.CheckAdapter, the reading the CLI and the operator share. A source is known to be an
// adapter when --base is given, or because planning it as a model refused it with LORA_ADAPTER —
// never by its name.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/render"
)

// loraRanks are --max-lora-rank's values (docs/design/cli.md, "A base with LoRA"): plan checks the
// limit as a usage error, before anything else runs; deploy leaves it to Validate.
var loraRanks = map[int]bool{8: true, 16: true, 32: true, 64: true, 128: true}

// loraRequested says whether the flags ask for LoRA: --lora, or any limit given, turns it on;
// --lora=false alone doesn't (docs/design/cli.md, "A base with LoRA" and deploy's "The LoRA flags").
// plan has no --max-cpu-loras, which then counts as not given.
func loraRequested(cmd *cobra.Command, lora bool) bool {
	if anyChanged(cmd, "max-loras", "max-lora-rank", "max-cpu-loras") {
		return true
	}
	return cmd.Flags().Changed("lora") && lora
}

// checkAdapter reads one adapter and checks it against its base (modelservice.CheckAdapter), and
// maps the reading's errors to the CLI's (docs/design/cli.md): an adapter that names no base is a
// usage error; a base the Hub doesn't have, or refuses, is a Hub error naming the base.
func checkAdapter(ctx context.Context, d deps, src modelSource, baseRepo, baseRev string, maxLoraRank int, mismatch bool,
) (profile.Adapter, profile.AdapterResult, *refusal, error) {
	a, res, r, err := modelservice.CheckAdapter(ctx, d.NewHF(d.Getenv("HF_TOKEN")), modelservice.AdapterCheck{
		Repo:         src.repo,
		Revision:     src.revision(),
		Base:         baseRepo,
		BaseRevision: baseRev,
		Request: profile.AdapterRequest{
			MaxLoraRank:       maxLoraRank,
			AllowBaseMismatch: mismatch,
			HasToken:          d.Getenv("HF_TOKEN") != "",
		},
	})
	if err != nil {
		if errors.Is(err, modelservice.ErrNoBase) {
			return a, res, nil, failf(exitUsage, "%s doesn't say which model it was made on; pass --base hf://ORG/MODEL", src.repo)
		}
		var re *modelservice.RepoError
		if errors.As(err, &re) {
			return a, res, nil, hubError(modelSource{repo: re.Repo, rev: re.Revision}, re.Err)
		}
		return a, res, nil, failf(exitUnexpected, "%s", err)
	}
	if r != nil {
		return a, res, &refusal{code: r.Code, message: r.Message}, nil
	}
	return a, res, nil, nil
}

// planAdapter checks one adapter as plan's answer and prints it (docs/design/cli.md, "An adapter"):
// the text or the JSON, no quota line and no gcloud — an adapter takes no GPU of its own. base is
// the --base source, or nil for the repo the adapter names.
func planAdapter(ctx context.Context, d deps, src modelSource, base *modelSource, maxLoraRank int, mismatch bool, output string) error {
	var baseRepo, baseRev string
	if base != nil {
		baseRepo, baseRev = base.repo, base.rev
	}
	a, res, ref, err := checkAdapter(ctx, d, src, baseRepo, baseRev, maxLoraRank, mismatch)
	if err != nil {
		return err
	}
	if ref != nil {
		if output == "json" {
			return printAdapterJSON(d.Stdout, a, nil, ref)
		}
		return ref.error(src.repo)
	}
	if output == "json" {
		return printAdapterJSON(d.Stdout, a, &res, nil)
	}
	printAdapterText(d.Stdout, res, maxLoraRank)
	return nil
}

// ---- deploy ---------------------------------------------------------------------------------------

// deployAdapterModelFlags are deploy's flags a model may have and an adapter may not, in the order
// of the flag tables (docs/design/cli.md, "Deploying an adapter"): the first given is named.
var deployAdapterModelFlags = []string{
	"task", "gpu", "gpus", "max-model-len", "gpu-memory-percent", "spot",
	"replicas", "min-replicas", "max-replicas", "idle-after", "warm-node", "snapshots",
	"lora", "max-loras", "max-lora-rank", "max-cpu-loras",
}

// deployAdapterFlag is the usage error for a model's flag beside --base.
func deployAdapterFlag(cmd *cobra.Command) error {
	for _, f := range deployAdapterModelFlags {
		if cmd.Flags().Changed(f) {
			return failf(exitUsage, "--base deploys a LoRA adapter; --%s is for a model", f)
		}
	}
	return nil
}

// runAdapterDeploy walks the adapter deploy's order (docs/design/cli.md, "Deploying an adapter"):
// the Adapter, the platform settings, the base, the name, the check — each step that fails ends the
// deploy with nothing written — then, unless --dry-run, the apply and the operator's status from
// there on.
func runAdapterDeploy(ctx context.Context, d deps, o *deployOpts, a *v1alpha1.Adapter, start time.Time) error {
	// 1. The Adapter itself.
	v1alpha1.DefaultAdapter(a)
	if errs := v1alpha1.ValidateAdapter(a); len(errs) > 0 {
		lines := make([]string, len(errs))
		for i, e := range errs {
			lines[i] = "invalid spec: " + e.Error()
		}
		return failLines(exitUsage, lines...)
	}
	repo, err := platform.RepoFromSource(a.Spec.Source)
	if err != nil {
		return failf(exitUsage, "%s", err)
	}

	kc, err := clusterClient(d, 0, nil)
	if err != nil {
		return err
	}
	// 2. The platform settings, as a model's.
	data, err := kc.PlatformData(ctx)
	if err != nil {
		if errors.Is(err, kube.ErrPlatformNotInitialised) {
			return failf(exitNotFound, "%s", kube.ErrPlatformNotInitialised)
		}
		return failf(exitUnexpected, "%s", err)
	}
	plat, err := platform.FromData(data)
	if err != nil {
		return failf(exitNotFound, "%s", err)
	}
	// 3. The base: a ModelService that serves adapters. Deploying an adapter never wakes it.
	base, err := kc.Get(ctx, a.Spec.Base)
	if err != nil {
		if errors.Is(err, kube.ErrNotFound) {
			return failf(exitNotFound, "no model named %s: deploy the base model first", a.Spec.Base)
		}
		return failf(exitUnexpected, "%s", err)
	}
	if base.Spec.LoRA == nil {
		return refusal{code: v1alpha1.AdapterBaseNoLoRA,
			message: fmt.Sprintf("its base %s serves no adapters; deploy the base again with --lora (spec.lora)", a.Spec.Base),
		}.error(repo)
	}
	// 4. The name must be free: an adapter is served by its base's pods, under its own name.
	if _, err := kc.Get(ctx, a.Name); err == nil {
		return failf(exitUsage, "a model named %s exists already; give the adapter another name with --name", a.Name)
	} else if !errors.Is(err, kube.ErrNotFound) {
		return failf(exitUnexpected, "%s", err)
	}
	// 5. The check, as plan's: against the base as it runs (its repo at its resolved revision, its
	// rank limit) and the Adapter's allowance.
	baseRepo, err := platform.RepoFromSource(base.Spec.Model.Source)
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	baseRev := base.Status.ResolvedRevision
	if baseRev == "" {
		baseRev = base.Spec.Model.Revision
	}
	src := modelSource{repo: repo, rev: a.Spec.Revision}
	read, res, ref, err := checkAdapter(ctx, d, src, baseRepo, baseRev, int(base.Spec.LoRA.MaxLoraRank), a.Spec.AllowBaseMismatch)
	if err != nil {
		return err
	}
	if ref != nil {
		return ref.error(repo)
	}
	fmt.Fprintf(d.Stdout, "Planned: rank %d, %s, on %s (%s @ %s)\n",
		res.Rank, cacheSize(res.SizeBytes), a.Spec.Base, res.Repo, shortSHA(res.Revision))
	for _, w := range res.Warnings {
		fmt.Fprintf(d.Stdout, "warning: %s\n", w)
	}

	if o.dryRun {
		docs, err := adapterDocs(a, repo, res.Revision, read, plat, d)
		if err != nil {
			return err
		}
		return printYAMLDocs(d.Stdout, docs)
	}
	return applyAdapter(ctx, kc, d, o, start, a, res, repo, plat)
}

// adapterDocs is --dry-run's two documents for an adapter: the Adapter, and its fetch Job
// (docs/design/cli.md, "Deploying an adapter"). It writes nothing.
func adapterDocs(a *v1alpha1.Adapter, repo, revision string, read profile.Adapter, plat platform.Platform, d deps) ([]runtime.Object, error) {
	out := a.DeepCopy()
	out.APIVersion = v1alpha1.GroupVersion.String()
	out.Kind = v1alpha1.AdapterKind
	out.Status = v1alpha1.AdapterStatus{}
	in := render.Input{
		Repo:              repo,
		Revision:          revision,
		Platform:          plat,
		FetchScratchBytes: adapterScratchBytes(read),
		Version:           d.Version,
		Launcher:          d.Launcher,
	}
	job, err := render.FetchJob(in)
	if err != nil {
		return nil, failf(exitUnexpected, "%s", err)
	}
	return []runtime.Object{out, job}, nil
}

// adapterScratchBytes is what the adapter's fetch Job's scratch volume must hold: the sum of the two
// largest files the fetch copies, as hf.FetchScratchBytes is of a model's.
func adapterScratchBytes(a profile.Adapter) int64 {
	var largest, second int64
	for _, f := range a.Files {
		if !platform.FetchFileAllowed(f.Name) {
			continue
		}
		if f.Size > largest {
			largest, second = f.Size, largest
		} else if f.Size > second {
			second = f.Size
		}
	}
	return largest + second
}

// applyAdapter applies the Adapter and its one annotation, and follows the operator's status
// (docs/design/cli.md, "Deploying an adapter", "Applying"). The annotation is restarted-at only: the
// time now when the existing Adapter's phase is Failed, else the value it has, else none — so a
// failed adapter is tried again, and a running one's deploy follows its current status.
func applyAdapter(ctx context.Context, kc *kube.Client, d deps, o *deployOpts, start time.Time,
	a *v1alpha1.Adapter, res profile.AdapterResult, repo string, plat platform.Platform,
) error {
	existing, err := kc.GetAdapter(ctx, a.Name)
	if err != nil && !errors.Is(err, kube.ErrNotFound) {
		return failf(exitUnexpected, "%s", err)
	}
	applied := a.DeepCopy() // the caller's object keeps the spec as it built it
	var ann map[string]string
	if existing != nil {
		switch {
		case existing.Status.Phase == v1alpha1.AdapterFailed:
			ann = map[string]string{v1alpha1.AnnotationRestartedAt: d.Now().UTC().Format(time.RFC3339)}
		case existing.Annotations[v1alpha1.AnnotationRestartedAt] != "":
			ann = map[string]string{v1alpha1.AnnotationRestartedAt: existing.Annotations[v1alpha1.AnnotationRestartedAt]}
		}
	}
	applied.Annotations = ann
	if _, err := kc.ApplyAdapter(ctx, applied); err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	cur, err := kc.GetAdapter(ctx, a.Name)
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	gen, restartedAt := cur.Generation, cur.Annotations[v1alpha1.AnnotationRestartedAt]
	stageLine(d.Stdout, start, d, "record", "applied podserve/"+a.Name)

	f := &adapterFollower{
		ctx: ctx, kc: kc, d: d, start: start,
		name:   a.Name,
		served: a.Spec.ServedModelName,
		base:   a.Spec.Base,
		repo:   repo,
		sha:    res.Revision,
		bucket: plat.Bucket,
	}
	waitStart := d.Now()
	for {
		d.Sleep(attemptPoll)
		cur, err := kc.GetAdapter(ctx, a.Name)
		if err != nil {
			return adapterReadErr(a.Name, err)
		}
		if st := cur.Status; st.ObservedGeneration == gen && st.RestartedAt == restartedAt {
			return f.follow(ctx, kc, o.timeout, cur)
		}
		if d.Now().Sub(waitStart) >= attemptLimit {
			return failf(exitNoOperator,
				"no operator answered: %s has no status for generation %d after 60s; check the operator with: kubectl -n podserve get deploy podserve-operator",
				a.Name, gen)
		}
	}
}

// adapterReadErr maps one read of the Adapter: deleted while deploy followed it (v0.6) exits 4, any
// other error stays exit 1 (docs/design/cli.md, "Deploying an adapter", "The errors").
func adapterReadErr(name string, err error) error {
	if errors.Is(err, kube.ErrNotFound) {
		return failf(exitNotFound, "no adapter named %s: it was deleted while deploy followed it", name)
	}
	return failf(exitUnexpected, "%s", err)
}

// adapterFollower carries what the adapter's lines are printed from: the check's answer, and what
// has been printed so far.
type adapterFollower struct {
	ctx   context.Context
	kc    *kube.Client
	d     deps
	start time.Time

	name   string // the Adapter's name
	served string // spec.servedModelName
	base   string // spec.base, the ModelService's name
	repo   string // ORG/ADAPTER, as the check resolved it
	sha    string // the locally resolved revision
	bucket string // the platform's bucket

	lastPhase  v1alpha1.AdapterPhase // the phase last printed
	lastReason string                // the reason and message last printed, with a separator
}

// follow prints one read of the Adapter's status after another, 5 s apart, until it is Ready or
// Idle, or fails: a line each time the phase changes, and in Pending and Loading also when the
// reason or its message does (docs/design/cli.md, "Deploying an adapter", "Following"). It exits 5
// when the timeout passes first.
func (f *adapterFollower) follow(ctx context.Context, kc *kube.Client, timeout time.Duration, cur *v1alpha1.Adapter) error {
	for {
		done, err := f.step(cur)
		if done || err != nil {
			return err
		}
		if f.d.Now().Sub(f.start) >= timeout {
			return failf(exitTimeout, "%s is not ready after %s (%s); the operator keeps trying, see: podserve status %s",
				f.name, timeout, cur.Status.Phase, f.name)
		}
		f.d.Sleep(followPoll)
		if cur, err = kc.GetAdapter(ctx, f.name); err != nil {
			return adapterReadErr(f.name, err)
		}
	}
}

// step prints what one read of the status says, and reports whether the deploy is over.
func (f *adapterFollower) step(cur *v1alpha1.Adapter) (bool, error) {
	st := cur.Status

	// A line when the phase changes; a failed adapter's block is the end of it, and prints none.
	if st.Phase != f.lastPhase {
		f.lastPhase = st.Phase
		f.lastReason = st.Reason + "\x00" + st.Message
		if st.Phase != v1alpha1.AdapterFailed {
			f.line(f.phaseText(st))
		}
	} else if st.Phase == v1alpha1.AdapterPending || st.Phase == v1alpha1.AdapterLoading {
		// The reason and its message, each time either changes, cut as a model's is.
		if st.Reason != "" {
			if key := st.Reason + "\x00" + st.Message; key != f.lastReason {
				f.lastReason = key
				f.line(st.Reason + ": " + cut(st.Message))
			}
		}
	}

	// Ready, or Idle: the base's endpoint, read now — a base still coming up when the deploy began
	// has its address by the end. A read that fails, for any reason, leaves the two lines out: the
	// adapter is deployed, and the deploy exits 0 all the same (a deploy never wakes its base).
	if st.Phase == v1alpha1.AdapterReady || st.Phase == v1alpha1.AdapterIdle {
		f.endpoints(f.baseEndpoint())
		return true, nil
	}
	// Failed: by reason (docs/design/cli.md, "Deploying an adapter", "The errors").
	if st.Phase == v1alpha1.AdapterFailed {
		return true, f.failure(&st)
	}
	return false, nil
}

// phaseText is a phase line's text: the reason while the adapter waits for its base or its loading,
// otherwise the phase's own.
func (f *adapterFollower) phaseText(st v1alpha1.AdapterStatus) string {
	switch st.Phase {
	case v1alpha1.AdapterPending:
		if st.Reason != "" {
			return st.Reason + ": " + cut(st.Message)
		}
		return "waiting for the operator"
	case v1alpha1.AdapterCaching:
		return fmt.Sprintf("%s@%s into gs://%s/%s", f.repo, shortSHA(f.sha), f.bucket, platform.ModelPrefix(f.repo, f.sha))
	case v1alpha1.AdapterLoading:
		if st.Reason != "" {
			return st.Reason + ": " + cut(st.Message)
		}
		return "on " + f.base
	case v1alpha1.AdapterReady:
		return f.name + " is ready"
	case v1alpha1.AdapterIdle:
		return f.base + " sleeps; the first request for " + f.served + " wakes it"
	}
	return string(st.Phase)
}

// failure maps a failed adapter to its exit code and line, by the status's reason.
func (f *adapterFollower) failure(st *v1alpha1.AdapterStatus) error {
	switch st.Reason {
	case v1alpha1.AdapterFetchFailed:
		return failf(exitFetchFailed, "%s", st.Message)
	case v1alpha1.AdapterLoadFailed:
		return failf(exitFailedToStart, "%s failed to load: %s", f.name, st.Message)
	case v1alpha1.AdapterInvalidSpec:
		return failf(exitUsage, "invalid spec: %s", st.Message)
	}
	return failf(exitRefused, "cannot serve %s: %s (%s)", f.repo, st.Message, st.Reason)
}

// baseEndpoint is the base's status.endpoint as the deploy ends, read again so a base that was
// still coming up when the deploy began counts too. "" when the read fails, for any reason.
func (f *adapterFollower) baseEndpoint() string {
	base, err := f.kc.Get(f.ctx, f.base)
	if err != nil {
		return ""
	}
	return base.Status.Endpoint
}

// endpoints is the two last lines of a deploy, when the base has an address to give.
func (f *adapterFollower) endpoints(endpoint string) {
	if endpoint == "" {
		return
	}
	fmt.Fprintf(f.d.Stdout, "Endpoint (in the VPC): %s (model %q)\n", endpoint, f.served)
	fmt.Fprintln(f.d.Stdout, "Try it: podserve port-forward   then   curl localhost:8000/v1/models")
}

// line prints one stage line, with the time elapsed since deploy started.
func (f *adapterFollower) line(text string) {
	stageLine(f.d.Stdout, f.start, f.d, strings.ToLower(string(f.lastPhase)), text)
}

// ---- status ---------------------------------------------------------------------------------------

// adapterReport is one Adapter as `podserve status` shows it (v0.6): its record, and the base's
// endpoint while the adapter is Ready or Idle.
type adapterReport struct {
	name, source, revision, base, served string
	rank                                 int32
	size                                 int64
	phase, reason, message, endpoint     string
	pods                                 []string
}

// adapterStatus is `podserve status` of one Adapter (v0.6). The endpoint is the base's, as `list`
// has it; the base's pods are the ones that hold the adapter.
func adapterStatus(ctx context.Context, kc *kube.Client, d deps, a *v1alpha1.Adapter, output string) error {
	endpoint := ""
	base, err := kc.Get(ctx, a.Spec.Base)
	switch {
	case err == nil:
		endpoint = base.Status.Endpoint
	case errors.Is(err, kube.ErrNotFound):
	default:
		return failf(exitUnexpected, "%s", err)
	}
	r := adapterReport{
		name:     a.Name,
		source:   a.Spec.Source,
		revision: shortSHA(a.Status.ResolvedRevision),
		base:     a.Spec.Base,
		served:   a.Spec.ServedModelName,
		rank:     a.Status.Rank,
		size:     a.Status.SizeBytes,
		phase:    string(a.Status.Phase),
		reason:   a.Status.Reason,
		message:  a.Status.Message,
		pods:     a.Status.Pods,
	}
	if a.Status.Phase == v1alpha1.AdapterReady || a.Status.Phase == v1alpha1.AdapterIdle {
		r.endpoint = endpoint // the base's, as `list` has it
	}
	if output == "json" {
		return printAdapterStatusJSON(d.Stdout, r)
	}
	printAdapterStatusText(d.Stdout, r)
	return nil
}

// printAdapterStatusText writes the adapter's text document: label and value, the labels padded to
// 11 columns, a missing value as - (docs/design/cli.md, "An adapter"). Rank and Weights are - while
// they are 0.
func printAdapterStatusText(out io.Writer, r adapterReport) {
	model := r.source
	if r.revision != "" {
		model += " @ " + r.revision
	}
	fmt.Fprintf(out, "%-11s%s\n", "Name:", orDash(r.name))
	fmt.Fprintf(out, "%-11s%s\n", "Adapter:", orDash(model))
	fmt.Fprintf(out, "%-11s%s\n", "Base:", orDash(r.base))
	fmt.Fprintf(out, "%-11s%s\n", "Model:", orDash(r.served))
	fmt.Fprintf(out, "%-11s%s\n", "Rank:", orDash(rankValue(r.rank)))
	fmt.Fprintf(out, "%-11s%s\n", "Weights:", orDash(weightsLine(r.size)))
	fmt.Fprintf(out, "%-11s%s\n", "Phase:", orDash(r.phase))
	fmt.Fprintf(out, "%-11s%s\n", "Reason:", orDash(adapterReason(r)))
	fmt.Fprintf(out, "%-11s%s\n", "Endpoint:", orDash(r.endpoint))
	fmt.Fprintf(out, "%-11s%s\n", "Pods:", orDash(strings.Join(r.pods, ", ")))
}

// rankValue is the adapter's effective rank, "" while the status has none.
func rankValue(rank int32) string {
	if rank == 0 {
		return ""
	}
	return fmt.Sprintf("%d", rank)
}

// weightsLine is the adapter's weights file's size, "" while the status has none.
func weightsLine(size int64) string {
	if size == 0 {
		return ""
	}
	return cacheSize(size)
}

// adapterReason is why the adapter waits or failed: the status's reason and message.
func adapterReason(r adapterReport) string {
	if r.reason == "" {
		return ""
	}
	return fmt.Sprintf("%s: %s", r.reason, r.message)
}

// adapterStatusJSON is `status -o json`'s document for an adapter (v0.6): one object, no key
// omitted, pods never null.
type adapterStatusJSON struct {
	Name      string   `json:"name"`
	Source    string   `json:"source"`
	Kind      string   `json:"kind"`
	Revision  string   `json:"revision"`
	Base      string   `json:"base"`
	Served    string   `json:"servedModelName"`
	Rank      int32    `json:"rank"`
	SizeBytes int64    `json:"sizeBytes"`
	Phase     string   `json:"phase"`
	Reason    string   `json:"reason"`
	Message   string   `json:"message"`
	Endpoint  string   `json:"endpoint"`
	Pods      []string `json:"pods"`
}

// printAdapterStatusJSON writes it, indented by two spaces.
func printAdapterStatusJSON(out io.Writer, r adapterReport) error {
	pods := r.pods
	if pods == nil {
		pods = []string{}
	}
	doc := adapterStatusJSON{
		Name:      r.name,
		Source:    r.source,
		Kind:      "lora",
		Revision:  r.revision,
		Base:      r.base,
		Served:    r.served,
		Rank:      r.rank,
		SizeBytes: r.size,
		Phase:     r.phase,
		Reason:    r.reason,
		Message:   r.message,
		Endpoint:  r.endpoint,
		Pods:      pods,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	fmt.Fprintln(out, string(b))
	return nil
}
