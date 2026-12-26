// Package modelservice holds the planning and status code the CLI and the operator share (P03 T10,
// D8): plan one revision of a model against the embedded catalogue, refuse what podserve won't
// serve, and record the chosen profile the way the ModelService status keeps it. It was moved out of
// cmd/podserve (package main) so the operator can import it; the CLI's output and exit codes stay
// in cmd/podserve.
package modelservice

import (
	"context"
	"errors"
	"fmt"

	"github.com/ryanymt/podserve/catalog"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/profile"
)

// Hub resolves one revision of a model on the Hugging Face Hub. *hf.Client satisfies it.
type Hub interface {
	Model(ctx context.Context, repo, revision string) (profile.Model, error)
}

// NotDeployableCode is podserve's own refusal code for a profile whose GPU type it doesn't deploy.
const NotDeployableCode = "NOT_DEPLOYABLE"

// Refusal is why a model won't be served: a profile.Refusal from the settings engine, or
// NOT_DEPLOYABLE (docs/design/cli.md, Refusals).
type Refusal struct {
	Code    string
	Message string
}

// Line is the refusal as one line: `cannot serve <ORG/MODEL>: <MESSAGE> (<CODE>)`. The CLI prints it
// after "podserve: " and exits 3; the operator records it as a Refused failure (operator.md).
func (r Refusal) Line(repo string) string {
	return fmt.Sprintf("cannot serve %s: %s (%s)", repo, r.Message, r.Code)
}

// Catalog parses the embedded GPU catalogue and architecture lists. An error is a bug in the
// embedded files.
func Catalog() (profile.Catalog, profile.Architectures, error) {
	cat, err := profile.LoadCatalog(catalog.GPUsYAML)
	if err != nil {
		return profile.Catalog{}, nil, err
	}
	archs, err := profile.LoadArchitectures(catalog.VLLMArchitectures, catalog.KindsYAML)
	if err != nil {
		return profile.Catalog{}, nil, err
	}
	return cat, archs, nil
}

// Plan resolves revision on the Hub and plans a profile for it. A refusal by the settings engine
// comes back as ref, not as an error; the Hub's errors (hf.ErrNotFound, hf.ErrAccessDenied, others)
// come back unchanged as err, for the caller to map.
func Plan(ctx context.Context, hub Hub, repo, revision string, req profile.Request,
) (m profile.Model, res profile.Result, ref *Refusal, err error) {
	cat, archs, err := Catalog()
	if err != nil {
		return profile.Model{}, profile.Result{}, nil, err
	}
	m, err = hub.Model(ctx, repo, revision)
	if err != nil {
		return profile.Model{}, profile.Result{}, nil, err
	}
	res, err = profile.Plan(m, req, cat, archs)
	if err != nil {
		var r *profile.Refusal
		if !errors.As(err, &r) {
			return profile.Model{}, profile.Result{}, nil, err
		}
		return m, profile.Result{}, &Refusal{Code: string(r.Code), Message: r.Message}, nil
	}
	return m, res, nil, nil
}

// NotDeployable is the refusal for a profile podserve can't deploy (only nvidia-l4 in v0.1 and v0.2),
// or nil when it can.
func NotDeployable(res profile.Result) *Refusal {
	if res.Deployable {
		return nil
	}
	return &Refusal{
		Code:    NotDeployableCode,
		Message: fmt.Sprintf("it needs %dx %s, which podserve does not deploy (it deploys nvidia-l4 only)", res.GPUCount, res.GPUType),
	}
}

// SnapshotsTextOnlyCode is podserve's own refusal code for a model whose spec asks for Pod snapshots
// but which podserve doesn't serve as text generation (v0.5): GKE snapshots those only (docs/design/cli.md,
// "Refusals"). It is checked before the one-GPU refusal below.
const SnapshotsTextOnlyCode = "SNAPSHOTS_TEXT_ONLY"

// SnapshotsTextOnlyMessage is that refusal's message, with the kind the model is served as.
const SnapshotsTextOnlyMessage = "spec.snapshots: podserve snapshots text-generation models only, and this one is served as %s"

// SnapshotsOneGPUCode is podserve's own refusal code for a model whose spec sets spec.snapshots to true
// and whose plan puts it on more than one GPU (v0.4, P06 K35): GKE can't snapshot it.
const SnapshotsOneGPUCode = "SNAPSHOTS_NEED_ONE_GPU"

// SnapshotsRefusalMessage is that refusal's message, with the plan's GPU count.
const SnapshotsRefusalMessage = "spec.snapshots: GKE can't snapshot a model on more than one GPU, and the plan puts this one on %d"

// SnapshotsRefusal refuses a model whose spec sets spec.snapshots to true (v1alpha1.SnapshotsRequested)
// when the platform can't snapshot it: first when it isn't served as text generation (a kind of "" is
// text: v0.4's Results had none), then when the plan puts it on more than one GPU (res.GPUCount above 1,
// or tensor parallelism above 1). nil otherwise, and always nil when the spec leaves the field unset or
// false: the platform's default just doesn't apply to such a model (render.SnapshotsOn). Both deploy
// (exit 3, before anything is created) and the operator (a Refused failure, step 5) use it, after
// NotDeployable.
func SnapshotsRefusal(ms *v1alpha1.ModelService, res profile.Result) *Refusal {
	if !v1alpha1.SnapshotsRequested(ms) {
		return nil
	}
	if res.Kind != "" && res.Kind != profile.KindText {
		return &Refusal{Code: SnapshotsTextOnlyCode, Message: fmt.Sprintf(SnapshotsTextOnlyMessage, res.Kind)}
	}
	if res.GPUCount <= 1 && res.TensorParallelSize <= 1 {
		return nil
	}
	return &Refusal{Code: SnapshotsOneGPUCode, Message: fmt.Sprintf(SnapshotsRefusalMessage, res.GPUCount)}
}

// RequestFor is the settings engine's request for a defaulted ModelService: its accelerator and
// engine fields, the task it asks for, whether the spec sets tool calling itself (so podserve picks
// no parser of its own), and whether a Hub token is available.
func RequestFor(ms *v1alpha1.ModelService, hasToken bool) profile.Request {
	return profile.Request{
		GPUType:          ms.Spec.Accelerator.Type,
		GPUCount:         int(ms.Spec.Accelerator.Count),
		MaxModelLen:      int(ms.Spec.Engine.MaxModelLen),
		GPUMemoryPercent: int(ms.Spec.Engine.GPUMemoryPercent),
		HasToken:         hasToken,
		Task:             string(ms.Spec.Model.Task),
		NoToolParser:     v1alpha1.SetsToolCalling(ms),
	}
}

// ProfileStatus is a chosen profile as the ModelService status records it. A Result without a kind
// is a text model's.
func ProfileStatus(res profile.Result) *v1alpha1.ProfileStatus {
	kind := res.Kind
	if kind == "" {
		kind = profile.KindText
	}
	return &v1alpha1.ProfileStatus{
		GPUType:            res.GPUType,
		GPUCount:           int32(res.GPUCount),
		MachineType:        res.Shape.MachineType,
		TensorParallelSize: int32(res.TensorParallelSize),
		Dtype:              res.Dtype,
		MaxModelLen:        int32(res.MaxModelLen),
		GPUMemoryPercent:   int32(res.GPUMemoryPercent),
		WeightsBytes:       res.WeightsBytes,
		KVCacheBytes:       res.KVCacheBytes,
		KVBytesPerToken:    res.KVBytesPerToken,
		TokenCapacity:      res.TokenCapacity,
		Kind:               string(kind),
		Quantization:       res.Quantization,
		ToolCallParser:     res.ToolParser,
	}
}
