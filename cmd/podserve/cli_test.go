package main

// Spine test (P01 T2), parked under testdata/spine/cli/. T10b moves it to cmd/podserve/ with
// `git mv`, unchanged. It runs the real commands through run() (the seam in main.go) against:
//   - a fake Hub built from testdata/hf/ (internal/hffixture),
//   - internal/fakekube (UIDs, server-side apply, /status, garbage collection, AutoReady),
//   - a clock whose Sleep does not advance time (so stage lines print [0:00]) unless a test says so,
//   - a recording Exec (gcloud, kubectl).
// Expected output: testdata/cli/*.golden (args, exit code, stdout, stderr; *-json goldens compare
// stdout as JSON) and the inline expectations below, all from docs/design/cli.md.
//
// P03 T1 added deps.Output's fake, which answers the quota check's gcloud runs from testdata/quota/
// (by default a quota with room, so the deploy tests' output doesn't change), and parked two tests
// whose expectations step 1 changes: TestGoldens (with the plan goldens, for T3) and
// TestDeployDryRun (for T5), under testdata/spine/cli/.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

// ---- fakes ---------------------------------------------------------------------------------------

type fakeHF struct{ token string }

func (f fakeHF) Model(ctx context.Context, repo, revision string) (profile.Model, error) {
	fx, err := hffixture.Load(repo)
	if err != nil {
		return profile.Model{}, hf.ErrNotFound
	}
	if revision != "main" && revision != fx.Info.SHA {
		return profile.Model{}, hf.ErrNotFound
	}
	return fx.Model(f.token != "")
}

type env struct {
	cluster *fakekube.Cluster
	stdout  bytes.Buffer
	stderr  bytes.Buffer
	execs   [][]string
	vars    map[string]string
	now     time.Time
	advance bool        // Sleep advances the clock
	onSleep func(n int) // called after every Sleep
	sleeps  int
	logs    kube.LogReader // what NewLogReader returns (P02); nil means no reader

	// deps.Output's fake (P03 T1). Every call is recorded with its timeout. Unless output is set,
	// gcloud answers: `config get-value project` with gcloudProject, `config get-value
	// compute/region` with gcloudRegion (each "(unset)" on stderr when empty), and
	// `compute regions describe` with testdata/quota/<regionsFixture>.
	outputs        [][]string
	outputTimeouts []time.Duration
	gcloudProject  string
	gcloudRegion   string
	regionsFixture string
	output         func(name string, args ...string) (stdout, stderr []byte, err error)
}

var testPlatform = platform.Platform{
	Project: "my-project", Region: "us-central1", Bucket: "my-project-podserve-models",
	VLLMImage:     platform.VLLMImageRef("us-central1-docker.pkg.dev/my-project/podserve-dockerhub"),
	FetchImage:    "us-central1-docker.pkg.dev/my-project/podserve/fetch@sha256:0000000000000000000000000000000000000000000000000000000000000001",
	HFTokenSecret: "projects/my-project/secrets/podserve-hf-token",
}

// newEnv returns a cluster with the platform initialised (unless bare) and AutoReady on.
func newEnv(t *testing.T, bare bool) *env {
	t.Helper()
	e := &env{cluster: fakekube.New(), vars: map[string]string{}, now: time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC),
		gcloudProject: "my-project", gcloudRegion: "us-central1", regionsFixture: "regions-us-central1.json"}
	e.cluster.AutoReady = true
	if !bare {
		cm := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": platform.ConfigMapName, "namespace": platform.Namespace}}}
		data := map[string]any{}
		for k, v := range testPlatform.Data() {
			data[k] = v
		}
		cm.Object["data"] = data
		if err := e.cluster.Add(kube.ConfigMaps, cm); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func (e *env) deps() deps {
	return deps{
		Stdout: &e.stdout, Stderr: &e.stderr,
		Getenv: func(k string) string { return e.vars[k] },
		NewHF:  func(token string) HFClient { return fakeHF{token: token} },
		NewDynamic: func() (dynamic.Interface, error) {
			return e.cluster, nil
		},
		NewLogReader: func() (kube.LogReader, error) {
			return e.logs, nil
		},
		Exec: func(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error {
			e.execs = append(e.execs, append([]string{name}, args...))
			if name == "gcloud" && len(args) > 2 && args[0] == "artifacts" {
				fmt.Fprintln(stdout, "sha256:2222222222222222222222222222222222222222222222222222222222222222")
			}
			return nil
		},
		Output: func(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, []byte, error) {
			e.outputs = append(e.outputs, append([]string{name}, args...))
			e.outputTimeouts = append(e.outputTimeouts, timeout)
			if e.output != nil {
				return e.output(name, args...)
			}
			return e.fakeGcloud(name, args...)
		},
		Now: func() time.Time { return e.now },
		Sleep: func(d time.Duration) {
			if e.advance {
				e.now = e.now.Add(d)
			}
			e.sleeps++
			if e.onSleep != nil {
				e.onSleep(e.sleeps)
			}
			if e.sleeps > 10000 {
				panic("runaway wait loop")
			}
		},
		Version: "v0.1.0-test",
	}
}

// fakeGcloud is deps.Output's default answer (see env).
func (e *env) fakeGcloud(name string, args ...string) ([]byte, []byte, error) {
	value := func(v string) ([]byte, []byte, error) {
		if v == "" {
			return nil, []byte("(unset)\n"), nil
		}
		return []byte(v + "\n"), nil, nil
	}
	switch {
	case name != "gcloud":
	case len(args) >= 3 && args[0] == "config" && args[1] == "get-value" && args[2] == "project":
		return value(e.gcloudProject)
	case len(args) >= 3 && args[0] == "config" && args[1] == "get-value" && args[2] == "compute/region":
		return value(e.gcloudRegion)
	case len(args) >= 3 && args[0] == "compute" && args[1] == "regions" && args[2] == "describe":
		b, err := os.ReadFile(filepath.Join(testdataRoot(), "quota", e.regionsFixture))
		return b, nil, err
	}
	return nil, []byte("fake: unexpected command " + strings.Join(append([]string{name}, args...), " ") + "\n"), errors.New("exit status 2")
}

func testdataDir(t *testing.T) string {
	t.Helper()
	root, err := hffixture.Root() // .../testdata/hf
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(root)
}

// testdataRoot is the repository's testdata/ directory.
func testdataRoot() string {
	root, err := hffixture.Root() // .../testdata/hf
	if err != nil {
		panic(err)
	}
	return filepath.Dir(root)
}

func (e *env) run(args ...string) int {
	e.stdout.Reset()
	e.stderr.Reset()
	return run(context.Background(), args, e.deps())
}

// ---- the deploy lifecycle ---------------------------------------------------------------------------

func TestDeployListDeleteLifecycle(t *testing.T) {
	e := newEnv(t, false)

	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("deploy exit %d\n%s", code, e.stderr.String())
	}
	wantDeploy := `Planned: 1x nvidia-l4, tensor-parallel 1, context 17408 (Qwen/Qwen3-8B @ b968826d9c46)
[0:00] record    applied podserve/qwen3-8b
[0:00] fetch     caching Qwen/Qwen3-8B@b968826d9c46 into gs://my-project-podserve-models/models/hf/Qwen/Qwen3-8B/b968826d9c46dd6066d109eabc6255188de91218...
[0:00] fetch     done
[0:00] ready     qwen3-8b is ready
Endpoint (in cluster): http://qwen3-8b.podserve.svc:8000/v1
Try it: podserve port-forward qwen3-8b   then   curl localhost:8000/v1/models
`
	if e.stdout.String() != wantDeploy {
		t.Errorf("deploy stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), wantDeploy)
	}

	// The record's status, written through /status.
	ms, err := e.cluster.Get(kube.ModelServices, "podserve", "qwen3-8b")
	if err != nil {
		t.Fatal(err)
	}
	var rec v1alpha1.ModelService
	if err := runtimeFromUnstructured(ms, &rec); err != nil {
		t.Fatal(err)
	}
	st := rec.Status
	if st.Phase != v1alpha1.PhaseReady || st.ResolvedRevision != "b968826d9c46dd6066d109eabc6255188de91218" ||
		st.Endpoint != "http://qwen3-8b.podserve.svc:8000/v1" || st.Profile == nil || st.Profile.GPUCount != 1 ||
		st.Profile.MaxModelLen != 17408 || st.Profile.MachineType != "g2-standard-8" {
		t.Errorf("status after deploy: %+v profile %+v", st, st.Profile)
	}
	dep, err := e.cluster.Get(kube.Deployments, "podserve", "qwen3-8b")
	if err != nil {
		t.Fatal(err)
	}
	if refs := dep.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != ms.GetUID() {
		t.Errorf("deployment owner references %+v, want the record (uid %s)", refs, ms.GetUID())
	}
	if _, err := e.cluster.Get(kube.Jobs, "podserve", platform.FetchJobName("Qwen/Qwen3-8B", "b968826d9c46dd6066d109eabc6255188de91218")); err != nil {
		t.Errorf("fetch job: %v", err)
	}

	// Deploying again reuses the completed fetch Job.
	if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 0 {
		t.Fatalf("second deploy exit %d\n%s", code, e.stderr.String())
	}
	if !strings.Contains(e.stdout.String(), "[0:00] fetch     cached\n") || strings.Contains(e.stdout.String(), "fetch     done") {
		t.Errorf("second deploy should print 'fetch     cached' and no 'done':\n%s", e.stdout.String())
	}

	if code := e.run("list"); code != 0 {
		t.Fatalf("list exit %d", code)
	}
	wantList := "NAME      MODEL               REVISION      GPU           PHASE  ENDPOINT\n" +
		"qwen3-8b  hf://Qwen/Qwen3-8B  b968826d9c46  1x nvidia-l4  Ready  http://qwen3-8b.podserve.svc:8000/v1\n"
	if e.stdout.String() != wantList {
		t.Errorf("list\n got:\n%q\nwant:\n%q", e.stdout.String(), wantList)
	}

	if code := e.run("port-forward", "qwen3-8b"); code != 0 {
		t.Fatalf("port-forward exit %d", code)
	}
	if e.stdout.String() != "Forwarding localhost:8000 -> qwen3-8b (Ctrl-C to stop)\n" {
		t.Errorf("port-forward stdout %q", e.stdout.String())
	}
	if last := e.execs[len(e.execs)-1]; !reflect.DeepEqual(last, []string{"kubectl", "port-forward", "-n", "podserve", "svc/qwen3-8b", "8000:8000"}) {
		t.Errorf("port-forward exec %v", last)
	}

	if code := e.run("delete", "qwen3-8b"); code != 0 {
		t.Fatalf("delete exit %d\n%s", code, e.stderr.String())
	}
	if e.stdout.String() != "Deleted qwen3-8b (pods gone after 0:00)\n" {
		t.Errorf("delete stdout %q", e.stdout.String())
	}
	if _, err := e.cluster.Get(kube.Deployments, "podserve", "qwen3-8b"); err == nil {
		t.Error("deployment survived delete")
	}
	if _, err := e.cluster.Get(kube.Jobs, "podserve", platform.FetchJobName("Qwen/Qwen3-8B", "b968826d9c46dd6066d109eabc6255188de91218")); err == nil {
		t.Error("fetch job survived the delete of its only user")
	}

	if code := e.run("list"); code != 0 || e.stdout.String() != "No models deployed.\n" {
		t.Errorf("empty list: exit %d %q", code, e.stdout.String())
	}
	if code := e.run("delete", "nope"); code != 4 || e.stderr.String() != "podserve: no model named nope\n" {
		t.Errorf("delete unknown: exit %d %q", code, e.stderr.String())
	}
	if code := e.run("port-forward", "nope"); code != 4 || e.stderr.String() != "podserve: no model named nope\n" {
		t.Errorf("port-forward unknown: exit %d %q", code, e.stderr.String())
	}
}

func runtimeFromUnstructured(u *unstructured.Unstructured, into any) error {
	b, err := u.MarshalJSON()
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

// ---- deploy failures --------------------------------------------------------------------------------

func TestDeployFailures(t *testing.T) {
	t.Run("not initialised", func(t *testing.T) {
		e := newEnv(t, true)
		if code := e.run("deploy", "hf://Qwen/Qwen3-8B"); code != 4 ||
			e.stderr.String() != "podserve: platform not initialised: ConfigMap podserve/podserve-platform not found; run podserve init\n" {
			t.Errorf("exit %d stderr %q", code, e.stderr.String())
		}
	})

	t.Run("not deployable", func(t *testing.T) {
		e := newEnv(t, false)
		code := e.run("deploy", "hf://Qwen/Qwen3-235B-A22B")
		want := "podserve: cannot serve Qwen/Qwen3-235B-A22B: it needs 8x nvidia-a100-80gb, which podserve v0.1 does not deploy (v0.1 deploys nvidia-l4 only) (NOT_DEPLOYABLE)\n"
		if code != 3 || e.stderr.String() != want || e.stdout.String() != "" {
			t.Errorf("exit %d\nstdout %q\nstderr %q\nwant   %q", code, e.stdout.String(), e.stderr.String(), want)
		}
	})

	t.Run("invalid spec file", func(t *testing.T) {
		e := newEnv(t, false)
		f := filepath.Join(t.TempDir(), "bad.yaml")
		os.WriteFile(f, []byte("apiVersion: podserve.dev/v1alpha1\nkind: ModelService\nmetadata: {name: Bad_Name}\nspec:\n  model: {source: hf://Qwen/Qwen3-8B}\n  replicas: 9\n"), 0o644)
		code := e.run("deploy", "-f", f)
		want := "podserve: invalid spec: metadata.name: must be a lowercase DNS label of at most 40 characters (a-z, 0-9, '-', starting with a letter)\n" +
			"podserve: invalid spec: spec.replicas: must be between 1 and 8\n"
		if code != 2 || e.stderr.String() != want {
			t.Errorf("exit %d stderr\n%s\nwant\n%s", code, e.stderr.String(), want)
		}
	})

	t.Run("fetch job fails", func(t *testing.T) {
		e := newEnv(t, false)
		e.cluster.AutoReady = false
		job := platform.FetchJobName("Qwen/Qwen3-8B", "b968826d9c46dd6066d109eabc6255188de91218")
		e.onSleep = func(int) { _ = e.cluster.FailJob("podserve", job, `{"event":"error","code":"SIZE_MISMATCH"}`) }
		code := e.run("deploy", "hf://Qwen/Qwen3-8B")
		if code != 6 || e.stderr.String() != "podserve: fetching Qwen/Qwen3-8B failed: SIZE_MISMATCH\n" {
			t.Errorf("exit %d stderr %q", code, e.stderr.String())
		}
		ms, err := e.cluster.Get(kube.ModelServices, "podserve", "qwen3-8b")
		if err != nil {
			t.Fatalf("no ModelService after a failed fetch: %v", err)
		}
		if phase, _, _ := unstructured.NestedString(ms.Object, "status", "phase"); phase != "Failed" {
			t.Errorf("status phase %q, want Failed", phase)
		}
	})
	// The timeout case moved to deploy_failures_test.go (P02 T2): its expected output changed in v0.1.1.
}

// ---- init -------------------------------------------------------------------------------------------

func initDir(t *testing.T, dockerfile bool) {
	t.Helper()
	dir := t.TempDir()
	b, err := os.ReadFile(filepath.Join(testdataDir(t), "cli", "terraform-output.json"))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "terraform-output.json"), b, 0o644)
	var outputs map[string]any
	_ = json.Unmarshal(b, &outputs)
	delete(outputs, "build_service_account")
	missing, _ := json.Marshal(outputs)
	os.WriteFile(filepath.Join(dir, "terraform-output-missing.json"), missing, 0o644)
	if dockerfile {
		os.MkdirAll(filepath.Join(dir, "images", "fetch"), 0o755)
		os.WriteFile(filepath.Join(dir, "images", "fetch", "Dockerfile"), []byte("FROM scratch\n"), 0o644)
	}
	t.Chdir(dir)
}

func TestInit(t *testing.T) {
	const digest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	t.Run("builds the fetch image and installs", func(t *testing.T) {
		initDir(t, true)
		e := newEnv(t, true)
		if code := e.run("init", "--config", "terraform-output.json"); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		want := "Building the fetch image with Cloud Build...\n" +
			"Fetch image: us-central1-docker.pkg.dev/my-project/podserve/fetch@" + digest + "\n" +
			"Installed CRD modelservices.podserve.dev\n" +
			"Created namespace podserve and service accounts podserve-fetch, podserve-model\n" +
			"Saved platform settings to podserve/podserve-platform\n" +
			"podserve is ready. Next: podserve deploy hf://Qwen/Qwen3-8B\n"
		if e.stdout.String() != want {
			t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
		}
		wantExecs := [][]string{
			{"gcloud", "builds", "submit", "images/fetch", "--project", "my-project", "--region", "us-central1",
				"--tag", "us-central1-docker.pkg.dev/my-project/podserve/fetch:v0.1.0-test",
				"--service-account", "projects/my-project/serviceAccounts/podserve-build@my-project.iam.gserviceaccount.com",
				"--gcs-source-staging-dir", "gs://my-project-podserve-models/_build/source",
				"--gcs-log-dir", "gs://my-project-podserve-models/_build/logs"},
			{"gcloud", "artifacts", "docker", "images", "describe", "us-central1-docker.pkg.dev/my-project/podserve/fetch:v0.1.0-test",
				"--project", "my-project", "--format", "value(image_summary.digest)"},
		}
		if !reflect.DeepEqual(e.execs, wantExecs) {
			t.Errorf("execs\n got: %v\nwant: %v", e.execs, wantExecs)
		}
		cm, err := e.cluster.Get(kube.ConfigMaps, "podserve", "podserve-platform")
		if err != nil {
			t.Fatal(err)
		}
		data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
		wantData := testPlatform.Data()
		wantData["fetchImage"] = "us-central1-docker.pkg.dev/my-project/podserve/fetch@" + digest
		if !reflect.DeepEqual(data, wantData) {
			t.Errorf("ConfigMap data\n got: %v\nwant: %v", data, wantData)
		}
		if _, err := e.cluster.Get(kube.CRDs, "", "modelservices.podserve.dev"); err != nil {
			t.Errorf("CRD: %v", err)
		}
	})

	t.Run("given fetch image", func(t *testing.T) {
		initDir(t, false)
		e := newEnv(t, true)
		ref := "us-central1-docker.pkg.dev/my-project/podserve/fetch@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		if code := e.run("init", "--config", "terraform-output.json", "--fetch-image", ref); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		if !strings.HasPrefix(e.stdout.String(), "Fetch image: "+ref+" (given)\nInstalled CRD") || len(e.execs) != 0 {
			t.Errorf("stdout %q execs %v", e.stdout.String(), e.execs)
		}
	})

	t.Run("missing output", func(t *testing.T) {
		initDir(t, true)
		e := newEnv(t, true)
		code := e.run("init", "--config", "terraform-output-missing.json")
		if code != 2 || e.stderr.String() != "podserve: terraform-output-missing.json has no output \"build_service_account\"\n" {
			t.Errorf("exit %d stderr %q", code, e.stderr.String())
		}
	})

	t.Run("not in the repository", func(t *testing.T) {
		initDir(t, false)
		e := newEnv(t, true)
		code := e.run("init", "--config", "terraform-output.json")
		if code != 2 || e.stderr.String() != "podserve: images/fetch not found; run init from the podserve repository root or pass --fetch-image\n" {
			t.Errorf("exit %d stderr %q", code, e.stderr.String())
		}
	})
}
