package main

// plan.go is `podserve plan SOURCE [flags]`: profile a model's GPU needs without touching a cluster
// (docs/design/cli.md). The text and JSON renderers are in output.go.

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
			m, res, ref, err := planRevision(cmd.Context(), d, src, profile.Request{
				Task:             task,
				GPUType:          gpu,
				GPUCount:         gpus,
				MaxModelLen:      maxModelLen,
				GPUMemoryPercent: gpuMemPct,
				HasToken:         d.Getenv("HF_TOKEN") != "",
			})
			if err != nil {
				return err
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
			req := quota.Request{
				Capacity: capacity,
				Metric:   quota.MetricFor(cat, res.GPUType, capacity),
				Standard: quota.MetricFor(cat, res.GPUType, quota.OnDemand),
				Need:     int64(res.GPUCount),
			}
			project, region, why := resolveQuotaPlace(cmd.Context(), d, project, region)
			req.Project, req.Region = project, region
			var check quota.Check
			if why != "" {
				check = req.NotChecked(why)
			} else {
				check = quotaCheck(cmd.Context(), d, req)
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
	return cmd
}
