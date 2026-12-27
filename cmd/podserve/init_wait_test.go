package main

// Parked spine test (P03, after T19 window B) for T17c: `git mv` it to
// cmd/podserve/init_wait_test.go, unchanged. `podserve init` waits for the operator's Deployment to
// run a Ready pod before it says `podserve is ready` (docs/design/cli.md, "Waits for the operator";
// T19's finding: on a new Autopilot cluster the operator's pod waited about 90 s for the first node,
// and `deploy`, run right after `init`, gave up after 60 s). The read is kube.OperatorReady
// (pkg/kube/operator_ready_test.go). TestInitV02 already pins the case where the operator is ready
// at the first read: no waiting line and no sleep.

import (
	"testing"
	"time"

	"github.com/ryanymt/podserve/internal/fakekube"
	"github.com/ryanymt/podserve/pkg/platform"
)

const (
	waitingLine = "Waiting for the operator to start (on a new cluster, Autopilot adds a node first: about 2 minutes)...\n"
	installed   = "Installed CRD modelservices.podserve.dev\n" +
		"Installed CRD modelcaches.podserve.dev\n" +
		"Installed CRD adapters.podserve.dev\n" +
		"Created namespace podserve and service accounts podserve-fetch, podserve-model\n" +
		"Saved platform settings to podserve/podserve-platform\n" +
		"Installed the operator (podserve/podserve-operator)\n" +
		gatewayReady
	givenImages = "Fetch image: " + imagesRepo + "/fetch@sha256:1111111111111111111111111111111111111111111111111111111111111111 (given)\n" +
		"Operator image: " + imagesRepo + "/operator@sha256:3333333333333333333333333333333333333333333333333333333333333333 (given)\n"
)

func runInitGiven(e *env) int {
	return e.run("init", "--config", "terraform-output.json",
		"--fetch-image", imagesRepo+"/fetch@sha256:1111111111111111111111111111111111111111111111111111111111111111",
		"--operator-image", imagesRepo+"/operator@sha256:3333333333333333333333333333333333333333333333333333333333333333")
}

func TestInitWaitsForTheOperator(t *testing.T) {
	t.Run("ready after three polls", func(t *testing.T) {
		initDirWith(t, false, false)
		e := newEnv(t, true)
		e.cluster.AutoReady = false
		e.advance = true
		start := e.now
		e.onSleep = func(n int) {
			if n == 3 {
				if err := e.cluster.SetServingPods(platform.Namespace, platform.OperatorName, fakekube.StageReady); err != nil {
					t.Fatal(err)
				}
			}
		}
		if code := runInitGiven(e); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		want := givenImages + installed + waitingLine + "podserve is ready. Next: podserve deploy hf://Qwen/Qwen3-8B\n"
		if e.stdout.String() != want {
			t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
		}
		if e.sleeps != 3 || e.now.Sub(start) != 15*time.Second {
			t.Errorf("want 3 sleeps of 5 s (reads at 0, 5, 10 and 15 s); got %d sleeps, %s", e.sleeps, e.now.Sub(start))
		}
	})

	t.Run("never ready: exit 8 after 10 minutes", func(t *testing.T) {
		initDirWith(t, false, false)
		e := newEnv(t, true)
		e.cluster.AutoReady = false
		e.advance = true
		start := e.now
		code := runInitGiven(e)
		if code != 8 {
			t.Fatalf("exit %d, want 8\nstderr: %s", code, e.stderr.String())
		}
		wantErr := "podserve: the operator isn't running after 10m0s; check it with: kubectl -n podserve get deploy podserve-operator\n"
		if e.stderr.String() != wantErr {
			t.Errorf("stderr\n got: %q\nwant: %q", e.stderr.String(), wantErr)
		}
		if want := givenImages + installed + waitingLine; e.stdout.String() != want {
			t.Errorf("stdout\n got:\n%s\nwant:\n%s", e.stdout.String(), want)
		}
		if e.now.Sub(start) != 10*time.Minute || e.sleeps != 120 {
			t.Errorf("want reads every 5 s up to 10 minutes after the first (120 sleeps); got %d sleeps, %s", e.sleeps, e.now.Sub(start))
		}
	})

	t.Run("ready at the first read: no waiting line, no sleep", func(t *testing.T) {
		initDirWith(t, false, false)
		e := newEnv(t, true)
		if code := runInitGiven(e); code != 0 {
			t.Fatalf("exit %d\n%s", code, e.stderr.String())
		}
		if want := givenImages + installed + "podserve is ready. Next: podserve deploy hf://Qwen/Qwen3-8B\n"; e.stdout.String() != want || e.sleeps != 0 {
			t.Errorf("sleeps %d stdout\n got:\n%s\nwant:\n%s", e.sleeps, e.stdout.String(), want)
		}
	})
}
