package main

// deploy.go is `podserve deploy`: build (or load) a ModelService, default and validate it, read the
// platform settings, plan the profile, and run the quota preflight — everything v0.1 did before it
// touched the cluster. From v0.2 (D13) deploy is a client of the operator: it applies the spec and
// its annotations, waits for the operator to take *its* attempt, and prints v0.1's lines from the
// status alone. The CLI never writes the status and never touches a child object
// (docs/design/cli.md, "deploy as a client").

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/quota"
	"github.com/ryanymt/podserve/pkg/render"
)

// exitNoOperator is deploy's exit code when the operator doesn't answer (v0.2, D13): no attempt
// appears for the spec deploy applied, or the status stops changing (docs/design/cli.md).
const exitNoOperator = 8

// The waits of a deploy that follows the operator (docs/design/cli.md, "Waiting for the operator").
const (
	attemptPoll  = 2 * time.Second  // how often deploy reads for its attempt
	attemptLimit = 60 * time.Second // how long deploy waits for the operator to take its attempt
	followPoll   = 5 * time.Second  // how often deploy reads the status while it follows
	stopPoll     = 5 * time.Second  // how often deploy re-reads while waiting for the stop
	stopLimit    = 30 * time.Second // how long the stop may take after a failure
)

// stallMargin is added to the start timeout: how long a status may stay unchanged before deploy
// decides no operator is answering (D13).
const stallMargin = 2 * time.Minute

// specFlags are deploy's flags that map to spec fields; they cannot be combined with -f. The last
// two are v0.6's: --base makes SOURCE an adapter, so it is one too.
var specFlags = []string{
	"revision", "task", "gpu", "gpus", "max-model-len", "gpu-memory-percent",
	"name", "served-model-name", "spot", "replicas",
	"min-replicas", "max-replicas", "idle-after", "warm-node",
	"snapshots",
	"lora", "max-loras", "max-lora-rank", "max-cpu-loras",
	"base", "allow-base-mismatch",
}

// loraFlags are deploy's LoRA flags (v0.6): any of the four sets spec.lora, with only the limits
// whose flags were given.
var loraFlags = []string{"lora", "max-loras", "max-lora-rank", "max-cpu-loras"}

// scalingFlags are deploy's autoscaling flags (v0.3, D4; --warm-node from v0.4, P06 D6): any of them
// sets spec.autoscaling, with only the fields whose flags were given.
var scalingFlags = []string{"min-replicas", "max-replicas", "idle-after", "warm-node"}

type deployOpts struct {
	// plan's flags (without -o)
	revision    string
	task        string
	gpu         string
	gpus        int
	maxModelLen int
	gpuMemPct   int
	// deploy's own
	name        string
	served      string
	spot        bool
	replicas    int32
	minReplicas int32
	maxReplicas int32
	idleAfter   string
	warmNode    bool
	snapshots   bool
	lora        bool
	maxLoras    int32
	maxLoraRank int32
	maxCPULoras int32
	base        string
	mismatch    bool
	timeout     time.Duration
	dryRun      bool
	file        string
}

func deployCmd(d deps) *cobra.Command {
	opts := &deployOpts{
		revision:    "main",
		task:        "auto",
		gpu:         "auto",
		gpuMemPct:   profile.DefaultGPUMemoryPercent,
		spot:        true,
		replicas:    1,
		minReplicas: 1,
		maxReplicas: 0,
		idleAfter:   "",
		warmNode:    false,
		timeout:     30 * time.Minute,
	}
	cmd := &cobra.Command{
		Use:   "deploy (SOURCE [flags] | -f FILE)",
		Short: "Deploy a Hugging Face model on the cluster",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runDeploy(cmd, args, d, opts)
		},
	}
	cmd.Flags().StringVar(&opts.revision, "revision", opts.revision, "model revision (branch, tag or commit SHA)")
	cmd.Flags().StringVar(&opts.task, "task", opts.task, "what the model is for: auto, generate, embed or rerank")
	cmd.Flags().StringVar(&opts.gpu, "gpu", opts.gpu, "GPU type from the catalogue, or auto")
	cmd.Flags().IntVar(&opts.gpus, "gpus", opts.gpus, "number of GPUs per replica (0 = choose)")
	cmd.Flags().IntVar(&opts.maxModelLen, "max-model-len", opts.maxModelLen, "context length cap in tokens (0 = choose)")
	cmd.Flags().IntVar(&opts.gpuMemPct, "gpu-memory-percent", opts.gpuMemPct, "share of each GPU's memory vLLM may use")
	cmd.Flags().StringVar(&opts.name, "name", opts.name, "name to deploy under (default: derived from the model)")
	cmd.Flags().StringVar(&opts.served, "served-model-name", opts.served, "the model name clients send (default: the repo id)")
	cmd.Flags().BoolVar(&opts.spot, "spot", opts.spot, "ask for spot GPU capacity")
	cmd.Flags().Int32Var(&opts.replicas, "replicas", opts.replicas, "number of serving pods")
	cmd.Flags().Int32Var(&opts.minReplicas, "min-replicas", opts.minReplicas, "fewest serving pods when the model autoscales")
	cmd.Flags().Int32Var(&opts.maxReplicas, "max-replicas", opts.maxReplicas, "most serving pods when the model autoscales (default: none)")
	cmd.Flags().StringVar(&opts.idleAfter, "idle-after", opts.idleAfter, "how long a model with --min-replicas 0 goes without a request before it sleeps (default 15m with --min-replicas 0)")
	cmd.Flags().BoolVar(&opts.warmNode, "warm-node", opts.warmNode, "keep a GPU node ready while the model sleeps (needs --min-replicas 0)")
	cmd.Flags().BoolVar(&opts.snapshots, "snapshots", opts.snapshots, "start the model's pods from a GKE Pod snapshot (text models on one GPU only)")
	cmd.Flags().BoolVar(&opts.lora, "lora", opts.lora, "serve LoRA adapters beside this model (spec.lora)")
	cmd.Flags().Int32Var(&opts.maxLoras, "max-loras", v1alpha1.DefaultMaxLoras, "how many adapters one batch may use (with --lora)")
	cmd.Flags().Int32Var(&opts.maxLoraRank, "max-lora-rank", v1alpha1.DefaultMaxLoraRank, "the largest adapter rank (with --lora)")
	cmd.Flags().Int32Var(&opts.maxCPULoras, "max-cpu-loras", v1alpha1.DefaultMaxCPULoras, "how many adapters the model may hold in all (with --lora)")
	cmd.Flags().StringVar(&opts.base, "base", opts.base, "deploy SOURCE as a LoRA adapter on this model (its name)")
	cmd.Flags().BoolVar(&opts.mismatch, "allow-base-mismatch", opts.mismatch, "serve an adapter though it names another base model")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", opts.timeout, "how long to wait for the model to become ready")
	cmd.Flags().BoolVar(&opts.dryRun, "dry-run", false, "print the rendered objects as YAML instead of deploying")
	cmd.Flags().StringVarP(&opts.file, "file", "f", opts.file, "load the ModelService or Adapter from a YAML file")
	return cmd
}

// buildSpec assembles the ModelService from SOURCE and flags, or from the -f FILE's bytes (read
// once, by the caller: the file may be a pipe), and defaults and validates it (docs/design/cli.md).
// The parsed source comes back for the Hub and rendering calls.
func buildSpec(cmd *cobra.Command, args []string, o *deployOpts, file []byte) (*v1alpha1.ModelService, modelSource, error) {
	var (
		ms  v1alpha1.ModelService
		src modelSource
	)
	if o.file != "" {
		loaded, err := v1alpha1.Load(file)
		if err != nil {
			return nil, modelSource{}, failf(exitUsage, "%s", err)
		}
		ms = *loaded
		repo, err := platform.RepoFromSource(ms.Spec.Model.Source)
		if err != nil {
			return nil, modelSource{}, failf(exitUsage, "%s", err)
		}
		src = modelSource{repo: repo, rev: ms.Spec.Model.Revision}
	} else {
		// A fixed count and autoscaling disagree about the pods (v0.3, D4): a usage error, reported
		// before the SOURCE argument is checked (docs/design/cli.md, "The autoscaling flags").
		if anyChanged(cmd, scalingFlags...) && cmd.Flags().Changed("replicas") {
			return nil, modelSource{}, failf(exitUsage, "--replicas sets a fixed count; it cannot be combined with --min-replicas, --max-replicas, --idle-after or --warm-node")
		}
		if len(args) != 1 {
			return nil, modelSource{}, failf(exitUsage, "want a model source (hf://ORG/MODEL) or -f FILE")
		}
		parsed, err := parseModelSource(args[0])
		if err != nil {
			return nil, modelSource{}, err
		}
		if err := checkRevisionFlag(parsed, cmd.Flags().Changed("revision")); err != nil {
			return nil, modelSource{}, err
		}
		src = parsed
		if src.rev == "" {
			src.rev = o.revision
		}
		ms.Name = o.name
		if ms.Name == "" {
			ms.Name = derivedName(src.repo)
		}
		ms.Spec.Model.Source = "hf://" + src.repo
		ms.Spec.Model.Revision = src.rev
		if o.served != "" {
			ms.Spec.ServedModelName = o.served
		}
		ms.Spec.Model.Task = v1alpha1.ModelTask(o.task)
		ms.Spec.Accelerator.Type = o.gpu
		ms.Spec.Accelerator.Count = int32(o.gpus)
		ms.Spec.Accelerator.Spot = &o.spot
		ms.Spec.Engine.MaxModelLen = int32(o.maxModelLen)
		ms.Spec.Engine.GPUMemoryPercent = int32(o.gpuMemPct)
		if anyChanged(cmd, scalingFlags...) {
			// Any of the four sets spec.autoscaling, with only the fields whose flags were given;
			// Default and Validate do the rest. spec.replicas stays unset then, so the CRD's
			// default of 1 shows — and is ignored.
			a := &v1alpha1.AutoscalingSpec{}
			if cmd.Flags().Changed("min-replicas") {
				a.MinReplicas = &o.minReplicas
			}
			if cmd.Flags().Changed("max-replicas") {
				a.MaxReplicas = o.maxReplicas
			}
			if cmd.Flags().Changed("idle-after") {
				a.IdleAfter = o.idleAfter // as typed; Validate checks it
			}
			if cmd.Flags().Changed("warm-node") {
				a.WarmNode = o.warmNode // v0.4, D6; Validate refuses it without a minimum of 0
			}
			ms.Spec.Autoscaling = a
		} else {
			ms.Spec.Replicas = &o.replicas
		}
		if cmd.Flags().Changed("snapshots") {
			// v0.4 (P06 K35): set only when the flag is given; unset, the platform's default applies.
			// Validate refuses true on more than one GPU, and the plan's refusal runs after planning.
			ms.Spec.Snapshots = &o.snapshots
		}
		if anyChanged(cmd, loraFlags...) && loraRequested(cmd, o.lora) {
			// v0.6 (D-119): set only when the flag is given; Default fills the rest and Validate
			// checks them all, so plan's two usage errors aren't deploy's. Deploying again without
			// them turns LoRA off, as every deploy applies the full spec.
			l := &v1alpha1.LoRASpec{}
			if cmd.Flags().Changed("max-loras") {
				l.MaxLoras = o.maxLoras
			}
			if cmd.Flags().Changed("max-lora-rank") {
				l.MaxLoraRank = o.maxLoraRank
			}
			if cmd.Flags().Changed("max-cpu-loras") {
				l.MaxCPULoras = o.maxCPULoras
			}
			ms.Spec.LoRA = l
		}
	}
	v1alpha1.Default(&ms)
	if errs := v1alpha1.Validate(&ms); len(errs) > 0 {
		lines := make([]string, len(errs))
		for i, e := range errs {
			lines[i] = "invalid spec: " + e.Error()
		}
		return nil, modelSource{}, failLines(exitUsage, lines...)
	}
	return &ms, src, nil
}

// anyChanged reports whether any named flag was set on the command line.
func anyChanged(cmd *cobra.Command, names ...string) bool {
	for _, n := range names {
		if cmd.Flags().Changed(n) {
			return true
		}
	}
	return false
}

// restartsModel says whether deploy's annotations must start a new attempt (bump restarted-at)
// whatever the spec: a stopped model does since v0.2 (D14), and since v0.3 (D17) so do a sleeping
// model and one that is going to sleep (docs/design/cli.md, "Deploying a model that sleeps").
func restartsModel(st v1alpha1.ModelServiceStatus) bool {
	return st.Phase == v1alpha1.PhaseFailed || st.Phase == v1alpha1.PhaseIdle ||
		(st.Phase == v1alpha1.PhaseReady && st.Reason == v1alpha1.ReasonGoingIdle)
}

// runDeploy walks deploy's order: spec, platform settings, plan, the quota preflight, then —
// unless --dry-run — the spec and its annotations to the cluster, and the operator's status from
// there on (docs/design/cli.md).
func runDeploy(cmd *cobra.Command, args []string, d deps, o *deployOpts) error {
	ctx := cmd.Context()
	start := d.Now()

	// -f FILE takes either kind (v0.6): the file's kind chooses the path. -f combines with neither
	// SOURCE nor a spec flag, whichever kind the file holds, and the file is read once here — it may
	// be a pipe (`-f <(envsubst < m.yaml)`, `-f /dev/stdin`) that can be read only once.
	var file []byte
	if o.file != "" {
		if len(args) > 0 || anyChanged(cmd, specFlags...) {
			return failf(exitUsage, "-f FILE cannot be combined with SOURCE or spec flags")
		}
		b, err := os.ReadFile(o.file)
		if err != nil {
			return failf(exitUsage, "%s", err)
		}
		kind, err := v1alpha1.FileKind(b)
		if err != nil {
			return failf(exitUsage, "%s", err)
		}
		if kind == v1alpha1.AdapterKind {
			a, err := v1alpha1.LoadAdapter(b)
			if err != nil {
				return failf(exitUsage, "%s", err)
			}
			return runAdapterDeploy(ctx, d, o, a, start)
		}
		file = b
	}

	// SOURCE with --base deploys an adapter (v0.6, docs/design/cli.md, "Deploying an adapter"): a
	// model's flag is refused first, naming the first of them in the order of the flag tables.
	if o.base != "" {
		if err := deployAdapterFlag(cmd); err != nil {
			return err
		}
		if len(args) != 1 {
			return failf(exitUsage, "want a model source (hf://ORG/MODEL) or -f FILE")
		}
		parsed, err := parseModelSource(args[0])
		if err != nil {
			return err
		}
		if err := checkRevisionFlag(parsed, cmd.Flags().Changed("revision")); err != nil {
			return err
		}
		if parsed.rev == "" {
			parsed.rev = o.revision
		}
		a := &v1alpha1.Adapter{Spec: v1alpha1.AdapterSpec{
			Source:            "hf://" + parsed.repo,
			Revision:          parsed.rev,
			Base:              o.base,
			AllowBaseMismatch: o.mismatch,
		}}
		a.Name = o.name
		if a.Name == "" {
			a.Name = derivedName(parsed.repo)
		}
		if o.served != "" {
			a.Spec.ServedModelName = o.served
		}
		return runAdapterDeploy(ctx, d, o, a, start)
	}
	// --allow-base-mismatch is for an adapter (v0.6); without --base there is none to allow.
	if cmd.Flags().Changed("allow-base-mismatch") {
		return failf(exitUsage, "--allow-base-mismatch is for a LoRA adapter; give its base with --base")
	}

	ms, src, err := buildSpec(cmd, args, o, file)
	if err != nil {
		return err
	}

	kc, err := clusterClient(d, 0, nil)
	if err != nil {
		return err
	}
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

	m, res, ref, err := planRevision(ctx, d, src, modelservice.RequestFor(ms, d.Getenv("HF_TOKEN") != ""))
	if err != nil {
		return err
	}
	if ref != nil {
		return ref.error(src.repo)
	}
	if nd := modelservice.NotDeployable(res); nd != nil {
		return refusal{code: nd.Code, message: nd.Message}.error(src.repo)
	}
	if sr := modelservice.SnapshotsRefusal(ms, res); sr != nil { // v0.4 (P06 K35)
		return refusal{code: sr.Code, message: sr.Message}.error(src.repo)
	}
	fmt.Fprintf(d.Stdout, "Planned: %dx %s, tensor-parallel %d, context %d (%s @ %s)\n",
		res.GPUCount, res.GPUType, res.TensorParallelSize, res.MaxModelLen, src.repo, shortSHA(m.Revision))

	// The quota preflight (D3): before anything is created, the GPUs this deploy needs count
	// against the platform's own project and region — never gcloud's config, so it runs one
	// `gcloud compute regions describe` and no `gcloud config`. A limit of 0 refuses the deploy
	// (exit 3); too little room, or no answer, only warns; --dry-run skips the check entirely.
	if !o.dryRun {
		cat, _, err := loadCatalog()
		if err != nil {
			return err
		}
		capacity := quota.CapacityOf(*ms.Spec.Accelerator.Spot)
		check := quotaCheck(ctx, d, quota.Request{
			Project:  plat.Project,
			Region:   plat.Region,
			Capacity: capacity,
			Metric:   quota.MetricFor(cat, res.GPUType, capacity),
			Standard: quota.MetricFor(cat, res.GPUType, quota.OnDemand),
			// The GPUs this deploy may need: the profile's count times the most pods the model can
			// have — spec.replicas for a fixed count, spec.autoscaling.maxReplicas for one that
			// scales (v1alpha1.Ceiling; docs/design/cli.md, "Quota preflight").
			Need: int64(res.GPUCount) * int64(v1alpha1.Ceiling(ms)),
		})
		if msg := check.RefusalMessage(); msg != "" {
			return refusal{code: quota.RefusalCode, message: msg}.error(src.repo)
		}
		if w := check.Warning(); w != "" {
			fmt.Fprintln(d.Stdout, w)
		}
	}

	in := render.Input{
		Service:           ms,
		Repo:              src.repo,
		Revision:          m.Revision,
		Profile:           res,
		Platform:          plat,
		FetchScratchBytes: hf.FetchScratchBytes(m),
		FetchExtraFiles:   hf.FetchExtraFiles(m),
		Version:           d.Version,
		Launcher:          d.Launcher,
	}
	if o.dryRun {
		rec, err := render.Record(in)
		if err != nil {
			return failf(exitUnexpected, "%s", err)
		}
		// The annotation deploy would set (D14): the start timeout.
		rec.Annotations = map[string]string{v1alpha1.AnnotationStartTimeout: o.timeout.String()}
		job, err := render.FetchJob(in)
		if err != nil {
			return failf(exitUnexpected, "%s", err)
		}
		// A model with snapshots on prints its PodSnapshotPolicy after the fetch Job, before the
		// Deployment (v0.4; docs/design/cli.md, --dry-run).
		pol, err := render.SnapshotPolicy(in, dryRunOwner(ms.Name))
		if err != nil {
			return failf(exitUnexpected, "%s", err)
		}
		dep, svc, pm, err := render.Serving(in, dryRunOwner(ms.Name))
		if err != nil {
			return failf(exitUnexpected, "%s", err)
		}
		// A model that scales out prints what scales it after the PodMonitoring, before the gateway
		// objects (v0.3; docs/design/cli.md, --dry-run).
		as, err := render.Autoscaling(in, dryRunOwner(ms.Name))
		if err != nil {
			return failf(exitUnexpected, "%s", err)
		}
		gw, err := render.ModelGateway(in, dryRunOwner(ms.Name))
		if err != nil {
			return failf(exitUnexpected, "%s", err)
		}
		objs := []runtime.Object{rec, job}
		if pol != nil {
			objs = append(objs, pol)
		}
		if ms.Spec.LoRA != nil {
			// v0.6: a LoRA base's two ConfigMaps, as with no adapter (docs/design/cli.md, --dry-run).
			list, routes := render.AdapterConfigMaps(ms.Name, ms.Spec.ServedModelName, nil, nil, dryRunOwner(ms.Name))
			objs = append(objs, list, routes)
		}
		objs = append(objs, dep, svc, pm)
		for _, a := range as {
			objs = append(objs, a)
		}
		for _, g := range gw {
			objs = append(objs, g)
		}
		return printYAMLDocs(d.Stdout, objs)
	}

	// The operator does the work from here (D13). From v0.5 (P07 T10) the spec and the annotations
	// go in one server-side apply, so no pass of the operator sees half a deploy — a pass between
	// the two writes would take the spec's apply for its attempt and start twice. The record is
	// read first, for the restarted-at the record has: server-side apply removes an annotation it
	// owned and the apply leaves out, and a removed restarted-at is a new attempt. A read that
	// fails ends the deploy before anything is written. A model whose record exists with phase
	// Failed restarts: its restarted-at is set even though the spec is unchanged. Since v0.3 (D17)
	// so do a sleeping model and one that is going to sleep: deploy means "make it serve" (docs/
	// design/cli.md, "Applying"). Deploy identifies its attempt by the record's generation and the
	// restarted-at value it ended up with (D14) — so a status of an older attempt is never read as
	// this one's.
	existing, err := kc.Get(ctx, ms.Name)
	if err != nil && !errors.Is(err, kube.ErrNotFound) {
		return failf(exitUnexpected, "%s", err)
	}
	applied := ms.DeepCopy() // the caller's object keeps the spec as it built it
	ann := map[string]string{}
	for k, v := range applied.Annotations {
		ann[k] = v // a file's own annotations go with it
	}
	ann[v1alpha1.AnnotationStartTimeout] = o.timeout.String()
	before := ""
	if existing != nil {
		before = existing.Annotations[v1alpha1.AnnotationRestartedAt]
	}
	switch {
	case existing != nil && restartsModel(existing.Status):
		ann[v1alpha1.AnnotationRestartedAt] = d.Now().UTC().Format(time.RFC3339)
	case before != "":
		ann[v1alpha1.AnnotationRestartedAt] = before // the record's own, sent back unchanged
	}
	if ann[v1alpha1.AnnotationRestartedAt] == "" {
		delete(ann, v1alpha1.AnnotationRestartedAt) // the record and the file have none: none is sent
	}
	applied.Annotations = ann
	if _, err := kc.ApplyRecord(ctx, applied); err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	rec, err := kc.Get(ctx, ms.Name)
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	stageLine(d.Stdout, start, d, "record", "applied podserve/"+ms.Name)

	cur, err := waitForAttempt(ctx, kc, d, ms.Name, rec.Generation, rec.Annotations[v1alpha1.AnnotationRestartedAt])
	if err != nil {
		return err
	}
	return follow(ctx, kc, d, o, start, ms, src, m, res, plat, cur)
}

// modelReadErr maps an error of one of the follow's three reads of the model: a model deleted under
// a running deploy (P04 D6) — by `podserve delete` in another shell, for one — exits 4 and says so
// instead of reading as a bug; any other error of those reads stays exit 1 (docs/design/cli.md,
// "deploy as a client").
func modelReadErr(name string, err error) error {
	if errors.Is(err, kube.ErrNotFound) {
		return failf(exitNotFound, "no model named %s: it was deleted while deploy followed it", name)
	}
	return failf(exitUnexpected, "%s", err)
}

// waitForAttempt reads every 2 s until the operator takes this deploy's attempt: a status.attempt
// with its generation and restarted-at value (v0.2, D13, D14). After 60 seconds without one, no
// operator answered and deploy exits 8.
func waitForAttempt(ctx context.Context, kc *kube.Client, d deps, name string, gen int64, restartedAt string,
) (*v1alpha1.ModelService, error) {
	waitStart := d.Now()
	for {
		d.Sleep(attemptPoll)
		cur, err := kc.Get(ctx, name)
		if err != nil {
			return nil, modelReadErr(name, err)
		}
		if a := cur.Status.Attempt; a != nil && a.Generation == gen && a.RestartedAt == restartedAt {
			return cur, nil
		}
		if d.Now().Sub(waitStart) >= attemptLimit {
			return nil, failf(exitNoOperator,
				"no operator answered: %s has no attempt for generation %d after 60s; check the operator with: kubectl -n podserve get deploy podserve-operator",
				name, gen)
		}
	}
}

// follow prints one status read after another, 5 s apart, until the attempt is ready or failed:
// a stage line each time the stage changes, the fetch's outcome, a reason line each time the
// reason changes (docs/design/cli.md, "Steps", "Waiting reasons"), the endpoint lines or the
// failure block at the end, and exit 8 when the status stops changing. The first status is the
// one that showed deploy its attempt; the texts use what deploy planned locally, so they are
// exactly v0.1's.
func follow(ctx context.Context, kc *kube.Client, d deps, o *deployOpts, start time.Time,
	ms *v1alpha1.ModelService, src modelSource, m profile.Model, res profile.Result, plat platform.Platform,
	cur *v1alpha1.ModelService,
) error {
	f := &follower{
		ctx: ctx, kc: kc, d: d, start: start,
		name:   ms.Name,
		served: ms.Spec.ServedModelName,
		repo:   src.repo,
		sha:    m.Revision,
		bucket: plat.Bucket,
		res:    res,
		spot:   ms.Spec.Accelerator.Spot == nil || *ms.Spec.Accelerator.Spot,
		secret: plat.HFTokenSecret,
		stall:  o.timeout + stallMargin,
	}
	for {
		done, err := f.step(cur)
		if done || err != nil {
			return err
		}
		d.Sleep(followPoll)
		if cur, err = kc.Get(ctx, ms.Name); err != nil {
			return modelReadErr(ms.Name, err)
		}
	}
}

// follower carries what deploy's lines are printed from: the plan it made locally, and what it has
// printed so far.
type follower struct {
	ctx   context.Context
	kc    *kube.Client
	d     deps
	start time.Time

	name   string // the ModelService's name
	served string // spec.servedModelName
	repo   string // ORG/MODEL
	sha    string // the locally planned revision
	bucket string // the platform's bucket
	res    profile.Result
	spot   bool
	secret string // the platform's HF token secret, for the gated-model hint
	stall  time.Duration

	lastStage  v1alpha1.Stage // the stage last printed
	lastReason string         // the reason and message last printed, with a separator
	fetchLine  bool           // the fetch stage's caching line printed (once only)
	fetchDone  bool           // the second fetch line printed
	lastJSON   string         // the status as it was last read, for the stall check
	lastChange time.Time      // when it last changed
}

// step prints what one read of the status says, and reports whether the attempt is over.
func (f *follower) step(cur *v1alpha1.ModelService) (bool, error) {
	st := cur.Status

	// The first read of an attempt that is already at stage fetch with the fetch final (T16b's
	// edge): the stage's own line prints first, before the outcome's — the opposite of every later
	// read, where the outcome's line comes before the next stage's (docs/design/cli.md, "Steps").
	if f.lastStage == "" && st.Stage == v1alpha1.StageFetch && st.Phase != v1alpha1.PhaseFailed &&
		st.Fetch != nil && fetchOutcomeText(st.Fetch.Outcome) != "" {
		f.lastStage = st.Stage
		f.lastReason = ""
		f.fetchLine = true
		f.line(string(st.Stage), f.stageText(st.Stage))
	}

	// The second fetch line, once: the weights were copied, or were already in GCS. The operator
	// writes the outcome and the next stage together, so this prints before that read's stage line
	// (docs/design/cli.md, "Steps"; found in T19) — except on the first read of an attempt that is
	// already Ready: only its ready line and the endpoint lines print, no fetch line.
	if !f.fetchDone && st.Fetch != nil && !(f.lastStage == "" && st.Phase == v1alpha1.PhaseReady) {
		if text := fetchOutcomeText(st.Fetch.Outcome); text != "" {
			f.fetchDone = true
			f.line(string(v1alpha1.StageFetch), text)
		}
	}

	// A stage line: each time the stage changes, never on a failed attempt — its failure block is
	// the end of it, and its stage is the stop's, not a step of the attempt. Printing one resets
	// the reason, so the first reason of a stage prints even if it repeats the last one's.
	if st.Stage != "" && st.Stage != f.lastStage && st.Phase != v1alpha1.PhaseFailed && st.Stage != v1alpha1.StageStopped {
		f.lastStage = st.Stage
		f.lastReason = ""
		if st.Stage != v1alpha1.StageFetch || !f.fetchLine {
			f.line(string(st.Stage), f.stageText(st.Stage))
		}
		if st.Stage == v1alpha1.StageFetch {
			f.fetchLine = true
		}
	}

	// A reason line: each time the reason or its message changes, under the current stage, the
	// message cut to 200 characters (docs/design/cli.md, "Waiting reasons"). Not once the model is
	// Ready (v0.3): a reason the status still carries is a pod's above the floor, and deploy isn't
	// waiting for that one.
	if st.Reason != "" && st.Phase != v1alpha1.PhaseFailed && st.Phase != v1alpha1.PhaseReady {
		if key := string(st.Reason) + "\x00" + st.ReasonMessage; key != f.lastReason {
			f.lastReason = key
			f.line(string(st.Stage), string(st.Reason)+": "+cut(st.ReasonMessage))
		}
	}

	// Ready: the operator probed the model through the gateway and wrote its endpoint (D11).
	if st.Phase == v1alpha1.PhaseReady {
		fmt.Fprintf(f.d.Stdout, "Endpoint (in the VPC): %s (model %q)\n", st.Endpoint, f.served)
		fmt.Fprintln(f.d.Stdout, "Try it: podserve port-forward   then   curl localhost:8000/v1/models")
		return true, nil
	}

	// Failed: the operator wrote the failure first and stops the model after (D13), so a
	// StartFailed or a Timeout waits for the stop's outcome before its last line.
	if st.Phase == v1alpha1.PhaseFailed && st.Failure != nil {
		return true, f.failure(st.Failure, cur)
	}

	// A wake that ran out of time: the operator put the model back to Idle (v0.3, D17), and the
	// wait ends here, exit 5 (docs/design/cli.md, "Deploying a model that sleeps").
	if st.Phase == v1alpha1.PhaseIdle {
		msg := f.name + " went back to sleep: it was not ready in time"
		if st.Reason != "" {
			msg += fmt.Sprintf(" (%s: %s)", st.Reason, st.ReasonMessage)
		}
		return true, failf(exitTimeout, "%s; run podserve deploy again to start it", msg)
	}

	// A stall: a status that doesn't change for longer than an attempt may take means no operator
	// is answering (D13).
	if b, err := json.Marshal(st); err == nil {
		if string(b) != f.lastJSON {
			f.lastJSON, f.lastChange = string(b), f.d.Now()
		} else if f.d.Now().Sub(f.lastChange) >= f.stall {
			return true, failf(exitNoOperator,
				"no operator answered: %s's status hasn't changed for %s; check the operator with: kubectl -n podserve logs deploy/podserve-operator",
				f.name, f.stall)
		}
	}
	return false, nil
}

// fetchOutcomeText is the second fetch line's text: the weights were copied, or were already in
// GCS (docs/design/cli.md, "Steps"). "" for an outcome with no line — the Job still running, or
// failed (its failure block is the end of the attempt).
func fetchOutcomeText(outcome v1alpha1.FetchOutcome) string {
	switch outcome {
	case v1alpha1.FetchCopied:
		return "done"
	case v1alpha1.FetchCached, v1alpha1.FetchReused:
		return "cached"
	}
	return ""
}

// stageText is a stage line's text (docs/design/cli.md, "Steps"): v0.1's, plus route and snapshot. The fetch and
// node lines come from what deploy planned locally, not from the status.
func (f *follower) stageText(s v1alpha1.Stage) string {
	switch s {
	case v1alpha1.StageFetch:
		return fmt.Sprintf("caching %s@%s into gs://%s/%s...",
			f.repo, shortSHA(f.sha), f.bucket, platform.ModelPrefix(f.repo, f.sha))
	case v1alpha1.StageNode:
		mode := "spot"
		if !f.spot {
			mode = "on-demand"
		}
		return fmt.Sprintf("waiting for a GPU node (%dx %s, %s)", f.res.GPUCount, f.res.GPUType, mode)
	case v1alpha1.StageImage:
		return "pulling the vLLM image"
	case v1alpha1.StageLoading:
		return "loading weights and warming up"
	case v1alpha1.StageSnapshot:
		return "saving a Pod snapshot of the started model"
	case v1alpha1.StageRoute:
		return "waiting for the gateway to route " + f.served
	case v1alpha1.StageReady:
		return f.name + " is ready"
	}
	return string(s)
}

// line prints one stage line, with the time elapsed since deploy started.
func (f *follower) line(stage, text string) {
	stageLine(f.d.Stdout, f.start, f.d, stage, text)
}

// failure maps a failure of this attempt to its exit code and output (docs/design/cli.md, "When its
// attempt fails"): a fetch failure exits 6 (with the token hint when the model is gated and no
// token reached the platform's secret), a refusal 3, an invalid spec 2, a model that can't start 7,
// a timeout 5.
func (f *follower) failure(fl *v1alpha1.Failure, cur *v1alpha1.ModelService) error {
	switch fl.Kind {
	case v1alpha1.FailureFetchFailed:
		lines := []string{fl.Message}
		if strings.HasSuffix(fl.Message, ": "+string(profile.GatedNoToken)) {
			lines = append(lines, "add a token with: gcloud secrets versions add "+f.secret+" --data-file=-")
		}
		return failLines(exitFetchFailed, lines...)
	case v1alpha1.FailureRefused:
		return failf(exitRefused, "%s", fl.Message)
	case v1alpha1.FailureInvalid:
		return failf(exitUsage, "invalid spec: %s", fl.Message)
	case v1alpha1.FailureStartFailed, v1alpha1.FailureTimeout:
		stopErr, err := f.waitForStop(cur)
		if err != nil {
			return err
		}
		if fl.Kind == v1alpha1.FailureTimeout {
			return failLines(exitTimeout, f.name+" "+fl.Message,
				stoppedLine(f.name, stopErr, "see: podserve status "+f.name))
		}
		return f.startFailed(fl, stopErr)
	}
	return failf(exitUnexpected, "the operator reported an unknown failure kind %q", fl.Kind)
}

// waitForStop re-reads every 5 s for up to 30 s, until the model is stopped (the status's stage is
// stopped) or the operator reports why it couldn't stop it — the operator writes the failure first
// and stops the model after (D13). stopErr is that report as an error, nil when the model stopped.
func (f *follower) waitForStop(cur *v1alpha1.ModelService) (stopErr, err error) {
	deadline := f.d.Now().Add(stopLimit)
	for {
		if fl := cur.Status.Failure; fl != nil && fl.StopError != "" {
			return errors.New(fl.StopError), nil
		}
		if cur.Status.Stage == v1alpha1.StageStopped || !f.d.Now().Before(deadline) {
			return nil, nil
		}
		f.d.Sleep(stopPoll)
		if cur, err = f.kc.Get(f.ctx, f.name); err != nil {
			return nil, modelReadErr(f.name, err)
		}
	}
}

// startFailed reports a model that can't start, from the failure record the operator wrote
// (docs/design/cli.md, "When its attempt fails"): the reason, its last run and log when there are
// any, then the stopped line. The lines print here rather than through failLines because only the
// first and last of them carry the "podserve: " prefix; the ones in between are indented.
func (f *follower) startFailed(fl *v1alpha1.Failure, stopErr error) error {
	fmt.Fprintf(f.d.Stderr, "podserve: %s failed to start: %s\n", f.name, fl.Message)
	if fl.LastExitCode != nil {
		fmt.Fprintf(f.d.Stderr, "  last run: exit code %d (%s)\n", *fl.LastExitCode, fl.LastTerminationReason)
	}
	switch {
	case len(fl.LogTail) > 0:
		fmt.Fprint(f.d.Stderr, "  last lines of the vllm container's log:\n")
		for _, l := range fl.LogTail {
			fmt.Fprintf(f.d.Stderr, "    %s\n", l)
		}
	case fl.LogError != "":
		fmt.Fprintf(f.d.Stderr, "  vllm container's log unavailable: %s\n", fl.LogError)
	}
	fmt.Fprintf(f.d.Stderr, "podserve: %s\n", stoppedLine(f.name, stopErr,
		"fix it and run podserve deploy again, or podserve delete "+f.name))
	return &exitError{code: exitFailedToStart}
}

// stoppedLine is the last line of a failed or timed-out deploy: the model was stopped so its GPU is
// released (D-027), or, when the stop itself failed, how to finish the job instead. `then` says what
// the user does next, which differs between a failure and a timeout.
func stoppedLine(name string, stopErr error, then string) string {
	if stopErr != nil {
		return fmt.Sprintf("could not stop %s: %s; run podserve delete %s", name, stopErr, name)
	}
	return fmt.Sprintf("stopped %s (replicas 0) so its GPU is released; %s", name, then)
}
