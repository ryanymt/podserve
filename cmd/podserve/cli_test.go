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
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
	"github.com/ryanymt/podserve/pkg/render"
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

// Adapter makes fakeHF an hf.AdapterReader too (P08 T2).
func (f fakeHF) Adapter(ctx context.Context, repo, revision string) (profile.Adapter, error) {
	fx, err := hffixture.Load(repo)
	if err != nil || (revision != "main" && revision != fx.Info.SHA) {
		return profile.Adapter{}, hf.ErrNotFound
	}
	return fx.Adapter(f.token != "")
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
	// launcher is what deploy renders into the pod: the goldens' fixture (P06 T2).
	launcher render.Launcher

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
	// v0.4 (P06 T2): render's goldens' platform, every lever on.
	CacheBucket: "podserve-cache-1c7cd944c28c",
	// v0.4 (P06 T20): the snapshot bucket; Pod snapshots stay off by default (K34).
	SnapshotBucket: "podserve-snapshots-1c7cd944c28c",
	Levers: platform.Levers{
		CompileCache: true, StreamerConcurrency: 16, ReadAhead: true,
		CUDAGraphSizes: []int{1, 2, 4, 8, 16, 32, 48, 64, 96, 128, 192, 256, 384, 512},
	},
	OperatorZone: "us-central1-a",
}

// fixtureLauncher is render's goldens' fixture, testdata/render/launcher/ (P06 T2), so that --dry-run
// prints the goldens' pod. It is read once, before any test changes the working directory.
var fixtureLauncher = func() render.Launcher {
	dir := filepath.Join("..", "..", "testdata", "render", "launcher")
	src, err := os.ReadFile(filepath.Join(dir, "launcher.py"))
	if err != nil {
		panic(err)
	}
	dirs, err := os.ReadFile(filepath.Join(dir, "ahead-dirs.b64"))
	if err != nil {
		panic(err)
	}
	return render.Launcher{Source: string(src), AheadDirs: strings.TrimSpace(string(dirs))}
}()

// newEnv returns a cluster with the platform initialised (unless bare) and AutoReady on.
func newEnv(t *testing.T, bare bool) *env {
	t.Helper()
	e := &env{cluster: fakekube.New(), vars: map[string]string{}, now: time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC),
		gcloudProject: "my-project", gcloudRegion: "us-central1", regionsFixture: "regions-us-central1.json",
		launcher: fixtureLauncher}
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
		Getenv:   func(k string) string { return e.vars[k] },
		NewHF:    func(token string) HFClient { return fakeHF{token: token} },
		Launcher: e.launcher,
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

func runtimeFromUnstructured(u *unstructured.Unstructured, into any) error {
	b, err := u.MarshalJSON()
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

// ---- deploy failures --------------------------------------------------------------------------------

// ---- init -------------------------------------------------------------------------------------------

func initDir(t *testing.T, dockerfile bool) {
	t.Helper()
	initDirWith(t, dockerfile, dockerfile)
}

// initDirWith is initDir with the two image directories chosen apart (P03 T10): images/fetch and,
// from v0.2, images/operator, each with a Dockerfile.
func initDirWith(t *testing.T, fetchDockerfile, operatorDockerfile bool) {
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
	if fetchDockerfile {
		os.MkdirAll(filepath.Join(dir, "images", "fetch"), 0o755)
		os.WriteFile(filepath.Join(dir, "images", "fetch", "Dockerfile"), []byte("FROM scratch\n"), 0o644)
	}
	if operatorDockerfile {
		os.MkdirAll(filepath.Join(dir, "images", "operator"), 0o755)
		os.WriteFile(filepath.Join(dir, "images", "operator", "Dockerfile"), []byte("FROM scratch\n"), 0o644)
	}
	t.Chdir(dir)
}
