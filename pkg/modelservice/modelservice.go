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
	lora, err := LoRARules()
	if err != nil {
		return profile.Catalog{}, nil, err
	}
	archs, err := profile.LoadArchitectures(catalog.VLLMArchitectures, catalog.KindsYAML, lora)
	if err != nil {
		return profile.Catalog{}, nil, err
	}
	return cat, archs, nil
}

// LoRARules parses the embedded rules for LoRA adapters (v0.6), which profile.CheckAdapter takes.
func LoRARules() (profile.LoRARules, error) { return profile.LoadLoRARules(catalog.VLLMLoRA) }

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

// CheckAdapter reads one adapter revision and checks it against its base (v0.6, P08 D-117, D-118;
// pkg/modelservice/adapter.go): the reading `plan` and the operator's pass share, on top of
// profile.CheckAdapter's pure check, which answers against the embedded catalogue. ref is its
// *profile.Refusal; err is a Hub error (*RepoError, naming the repo it was about) or ErrNoBase.
// a is what was read, with Repo always set, so the caller can name the adapter beside a refusal.
func CheckAdapter(ctx context.Context, hub Hub, c AdapterCheck) (a profile.Adapter, res profile.AdapterResult, ref *Refusal, err error) {
	// 1. The Hub must read adapters too. Anything else is a bug in the caller, never an answer of
	// the Hub's.
	reader, ok := hub.(AdapterHub)
	if !ok {
		return a, res, nil, fmt.Errorf("the Hub %T does not read adapters: it is not an AdapterHub", hub)
	}
	// 2. The adapter, at the revision given, else main. Its Repo is always the caller's, so the
	// caller can name the adapter beside a refusal too.
	rev := revisionOrMain(c.Revision)
	a, err = reader.Adapter(ctx, c.Repo, rev)
	if a.Repo == "" {
		a.Repo = c.Repo
	}
	if err != nil {
		if ref = refusal(err); ref != nil {
			return a, res, ref, nil
		}
		return a, res, nil, &RepoError{Repo: c.Repo, Revision: rev, Err: err}
	}

	// 3. The base: the one asked for, else the repo the adapter names, both at the revision given or
	// main. An adapter with no config is refused before the base is read: the check's first two
	// checks never read it, so an empty base stands in.
	base := profile.Model{}
	if a.Config != nil {
		name, baseRev := c.Base, revisionOrMain(c.BaseRevision)
		if name == "" {
			if name = a.NamedBase(); name == "" {
				return a, res, nil, ErrNoBase
			}
		}
		// 4. The base. Its errors name it, since a check reads two repositories.
		if base, err = hub.Model(ctx, name, baseRev); err != nil {
			return a, res, nil, &RepoError{Repo: name, Revision: baseRev, Err: err}
		}
	}

	// 5. The check itself.
	_, archs, err := Catalog()
	if err != nil {
		return a, res, nil, err
	}
	rules, err := LoRARules()
	if err != nil {
		return a, res, nil, err
	}
	res, err = profile.CheckAdapter(a, base, c.Request, archs, rules)
	if err != nil {
		if ref = refusal(err); ref != nil {
			return a, res, ref, nil
		}
		return a, res, nil, err
	}
	return a, res, nil, nil
}

// refusal is a *profile.Refusal an error carries, as the caller's refusal, or nil for anything else.
func refusal(err error) *Refusal {
	var r *profile.Refusal
	if errors.As(err, &r) {
		return &Refusal{Code: string(r.Code), Message: r.Message}
	}
	return nil
}

// revisionOrMain is the revision to read: the one given, else main.
func revisionOrMain(s string) string {
	if s == "" {
		return "main"
	}
	return s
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
// no parser of its own), whether a Hub token is available, and the adapter slots spec.lora asks for
// (nil without it).
func RequestFor(ms *v1alpha1.ModelService, hasToken bool) profile.Request {
	req := profile.Request{
		GPUType:          ms.Spec.Accelerator.Type,
		GPUCount:         int(ms.Spec.Accelerator.Count),
		MaxModelLen:      int(ms.Spec.Engine.MaxModelLen),
		GPUMemoryPercent: int(ms.Spec.Engine.GPUMemoryPercent),
		HasToken:         hasToken,
		Task:             string(ms.Spec.Model.Task),
		NoToolParser:     v1alpha1.SetsToolCalling(ms),
	}
	if ms.Spec.LoRA != nil {
		req.LoRA = &profile.LoRALimits{MaxLoras: int(ms.Spec.LoRA.MaxLoras), MaxLoraRank: int(ms.Spec.LoRA.MaxLoraRank)}
	}
	return req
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
