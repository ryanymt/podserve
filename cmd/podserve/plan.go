package main

// plan.go is `podserve plan SOURCE [flags]`: profile a model's GPU needs without touching a cluster
// (docs/design/cli.md). The text and JSON renderers are in output.go; an adapter's own path is in
// adapter.go (v0.6).

import (
	"github.com/spf13/cobra"

	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/quota"
)

func planCmd(d deps) *cobra.Command {
	var (
		revision    string
		task        string
		gpu         string
		gpus        int
		maxModelLen int
		gpuMemPct   int
		spot        bool
		project     string
		region      string
		output      string
		lora        bool
		maxLoras    int
		maxLoraRank int
		base        string
		mismatch    bool
	)
	cmd := &cobra.Command{
		Use:   "plan SOURCE",
		Short: "Plan the GPU profile for a Hugging Face model",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkOutput(output); err != nil {
				return err
			}
			switch task {
			case profile.TaskAuto, profile.TaskGenerate, profile.TaskEmbed, profile.TaskRerank:
			default:
				return failf(exitUsage, "unknown task %s; want auto, generate, embed or rerank", task)
			}
			src, err := parseModelSource(args[0])
			if err != nil {
				return err
			}
			if err := checkRevisionFlag(src, cmd.Flags().Changed("revision")); err != nil {
				return err
			}
			if src.rev == "" {
				src.rev = revision
			}
			// LoRA's limits (v0.6): usage errors, checked first, whatever SOURCE is, before anything
			// else runs (docs/design/cli.md, "A base with LoRA").
			if maxLoras < 1 || maxLoras > 8 {
				return failf(exitUsage, "--max-loras must be between 1 and 8")
			}
			if !loraRanks[maxLoraRank] {
				return failf(exitUsage, "--max-lora-rank must be one of 8, 16, 32, 64, 128")
			}
			// --base (v0.6): SOURCE is read as an adapter, checked against this base. A model's flag
			// is refused here, before any Hub call (docs/design/cli.md, "An adapter").
			var baseSrc *modelSource
			if cmd.Flags().Changed("base") {
				parsed, err := parseModelSource(base)
				if err != nil {
					return err
				}
				baseSrc = &parsed
				if err := adapterModelFlag(cmd, src.repo); err != nil {
					return err
				}
			}
			if baseSrc != nil {
				return planAdapter(cmd.Context(), d, src, baseSrc, maxLoraRank, mismatch, output)
			}
			// The model's plan. LORA_ADAPTER (v0.6) says the repo is an adapter: plan never prints
			// it — the adapter path takes over, against the base the adapter names.
			req := profile.Request{
				Task:             task,
				GPUType:          gpu,
				GPUCount:         gpus,
				MaxModelLen:      maxModelLen,
				GPUMemoryPercent: gpuMemPct,
				HasToken:         d.Getenv("HF_TOKEN") != "",
			}
			if loraRequested(cmd, lora) {
				req.LoRA = &profile.LoRALimits{MaxLoras: maxLoras, MaxLoraRank: maxLoraRank}
			}
			m, res, ref, err := planRevision(cmd.Context(), d, src, req)
			if err != nil {
				return err
			}
			if ref != nil && ref.code == string(profile.LoRAAdapter) {
				if err := adapterModelFlag(cmd, src.repo); err != nil {
					return err
				}
				return planAdapter(cmd.Context(), d, src, nil, maxLoraRank, mismatch, output)
			}
			if ref != nil {
				if output == "json" {
					return printPlanJSON(d.Stdout, m, nil, ref, nil)
				}
				return ref.error(src.repo)
			}
			// The quota line (docs/design/cli.md, plan "Quota"): what the planned GPUs count
			// against. It never fails plan, and a refusal (above) runs no gcloud.
			cat, _, err := loadCatalog()
			if err != nil {
				return err
			}
			capacity := quota.CapacityOf(spot)
			qreq := quota.Request{
				Capacity: capacity,
				Metric:   quota.MetricFor(cat, res.GPUType, capacity),
				Standard: quota.MetricFor(cat, res.GPUType, quota.OnDemand),
				Need:     int64(res.GPUCount),
			}
			project, region, why := resolveQuotaPlace(cmd.Context(), d, project, region)
			qreq.Project, qreq.Region = project, region
			var check quota.Check
			if why != "" {
				check = qreq.NotChecked(why)
			} else {
				check = quotaCheck(cmd.Context(), d, qreq)
			}
			if output == "json" {
				return printPlanJSON(d.Stdout, m, &res, nil, &check)
			}
			printPlanText(d.Stdout, m, res, &check)
			return nil
		},
	}
	cmd.Flags().StringVar(&revision, "revision", "main", "model revision (branch, tag or commit SHA)")
	cmd.Flags().StringVar(&task, "task", "auto", "what the model is for: auto, generate, embed or rerank")
	cmd.Flags().StringVar(&gpu, "gpu", "auto", "GPU type from the catalogue, or auto")
	cmd.Flags().IntVar(&gpus, "gpus", 0, "number of GPUs per replica (0 = choose)")
	cmd.Flags().IntVar(&maxModelLen, "max-model-len", 0, "context length cap in tokens (0 = choose)")
	cmd.Flags().IntVar(&gpuMemPct, "gpu-memory-percent", profile.DefaultGPUMemoryPercent,
		"share of each GPU's memory vLLM may use")
	cmd.Flags().BoolVar(&spot, "spot", true, "which quota to show: spot (true) or on-demand (false)")
	cmd.Flags().StringVar(&project, "project", "", "project for the quota line (default: gcloud config)")
	cmd.Flags().StringVar(&region, "region", "", "region for the quota line (default: gcloud config)")
	cmd.Flags().StringVarP(&output, "output", "o", "text", "output format: text or json")
	// LoRA (v0.6): the model's, or an adapter's rank limit and base.
	cmd.Flags().BoolVar(&lora, "lora", false, "plan the model with LoRA on, for serving adapters (spec.lora)")
	cmd.Flags().IntVar(&maxLoras, "max-loras", 4, "how many adapters one batch may use (with --lora)")
	cmd.Flags().IntVar(&maxLoraRank, "max-lora-rank", 32, "the largest adapter rank (a model's limit; an adapter's base's)")
	cmd.Flags().StringVar(&base, "base", "", "plan SOURCE as a LoRA adapter on this model (hf://ORG/MODEL[@REV])")
	cmd.Flags().BoolVar(&mismatch, "allow-base-mismatch", false, "plan an adapter though it names another base model")
	return cmd
}

// planAdapterModelFlags are plan's flags a model may have and an adapter may not, in the order
// docs/design/cli.md names them ("A model's flag on an adapter"). --max-lora-rank is not one: an
// adapter's check takes it, for its base's limit.
var planAdapterModelFlags = []string{
	"task", "gpu", "gpus", "max-model-len", "gpu-memory-percent", "spot", "project", "region",
	"lora", "max-loras",
}

// adapterModelFlag is the usage error for a model's flag on an adapter: the first such flag given,
// in that order.
func adapterModelFlag(cmd *cobra.Command, repo string) error {
	for _, f := range planAdapterModelFlags {
		if cmd.Flags().Changed(f) {
			return failf(exitUsage, "%s is a LoRA adapter; --%s is for a model", repo, f)
		}
	}
	return nil
}
