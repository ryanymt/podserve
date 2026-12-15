package main

// Parked spine test (P04 T1) for P04 T5: `git mv` it to cmd/podserve/deploy_deleted_test.go,
// unchanged. `deploy` while the model it follows is deleted under it (found live in P03 T19): exit 4
// and a message naming the model, at each of the follow's three reads of it: waiting for the
// attempt, following, and waiting for the stop (docs/design/cli.md, "deploy as a client"; AC9, D6).
// Any other error of those reads stays exit 1.

import (
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/platform"
)

// readsOf are the follow's three reads, each as the operator's steps that lead up to it. The read
// under test is the one after the last step.
func readsOf() []struct {
	name  string
	steps []step
} {
	f := v1alpha1.Failure{Kind: v1alpha1.FailureStartFailed, Message: "CrashLoopBackOff: x"}
	return []struct {
		name  string
		steps []step
	}{
		{"waiting for the attempt", nil},
		{"following", []step{begin(v1alpha1.PhaseCaching, v1alpha1.StageFetch)}},
		{"waiting for the stop", []step{begin(v1alpha1.PhaseDeploying, v1alpha1.StageLoading),
			failed(f, v1alpha1.StageLoading)}}, // written before the stop, which never comes
	}
}

func TestDeployWhenItsModelIsDeleted(t *testing.T) {
	for _, r := range readsOf() {
		t.Run(r.name, func(t *testing.T) {
			e := newEnv(t, false)
			e.advance = true
			operatorScript(t, e, "qwen3-8b", r.steps...)
			script := e.onSleep
			e.onSleep = func(n int) {
				if n <= len(r.steps) {
					script(n)
					return
				}
				if n == len(r.steps)+1 { // `podserve delete qwen3-8b`, from another shell
					if err := e.cluster.Tracker().Delete(kube.ModelServices, platform.Namespace, "qwen3-8b", metav1.DeleteOptions{}); err != nil {
						t.Fatal(err)
					}
				}
			}
			code := e.run("deploy", "hf://Qwen/Qwen3-8B")
			want := "podserve: no model named qwen3-8b: it was deleted while deploy followed it\n"
			if code != 4 || e.stderr.String() != want {
				t.Errorf("exit %d (want 4)\nstderr\n got: %q\nwant: %q", code, e.stderr.String(), want)
			}
		})
	}
}

func TestDeployWhenItsModelCannotBeRead(t *testing.T) {
	for _, r := range readsOf() {
		t.Run(r.name, func(t *testing.T) {
			e := newEnv(t, false)
			e.advance = true
			operatorScript(t, e, "qwen3-8b", r.steps...)
			script, broken := e.onSleep, false
			e.onSleep = func(n int) {
				script(n)
				broken = n > len(r.steps)
			}
			e.cluster.PrependReactor("get", "modelservices", func(k8stesting.Action) (bool, runtime.Object, error) {
				if broken {
					return true, nil, errors.New("the API server timed out")
				}
				return false, nil, nil
			})
			code := e.run("deploy", "hf://Qwen/Qwen3-8B")
			if code != 1 || !strings.Contains(e.stderr.String(), "the API server timed out") {
				t.Errorf("only a deleted model exits 4: exit %d (want 1), stderr %q", code, e.stderr.String())
			}
		})
	}
}
