package kube_test

// The states recorded live on GKE Autopilot in P02 T0 (testdata/kube/failures/<state>/: kubectl's
// apps, pods and events lists, plus meta.json's time), loaded as a kube.Serving. Shared by the
// classifier tests; moved out of classify_test.go in P03 T10 when TestDiagnoseRecordedStates was
// parked for T11.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
)

const recordedDir = "../../testdata/kube/failures"

// The registry's own errors, recorded live; the cause comes at the end, so they are never cut.
const (
	pullNotFound = "Failed to pull image \"us-central1-docker.pkg.dev/my-project/podserve-dockerhub/vllm/vllm-openai@sha256:0000000000000000000000000000000000000000000000000000000000000001\": rpc error: code = NotFound desc = failed to pull and unpack image \"us-central1-docker.pkg.dev/my-project/podserve-dockerhub/vllm/vllm-openai@sha256:0000000000000000000000000000000000000000000000000000000000000001\": failed to resolve reference \"us-central1-docker.pkg.dev/my-project/podserve-dockerhub/vllm/vllm-openai@sha256:0000000000000000000000000000000000000000000000000000000000000001\": us-central1-docker.pkg.dev/my-project/podserve-dockerhub/vllm/vllm-openai@sha256:0000000000000000000000000000000000000000000000000000000000000001: not found"
	invalidImage = "Failed to apply default image tag \"us-central1-docker.pkg.dev/my-project/Bad_Repo/vLLM:Latest\": couldn't parse image name \"us-central1-docker.pkg.dev/my-project/Bad_Repo/vLLM:Latest\": invalid reference format: repository name (my-project/Bad_Repo/vLLM) must be lowercase"
)

// recordedObjects decodes a recorded `kubectl get -o json` list (integers stay int64).
func recordedObjects(t *testing.T, path string) []unstructured.Unstructured {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	var out []unstructured.Unstructured
	for _, raw := range list.Items {
		var u unstructured.Unstructured
		if err := u.UnmarshalJSON(raw); err != nil {
			t.Fatal(err)
		}
		out = append(out, u)
	}
	return out
}

// recordedServing is a fixture as kube.Diagnose's input, and the time it was recorded.
func recordedServing(t *testing.T, state string) (kube.Serving, time.Time) {
	t.Helper()
	dir := filepath.Join(recordedDir, state)
	var s kube.Serving
	for _, o := range recordedObjects(t, filepath.Join(dir, "apps.json")) {
		o := o
		switch o.GetKind() {
		case "Deployment":
			s.Deployment = &o
		case "ReplicaSet":
			s.ReplicaSets = append(s.ReplicaSets, o)
		}
	}
	s.Pods = recordedObjects(t, filepath.Join(dir, "pods.json"))
	s.Events = recordedObjects(t, filepath.Join(dir, "events.json"))
	var meta struct {
		Now time.Time `json:"now"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatal(err)
	}
	return s, meta.Now
}
