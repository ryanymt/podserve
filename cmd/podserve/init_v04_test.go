package main

// Parked spine test (P06 T2) for T10: `git mv` it to cmd/podserve/init_v04_test.go, unchanged. init reads v0.4's
// Terraform outputs (docs/design/cli.md, init; platform.md "Terraform outputs", "The levers") and writes them into
// the platform ConfigMap through platform.Platform, so a lever that is off has no key.

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
)

// initWithOutputs runs init with both images given, after changing the outputs file: set replaces values, drop
// removes outputs.
func initWithOutputs(t *testing.T, set map[string]string, drop ...string) (*env, int) {
	t.Helper()
	e := newEnv(t, true)
	initDir(t, true)
	b, err := os.ReadFile("terraform-output.json")
	if err != nil {
		t.Fatal(err)
	}
	var outputs map[string]map[string]any
	if err := json.Unmarshal(b, &outputs); err != nil {
		t.Fatal(err)
	}
	for k, v := range set {
		outputs[k] = map[string]any{"sensitive": false, "type": "string", "value": v}
	}
	for _, k := range drop {
		delete(outputs, k)
	}
	b, _ = json.Marshal(outputs)
	if err := os.WriteFile("terraform-output.json", b, 0o644); err != nil {
		t.Fatal(err)
	}
	return e, e.run("init", "--config", "terraform-output.json",
		"--fetch-image", imagesRepo+"/fetch@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		"--operator-image", imagesRepo+"/operator@sha256:3333333333333333333333333333333333333333333333333333333333333333")
}

func configMapData(t *testing.T, e *env) map[string]string {
	t.Helper()
	cm, err := e.cluster.Get(kube.ConfigMaps, "podserve", "podserve-platform")
	if err != nil {
		t.Fatal(err)
	}
	data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
	return data
}

func TestInitWritesTheLevers(t *testing.T) {
	e, code := initWithOutputs(t, nil)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	data := configMapData(t, e)
	for k, want := range map[string]string{
		"cacheBucket": "podserve-cache-1c7cd944c28c", "compileCache": "true", "streamerConcurrency": "16",
		"cudaGraphSizes": "1 2 4 8 16 32 48 64 96 128 192 256 384 512", "readAhead": "true", "operatorZone": "us-central1-a",
	} {
		if data[k] != want {
			t.Errorf("ConfigMap %s = %q, want %q", k, data[k], want)
		}
	}
	// The operator's Deployment prefers the zone.
	dep, err := e.cluster.Get(kube.Deployments, "podserve", "podserve-operator")
	if err != nil {
		t.Fatal(err)
	}
	zones, _, _ := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "affinity", "nodeAffinity",
		"preferredDuringSchedulingIgnoredDuringExecution")
	if b, _ := json.Marshal(zones); !strings.Contains(string(b), `"values":["us-central1-a"]`) {
		t.Errorf("the operator's zone preference: %s", b)
	}
}

func TestInitLeversOff(t *testing.T) {
	e, code := initWithOutputs(t, map[string]string{"compile_cache": "false", "streamer_concurrency": "0",
		"cuda_graph_sizes": "", "read_ahead": "false"})
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	data := configMapData(t, e)
	var got []string
	for _, k := range []string{"compileCache", "streamerConcurrency", "cudaGraphSizes", "readAhead"} {
		if _, ok := data[k]; ok {
			got = append(got, k)
		}
	}
	if len(got) != 0 || data["cacheBucket"] != "podserve-cache-1c7cd944c28c" {
		t.Errorf("levers off: keys %v present, cacheBucket %q; want none, and the bucket", got, data["cacheBucket"])
	}
}

func TestInitNeedsV04sOutputs(t *testing.T) {
	for _, name := range []string{"cache_bucket", "compile_cache", "streamer_concurrency", "cuda_graph_sizes", "read_ahead", "operator_zone"} {
		t.Run(name, func(t *testing.T) {
			e, code := initWithOutputs(t, nil, name)
			want := "podserve: terraform-output.json has no output \"" + name + "\"\n"
			if code != 2 || e.stderr.String() != want {
				t.Errorf("without %s: exit %d, stderr %q; want 2, %q", name, code, e.stderr.String(), want)
			}
		})
	}
}

func TestInitRefusesALeverThatDoesntParse(t *testing.T) {
	e, code := initWithOutputs(t, map[string]string{"streamer_concurrency": "many"})
	want := "podserve: terraform-output.json: streamerConcurrency is \"many\", want a whole number from 0 to 256\n"
	if code != 2 || e.stderr.String() != want {
		t.Errorf("exit %d, stderr %q; want 2, %q", code, e.stderr.String(), want)
	}
	if _, err := e.cluster.Get(kube.ConfigMaps, "podserve", "podserve-platform"); err == nil {
		t.Error("init wrote the ConfigMap anyway")
	}
}
