package main

// status.go is `podserve status NAME [-o text|json]` (docs/design/cli.md): one model's record,
// shown from the status the operator wrote — and nothing else. From v0.2 (D13) the operator
// classifies the pods, so status reads no pods and no events; a Failed model shows the failure
// message the operator stored.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
)

// statusJSON is `status -o json`'s document: one object, no key omitted (docs/design/cli.md).
type statusJSON struct {
	Name     string `json:"name"`
	Source   string `json:"source"`
	Revision string `json:"revision"`
	GPUType  string `json:"gpuType"`
	GPUCount int32  `json:"gpuCount"`
	Spot     bool   `json:"spot"`
	Phase    string `json:"phase"`
	Stage    string `json:"stage"`
	Reason   string `json:"reason"`
	Message  string `json:"message"`
	Endpoint string `json:"endpoint"`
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
			ms, err := kc.Get(ctx, name)
			if err != nil {
				return notFoundOrFail(name, err)
			}
			r := statusOf(ms)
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
	gpuType                string
	gpuCount               int32
	spot                   bool
	phase, endpoint        string
	failed                 bool   // phase Failed: the model is stopped, and the message is the stored one
	stage                  string // status.stage
	reason                 string // status.reason
	message                string // status.reasonMessage; a Failed model's status.message
}

// statusOf reads one model's record and its status as of now (docs/design/cli.md, "v0.2: from the
// status only"). A Failed model is stopped: its stage shows the stop when it has happened, and its
// reason line is the stored message.
func statusOf(ms *v1alpha1.ModelService) statusReport {
	r := statusReport{
		name:     ms.Name,
		source:   ms.Spec.Model.Source,
		revision: shortSHA(ms.Status.ResolvedRevision),
		phase:    string(ms.Status.Phase),
		endpoint: ms.Status.Endpoint,
		spot:     ms.Spec.Accelerator.Spot == nil || *ms.Spec.Accelerator.Spot, // nil is the spec default
		failed:   ms.Status.Phase == v1alpha1.PhaseFailed,
		stage:    string(ms.Status.Stage),
		reason:   ms.Status.Reason,
		message:  ms.Status.ReasonMessage,
	}
	if p := ms.Status.Profile; p != nil {
		r.hasProfile, r.gpuType, r.gpuCount = true, p.GPUType, p.GPUCount
	}
	if r.failed {
		r.message = ms.Status.Message
	}
	return r
}

// printStatusText writes the text document: label and value, the labels padded to 11 columns, a
// missing value as - (docs/design/cli.md).
func printStatusText(out io.Writer, r statusReport) {
	fmt.Fprintf(out, "%-11s%s\n", "Name:", orDash(r.name))
	fmt.Fprintf(out, "%-11s%s\n", "Model:", orDash(modelLine(r)))
	fmt.Fprintf(out, "%-11s%s\n", "GPU:", orDash(gpuLine(r)))
	fmt.Fprintf(out, "%-11s%s\n", "Phase:", orDash(r.phase))
	fmt.Fprintf(out, "%-11s%s\n", "Stage:", orDash(stageValue(r)))
	fmt.Fprintf(out, "%-11s%s\n", "Reason:", orDash(reasonValue(r)))
	fmt.Fprintf(out, "%-11s%s\n", "Endpoint:", orDash(r.endpoint))
}

// modelLine is the source, @, and the resolved revision's first 12 characters; the revision is left
// out when the record has none yet.
func modelLine(r statusReport) string {
	if r.revision == "" {
		return r.source
	}
	return r.source + " @ " + r.revision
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

// printStatusJSON writes one JSON object (docs/design/cli.md): the stage and reason as the status
// has them, and the message as the reason's — a Failed model's stored failure instead.
func printStatusJSON(out io.Writer, r statusReport) error {
	doc := statusJSON{
		Name:     r.name,
		Source:   r.source,
		Revision: r.revision,
		GPUType:  r.gpuType,
		GPUCount: r.gpuCount,
		Spot:     r.spot,
		Phase:    r.phase,
		Stage:    r.stage,
		Reason:   r.reason,
		Message:  r.message,
		Endpoint: r.endpoint,
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return failf(exitUnexpected, "%s", err)
	}
	fmt.Fprintln(out, string(b))
	return nil
}
