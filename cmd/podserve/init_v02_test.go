package main

// Parked spine test (P03 T10; parked again before T19 for the F3 fix) for P03 T17's follow-up:
// `git mv` it to cmd/podserve/init_v02_test.go, unchanged. The operator image's build now carries
// the CLI's version (`_VERSION`, the string `podserve version` prints), so the operator, which
// renders the fetch Job, records it in the cache marker (validation finding F3; master review
// before T19).
// It replaces v0.1's TestInit (cli_test.go), TestInitBuildLogGoesToStderr (init_stderr_test.go) and
// TestInitTagsADirtyBuild (version_test.go), with v0.2's expectations: `podserve init` builds the
// fetch and the operator images, saves the operator's in the ConfigMap, applies render.Install's
// objects, and doesn't wait for the Gateway; `podserve port-forward` with no name forwards to the
// gateway (docs/design/cli.md "podserve init", "podserve port-forward"; D10, D12).

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

const (
	initDigest   = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	imagesRepo   = "us-central1-docker.pkg.dev/my-project/podserve"
	buildSA      = "projects/my-project/serviceAccounts/podserve-build@my-project.iam.gserviceaccount.com"
	stagingDir   = "gs://my-project-podserve-models/_build/source"
	logDir       = "gs://my-project-podserve-models/_build/logs"
	gatewayReady = "Installed the gateway (podserve/podserve-gateway); GKE gives it an address in about 10 minutes\n"
)

func fetchBuild(tag string) [][]string {
	return [][]string{
		{"gcloud", "builds", "submit", "images/fetch", "--project", "my-project", "--region", "us-central1",
			"--tag", imagesRepo + "/fetch:" + tag, "--service-account", buildSA,
			"--gcs-source-staging-dir", stagingDir, "--gcs-log-dir", logDir},
		{"gcloud", "artifacts", "docker", "images", "describe", imagesRepo + "/fetch:" + tag,
			"--project", "my-project", "--format", "value(image_summary.digest)"},
	}
}

func operatorBuild(tag, version string) [][]string {
	return [][]string{
		{"gcloud", "builds", "submit", ".", "--project", "my-project", "--region", "us-central1",
			"--config", "images/operator/cloudbuild.yaml", "--substitutions", "_IMAGE=" + imagesRepo + "/operator:" + tag + ",_VERSION=" + version,
			"--service-account", buildSA, "--gcs-source-staging-dir", stagingDir, "--gcs-log-dir", logDir},
		{"gcloud", "artifacts", "docker", "images", "describe", imagesRepo + "/operator:" + tag,
			"--project", "my-project", "--format", "value(image_summary.digest)"},
	}
}

func TestInitV02(t *testing.T) {
	t.Run("builds both images and installs the operator and the gateway", func(t *testing.T) {
		initDir(t, true)
		e := newEnv(t, true)
		if code := e.run("init", "--config", "terraform-output.json"); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		operatorImage := imagesRepo + "/operator@" + initDigest
		want := "note: no release in CHANGELOG.md here, so init can't check that this checkout is v0.1.0-test\n" +
			"Building the fetch image with Cloud Build...\n" +
			"Fetch image: " + imagesRepo + "/fetch@" + initDigest + "\n" +
			"Building the operator image with Cloud Build...\n" +
			"Operator image: " + operatorImage + "\n" +
			"Installed CRD modelservices.podserve.dev\n" +
			"Installed CRD modelcaches.podserve.dev\n" +
			"Installed CRD adapters.podserve.dev\n" +
			"Created namespace podserve and service accounts podserve-fetch, podserve-model\n" +
			"Saved platform settings to podserve/podserve-platform\n" +
			"Installed the operator (podserve/podserve-operator)\n" +
			gatewayReady +
			"podserve is ready. Next: podserve deploy hf://Qwen/Qwen3-8B\n"
		if e.stdout.String() != want {
			t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
		}
		if wantExecs := append(fetchBuild("v0.1.0-test"), operatorBuild("v0.1.0-test", "v0.1.0-test")...); !reflect.DeepEqual(e.execs, wantExecs) {
			t.Errorf("execs\n got: %v\nwant: %v", e.execs, wantExecs)
		}

		cm, err := e.cluster.Get(kube.ConfigMaps, "podserve", "podserve-platform")
		if err != nil {
			t.Fatal(err)
		}
		data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
		wantData := testPlatform.Data()
		wantData["fetchImage"] = imagesRepo + "/fetch@" + initDigest
		wantData["operatorImage"] = operatorImage
		if !reflect.DeepEqual(data, wantData) {
			t.Errorf("ConfigMap data\n got: %v\nwant: %v", data, wantData)
		}

		// Every install object render.Install gives is applied, with its content.
		objs, err := render.Install(operatorImage, operator.Rules, testPlatform.OperatorZone)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			gvr, ok := kube.ResourceFor(o.GetKind())
			if !ok {
				t.Fatalf("render.Install gave kind %s, which kube.ResourceFor doesn't know", o.GetKind())
			}
			got, err := e.cluster.Get(gvr, platform.Namespace, o.GetName())
			if err != nil {
				t.Errorf("%s %s not applied: %v", o.GetKind(), o.GetName(), err)
				continue
			}
			for _, field := range []string{"spec", "rules", "data", "roleRef", "subjects"} {
				if w, ok := o.Object[field]; ok && !reflect.DeepEqual(got.Object[field], w) {
					t.Errorf("%s %s: %s differs from render.Install's", o.GetKind(), o.GetName(), field)
				}
			}
		}
		if _, err := e.cluster.Get(kube.CRDs, "", "modelservices.podserve.dev"); err != nil {
			t.Errorf("CRD: %v", err)
		}
	})

	t.Run("doesn't wait for the gateway", func(t *testing.T) {
		initDir(t, true)
		e := newEnv(t, true)
		if code := e.run("init", "--config", "terraform-output.json"); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		if e.sleeps != 0 {
			t.Errorf("init slept %d times; it must not wait for the Gateway's address", e.sleeps)
		}
	})

	t.Run("given both images", func(t *testing.T) {
		initDirWith(t, false, false)
		e := newEnv(t, true)
		fetch := imagesRepo + "/fetch@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		op := imagesRepo + "/operator@sha256:3333333333333333333333333333333333333333333333333333333333333333"
		if code := e.run("init", "--config", "terraform-output.json", "--fetch-image", fetch, "--operator-image", op); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		if !strings.HasPrefix(e.stdout.String(), "Fetch image: "+fetch+" (given)\nOperator image: "+op+" (given)\nInstalled CRD") || len(e.execs) != 0 {
			t.Errorf("stdout %q execs %v", e.stdout.String(), e.execs)
		}
		dep, err := e.cluster.Get(kube.Deployments, platform.Namespace, platform.OperatorName)
		if err != nil {
			t.Fatal(err)
		}
		containers, _, _ := unstructured.NestedSlice(dep.Object, "spec", "template", "spec", "containers")
		if len(containers) == 0 || containers[0].(map[string]any)["image"] != op {
			t.Errorf("the operator's Deployment must run the given image %s", op)
		}
	})

	t.Run("given the fetch image only", func(t *testing.T) {
		initDirWith(t, false, true)
		e := newEnv(t, true)
		fetch := imagesRepo + "/fetch@sha256:1111111111111111111111111111111111111111111111111111111111111111"
		if code := e.run("init", "--config", "terraform-output.json", "--fetch-image", fetch); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		if !reflect.DeepEqual(e.execs, operatorBuild("v0.1.0-test", "v0.1.0-test")) {
			t.Errorf("execs: got %v, want the operator build only", e.execs)
		}
		if !strings.HasPrefix(e.stdout.String(), "note: no release in CHANGELOG.md here, so init can't check that this checkout is v0.1.0-test\nFetch image: "+fetch+" (given)\nBuilding the operator image with Cloud Build...\nOperator image: ") {
			t.Errorf("stdout %q", e.stdout.String())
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
		initDirWith(t, false, false)
		e := newEnv(t, true)
		code := e.run("init", "--config", "terraform-output.json")
		if code != 2 || e.stderr.String() != "podserve: images/fetch not found; run init from the podserve repository root or pass --fetch-image\n" {
			t.Errorf("exit %d stderr %q", code, e.stderr.String())
		}
	})

	t.Run("no images/operator: refused before any build", func(t *testing.T) {
		initDirWith(t, true, false)
		e := newEnv(t, true)
		code := e.run("init", "--config", "terraform-output.json")
		if code != 2 || e.stderr.String() != "podserve: images/operator not found; run init from the podserve repository root or pass --operator-image\n" {
			t.Errorf("exit %d stderr %q", code, e.stderr.String())
		}
		if len(e.execs) != 0 {
			t.Errorf("both directories are checked before either build: got execs %v", e.execs)
		}
	})
}

func TestInitBuildLogsGoToStderr(t *testing.T) {
	initDir(t, true)
	e := newEnv(t, true)
	d := e.deps()
	inner := d.Exec
	d.Exec = func(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error {
		if name == "gcloud" && len(args) > 1 && args[0] == "builds" && args[1] == "submit" {
			fmt.Fprintln(stdout, "BUILD LOG: "+args[2])
			fmt.Fprintln(stderr, "BUILD LOG: Uploading tarball "+args[2])
		}
		return inner(ctx, stdout, stderr, name, args...)
	}
	if code := run(context.Background(), []string{"init", "--config", "terraform-output.json"}, d); code != 0 {
		t.Fatalf("init exit %d, stderr: %s", code, e.stderr.String())
	}
	if strings.Contains(e.stdout.String(), "BUILD LOG") {
		t.Errorf("stdout carries a build log:\n%s", e.stdout.String())
	}
	for _, line := range []string{"BUILD LOG: images/fetch", "BUILD LOG: Uploading tarball images/fetch", "BUILD LOG: .", "BUILD LOG: Uploading tarball ."} {
		if !strings.Contains(e.stderr.String(), line) {
			t.Errorf("stderr lacks %q:\n%s", line, e.stderr.String())
		}
	}
}

func TestInitTagsADirtyBuildForBothImages(t *testing.T) {
	initDir(t, true)
	e := newEnv(t, true)
	d := e.deps()
	d.Version = "v0.1.2-0.20261119030000-debedd6564cc+dirty"
	if code := run(context.Background(), []string{"init", "--config", "terraform-output.json"}, d); code != 0 {
		t.Fatalf("init exit %d, stderr: %s", code, e.stderr.String())
	}
	tag := "v0.1.2-0.20261119030000-debedd6564cc-dirty"
	if len(e.execs) != 4 || !slices.Contains(e.execs[0], imagesRepo+"/fetch:"+tag) ||
		!slices.Contains(e.execs[2], "_IMAGE="+imagesRepo+"/operator:"+tag+",_VERSION="+d.Version) {
		t.Errorf("gcloud builds submit args %v, want the Docker-valid tag %s for both images, and the version %s as it is", e.execs, tag, d.Version)
	}
}

func TestPortForwardV02(t *testing.T) {
	t.Run("no name: the gateway", func(t *testing.T) {
		e := newEnv(t, false)
		if code := e.run("port-forward"); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		if e.stdout.String() != "Forwarding localhost:8000 -> the gateway (Ctrl-C to stop)\n" {
			t.Errorf("stdout %q", e.stdout.String())
		}
		want := [][]string{{"kubectl", "port-forward", "-n", "podserve", "svc/podserve-gateway-proxy", "8000:8080"}}
		if !reflect.DeepEqual(e.execs, want) {
			t.Errorf("execs: got %v, want %v", e.execs, want)
		}
	})
	t.Run("no name, another port", func(t *testing.T) {
		e := newEnv(t, false)
		if code := e.run("port-forward", "--port", "9000"); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if want := [][]string{{"kubectl", "port-forward", "-n", "podserve", "svc/podserve-gateway-proxy", "9000:8080"}}; !reflect.DeepEqual(e.execs, want) {
			t.Errorf("execs: got %v", e.execs)
		}
	})
	t.Run("a name: that model's Service, as in v0.1", func(t *testing.T) {
		e := newEnv(t, false)
		if code := e.run("port-forward", "nope"); code != 4 || e.stderr.String() != "podserve: no model named nope\n" {
			t.Errorf("unknown model: exit %d stderr %q", code, e.stderr.String())
		}
	})
}
