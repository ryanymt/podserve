package modelservice_test

// Spine test (P08 T2) for T6: `git mv` it to pkg/modelservice/adapter_test.go, unchanged. CheckAdapter, which `plan`,
// `deploy` and the operator share: what it reads of the Hub, and what it answers (pkg/modelservice/adapter.go).

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/profile"
)

var errGone = errors.New("gone")

// loraHub answers from the recordings and keeps the reads. change edits the adapter it read.
type loraHub struct {
	reads  []string
	change func(*profile.Adapter)
	err    error // the adapter read's
}

func (h *loraHub) Model(_ context.Context, repo, rev string) (profile.Model, error) {
	h.reads = append(h.reads, "model "+repo+"@"+rev)
	f, err := hffixture.Load(repo)
	if err != nil {
		return profile.Model{}, errGone
	}
	return f.Model(false)
}

func (h *loraHub) Adapter(_ context.Context, repo, rev string) (profile.Adapter, error) {
	h.reads = append(h.reads, "adapter "+repo+"@"+rev)
	if h.err != nil {
		return profile.Adapter{}, h.err
	}
	f, err := hffixture.Load(repo)
	if err != nil {
		return profile.Adapter{}, errGone
	}
	a, err := f.Adapter(false)
	if h.change != nil {
		h.change(&a)
	}
	return a, err
}

type modelsOnly struct{ h *loraHub }

func (m modelsOnly) Model(ctx context.Context, repo, rev string) (profile.Model, error) {
	return m.h.Model(ctx, repo, rev)
}

func TestCheckAdapter(t *testing.T) {
	const (
		owl, qwen = "Sauers/Qwen3-8B-tawny-owl-128-neurons", "Qwen/Qwen3-8B"
		unsloth   = "unsloth/Meta-Llama-3.1-8B-Instruct"
	)
	nameless := func(a *profile.Adapter) { a.Config.BaseModel, a.CardBase = "/home/me/model", nil }
	for _, c := range []struct {
		name  string
		hub   loraHub
		check modelservice.AdapterCheck
		code  string // the refusal's
		repo  string // the RepoError's
		noB   bool   // ErrNoBase
		reads []string
	}{
		{name: "its own base", check: modelservice.AdapterCheck{Repo: owl}, reads: []string{"adapter " + owl + "@main", "model " + qwen + "@main"}},
		{name: "a base and revisions given", check: modelservice.AdapterCheck{Repo: owl, Revision: "v1", Base: qwen, BaseRevision: "abc"},
			reads: []string{"adapter " + owl + "@v1", "model " + qwen + "@abc"}},
		{name: "refused by the check", check: modelservice.AdapterCheck{Repo: owl, Base: unsloth}, code: "BASE_MISMATCH",
			reads: []string{"adapter " + owl + "@main", "model " + unsloth + "@main"}},
		{name: "the request reaches the check", check: modelservice.AdapterCheck{Repo: owl, Request: profile.AdapterRequest{MaxLoraRank: 16}},
			code: "ADAPTER_RANK_TOO_HIGH", reads: []string{"adapter " + owl + "@main", "model " + qwen + "@main"}},
		{name: "names no base", hub: loraHub{change: nameless}, check: modelservice.AdapterCheck{Repo: owl}, noB: true, reads: []string{"adapter " + owl + "@main"}},
		{name: "names no base, one given", hub: loraHub{change: nameless}, check: modelservice.AdapterCheck{Repo: owl, Base: qwen}, code: "BASE_MISMATCH",
			reads: []string{"adapter " + owl + "@main", "model " + qwen + "@main"}},
		{name: "not an adapter, no base", check: modelservice.AdapterCheck{Repo: qwen}, code: "NOT_AN_ADAPTER", reads: []string{"adapter " + qwen + "@main"}},
		{name: "an unreadable file", hub: loraHub{err: &profile.Refusal{Code: profile.InvalidAdapter, Message: "no"}}, check: modelservice.AdapterCheck{Repo: owl},
			code: "INVALID_ADAPTER", reads: []string{"adapter " + owl + "@main"}},
		{name: "no such adapter", check: modelservice.AdapterCheck{Repo: "a/b"}, repo: "a/b@main", reads: []string{"adapter a/b@main"}},
		{name: "no such base", check: modelservice.AdapterCheck{Repo: owl, Base: "a/b", BaseRevision: "x"}, repo: "a/b@x",
			reads: []string{"adapter " + owl + "@main", "model a/b@x"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			hub := c.hub
			a, res, ref, err := modelservice.CheckAdapter(context.Background(), &hub, c.check)
			if !reflect.DeepEqual(hub.reads, c.reads) {
				t.Errorf("reads %q, want %q", hub.reads, c.reads)
			}
			var re *modelservice.RepoError
			switch {
			case c.noB:
				if !errors.Is(err, modelservice.ErrNoBase) {
					t.Errorf("err %v, want ErrNoBase", err)
				}
			case c.repo != "":
				if !errors.As(err, &re) || re.Repo+"@"+re.Revision != c.repo || !errors.Is(err, errGone) {
					t.Errorf("err %#v, want a RepoError of %s", err, c.repo)
				}
			case err != nil:
				t.Fatal(err)
			case c.code != "":
				if ref == nil || ref.Code != c.code || ref.Message == "" {
					t.Errorf("refusal %+v, want %s", ref, c.code)
				}
			case ref != nil || res.Rank != 32 || res.Base != qwen:
				t.Errorf("result %+v, refusal %+v", res, ref)
			}
			if a.Repo != c.check.Repo {
				t.Errorf("the adapter's repo is %q, want %q", a.Repo, c.check.Repo)
			}
		})
	}
	if _, _, ref, err := modelservice.CheckAdapter(context.Background(), modelsOnly{&loraHub{}}, modelservice.AdapterCheck{Repo: owl}); err == nil || ref != nil {
		t.Errorf("a Hub that reads no adapters: refusal %v, err %v; want an error", ref, err)
	}
}

func TestRequestForCarriesLoRA(t *testing.T) {
	ms := &v1alpha1.ModelService{}
	if got := modelservice.RequestFor(ms, false).LoRA; got != nil {
		t.Errorf("Request.LoRA is %+v without spec.lora, want nil", got)
	}
	ms.Spec.LoRA = &v1alpha1.LoRASpec{MaxLoras: 2, MaxLoraRank: 64, MaxCPULoras: 8}
	if got := modelservice.RequestFor(ms, false).LoRA; got == nil || *got != (profile.LoRALimits{MaxLoras: 2, MaxLoraRank: 64}) {
		t.Errorf("Request.LoRA is %+v, want 2 slots of rank 64", got)
	}
}
