package main

// Parked spine test (P07 T2) for T12: `git mv` it to cmd/podserve/kinds_v05_test.go, unchanged. What the CLI shows
// of a model's kind (docs/design/cli.md; P07 D1, D9): `status` and `list` from the status the operator wrote, and
// `deploy --task`. `plan`'s text, JSON and refusals are the goldens in testdata/cli.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

func TestStatusShowsTheKindAndTheKVCache(t *testing.T) {
	profileOf := func(kind, quant, parser string, estimate int64) *v1alpha1.ProfileStatus {
		return &v1alpha1.ProfileStatus{Kind: kind, Quantization: quant, ToolCallParser: parser, GPUType: "nvidia-l4", GPUCount: 1, KVCacheBytes: estimate}
	}
	const est = 8807500224 // 8.2 GiB
	for _, c := range []struct {
		name          string
		profile       *v1alpha1.ProfileStatus
		kv            *v1alpha1.KVCacheStatus
		kind, kvCache string
	}{
		{"read", profileOf("text", "awq 4-bit", "hermes", est), &v1alpha1.KVCacheStatus{Tokens: 54384, Bytes: 8910274560},
			"text, awq 4-bit, tool calls hermes", "8.3 GiB, 54384 tokens (estimated 8.2 GiB)"},
		{"not read yet", profileOf("vision", "", "hermes", est), nil, "vision, tool calls hermes", "not read yet (estimated 8.2 GiB)"},
		{"quantised, no tool calls", profileOf("text", "gptq 4-bit", "", est), nil, "text, gptq 4-bit", "not read yet (estimated 8.2 GiB)"},
		{"an encoder, read", profileOf("embed", "", "", 0), &v1alpha1.KVCacheStatus{None: true}, "embed", "none"},
		{"an encoder, not read", profileOf("rerank", "", "", 0), nil, "rerank", "none"},
		{"v0.4's status", profileOf("", "", "", est), nil, "text", "not read yet (estimated 8.2 GiB)"},
		{"no profile", nil, nil, "-", "-"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, false)
			seedScaling(t, e, "m", nil, v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseReady, Stage: v1alpha1.StageReady,
				ResolvedRevision: sha8, Profile: c.profile, KVCache: c.kv})
			if code := e.run("status", "m"); code != 0 {
				t.Fatalf("exit %d\n%s", code, e.stderr.String())
			}
			gpu := "1x nvidia-l4, spot"
			if c.profile == nil {
				gpu = "-"
			}
			want := "Name:      m\nModel:     hf://Qwen/Qwen3-8B @ b968826d9c46\nKind:      " + c.kind + "\nGPU:       " + gpu +
				"\nKV cache:  " + c.kvCache + "\nPhase:     Ready\n"
			if !strings.HasPrefix(e.stdout.String(), want) {
				t.Errorf("status\n got:\n%s\nwant it to begin:\n%s", e.stdout.String(), want)
			}

			if code := e.run("status", "m", "-o", "json"); code != 0 {
				t.Fatalf("json: exit %d", code)
			}
			var got map[string]any
			if err := json.Unmarshal(e.stdout.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			doc := map[string]any{"kind": "", "quantization": "", "toolCallParser": "", "estimatedKVCacheBytes": 0.0, "kvCache": nil}
			if p := c.profile; p != nil {
				kind := p.Kind
				if kind == "" {
					kind = "text"
				}
				doc = map[string]any{"kind": kind, "quantization": p.Quantization, "toolCallParser": p.ToolCallParser,
					"estimatedKVCacheBytes": float64(p.KVCacheBytes), "kvCache": nil}
			}
			if c.kv != nil {
				b, _ := json.Marshal(c.kv)
				var kv any
				_ = json.Unmarshal(b, &kv)
				doc["kvCache"] = kv
			}
			for k, v := range doc {
				if g, ok := got[k]; !ok || !reflect.DeepEqual(g, v) {
					t.Errorf("json %s: %v (there: %v), want %v", k, g, ok, v)
				}
			}
		})
	}
}

func TestListShowsTheKind(t *testing.T) {
	e := newEnv(t, false)
	add := func(name string, p *v1alpha1.ProfileStatus) {
		seedScaling(t, e, name, nil, v1alpha1.ModelServiceStatus{Phase: v1alpha1.PhaseReady, Stage: v1alpha1.StageReady,
			ResolvedRevision: sha8, Profile: p, Replicas: 1, ReadyReplicas: 1})
	}
	add("a", &v1alpha1.ProfileStatus{Kind: "vision", ToolCallParser: "hermes", GPUType: "nvidia-l4", GPUCount: 1})
	add("b", &v1alpha1.ProfileStatus{Kind: "rerank", GPUType: "nvidia-l4", GPUCount: 1})
	add("c", nil)
	if code := e.run("list"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := "NAME  MODEL               KIND    REVISION      GPU           REPLICAS  PHASE  ENDPOINT\n" +
		"a     hf://Qwen/Qwen3-8B  vision  b968826d9c46  1x nvidia-l4  1/1       Ready  -\n" +
		"b     hf://Qwen/Qwen3-8B  rerank  b968826d9c46  1x nvidia-l4  1/1       Ready  -\n" +
		"c     hf://Qwen/Qwen3-8B  -       b968826d9c46  -             1/1       Ready  -\n"
	if e.stdout.String() != want {
		t.Errorf("list\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
	}
	if code := e.run("list", "-o", "json"); code != 0 {
		t.Fatalf("json: exit %d", code)
	}
	var rows []map[string]any
	if err := json.Unmarshal(e.stdout.Bytes(), &rows); err != nil || len(rows) != 3 {
		t.Fatalf("json: %v, %d rows", err, len(rows))
	}
	for i, w := range [][3]string{{"vision", "", "hermes"}, {"rerank", "", ""}, {"", "", ""}} {
		if got := [3]string{rows[i]["kind"].(string), rows[i]["quantization"].(string), rows[i]["toolCallParser"].(string)}; got != w {
			t.Errorf("row %d: %v, want %v", i, got, w)
		}
	}
}

func TestDeployTask(t *testing.T) {
	// The task reaches the record, the plan and the pod.
	e := newEnv(t, false)
	if code := e.run("deploy", "hf://Qwen/Qwen3-Embedding-0.6B", "--task", "embed", "--dry-run"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	for _, want := range []string{"task: embed\n", "- --runner=pooling\n", "- --convert=embed\n", "- --kind=embed\n",
		"name: PODSERVE_EXTRA_FILES\n", `value: '["1_Pooling/config.json"]'`} {
		if !strings.Contains(e.stdout.String(), want) {
			t.Errorf("dry run lacks %q:\n%s", want, e.stdout.String())
		}
	}

	for _, c := range []struct {
		name   string
		args   []string
		exit   int
		stderr string
	}{
		{"a task that isn't one", []string{"deploy", "hf://Qwen/Qwen3-8B", "--task", "classify"}, 2, "podserve: invalid spec: spec.model.task: "},
		{"a task the model can't do", []string{"deploy", "hf://intfloat/e5-small-v2", "--task=rerank"}, 3,
			"podserve: cannot serve intfloat/e5-small-v2: spec.model.task is rerank, but podserve serves BertModel only as embed (TASK_MISMATCH)\n"},
		{"snapshots on another kind", []string{"deploy", "hf://intfloat/e5-small-v2", "--snapshots"}, 3,
			"podserve: cannot serve intfloat/e5-small-v2: spec.snapshots: podserve snapshots text-generation models only, and this one is served as embed (SNAPSHOTS_TEXT_ONLY)\n"},
	} {
		e := newEnv(t, false)
		if code := e.run(c.args...); code != c.exit || !strings.HasPrefix(e.stderr.String(), c.stderr) {
			t.Errorf("%s: exit %d, stderr %q; want %d, %q", c.name, code, e.stderr.String(), c.exit, c.stderr)
		}
		for _, a := range e.cluster.Actions() {
			if v := a.GetVerb(); v != "get" && v != "list" {
				t.Errorf("%s: wrote to the cluster: %s %s", c.name, v, a.GetResource().Resource)
			}
		}
	}

	file := filepath.Join(t.TempDir(), "m.yaml")
	if err := os.WriteFile(file, []byte("apiVersion: podserve.dev/v1alpha1\nkind: ModelService\nmetadata: {name: m}\nspec:\n  model: {source: hf://Qwen/Qwen3-8B}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e = newEnv(t, false)
	if code := e.run("deploy", "-f", file, "--task", "embed"); code != 2 || !strings.Contains(e.stderr.String(), "-f FILE cannot be combined with SOURCE or spec flags") {
		t.Errorf("-f with --task: exit %d, stderr %q", code, e.stderr.String())
	}
}
