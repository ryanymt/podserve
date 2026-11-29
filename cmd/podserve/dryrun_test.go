package main

// Parked spine test (P01 T2; moved out of cli_test.go and parked by P03 T1) for P03 T5: `git mv` it
// to cmd/podserve/dryrun_test.go, unchanged. `deploy --dry-run` prints the objects render produces,
// with a zero owner uid, and writes nothing. It reads testdata/render/qwen3-8b.golden.yaml, whose
// fetch Job now sets PODSERVE_VERSION to the CLI's version (the harness's "v0.1.0-test").

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestDeployDryRun(t *testing.T) {
	e := newEnv(t, false)
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--dry-run"); code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	if n := len(e.cluster.Actions()); n > 2 {
		for _, a := range e.cluster.Actions() {
			if v := a.GetVerb(); v != "get" && v != "list" {
				t.Errorf("dry run wrote to the cluster: %s %s", v, a.GetResource().Resource)
			}
		}
	}
	out := e.stdout.String()
	docsOut := strings.Split(out[strings.Index(out, "apiVersion:"):], "\n---\n")
	want, err := os.ReadFile(filepath.Join(testdataDir(t), "render", "qwen3-8b.golden.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	wantText := strings.ReplaceAll(string(want), "11111111-2222-3333-4444-555555555555", "00000000-0000-0000-0000-000000000000")
	docsWant := strings.Split(wantText, "\n---\n")
	if len(docsOut) != len(docsWant) {
		t.Fatalf("dry run printed %d documents, want %d:\n%s", len(docsOut), len(docsWant), out)
	}
	for i := range docsWant {
		g, w := pruned(t, docsOut[i]), pruned(t, docsWant[i])
		if !reflect.DeepEqual(g, w) {
			gy, _ := yaml.Marshal(g)
			wy, _ := yaml.Marshal(w)
			t.Errorf("document %d differs\n--- got:\n%s\n--- want:\n%s", i, gy, wy)
		}
	}
}

func pruned(t *testing.T, doc string) any {
	t.Helper()
	j, err := yaml.YAMLToJSON([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	var v any
	_ = json.Unmarshal(j, &v)
	return prune(v)
}

func prune(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, val := range x {
			if p := prune(val); p != nil {
				out[k] = p
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case []any:
		var out []any
		for _, val := range x {
			if p := prune(val); p != nil {
				out = append(out, p)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	case string:
		if x == "" {
			return nil
		}
	}
	return v
}
