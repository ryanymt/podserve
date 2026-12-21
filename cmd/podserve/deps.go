package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/render/launcher"
)

// defaultDeps is the real outside world. Spine file (P01 T1; P02 T2 adds the shared rest.Config, the
// log reader and the warning filter).
func defaultDeps() deps {
	return deps{
		Stdout: os.Stdout,
		Stderr: os.Stderr,
		Getenv: os.Getenv,
		NewHF:  func(token string) HFClient { return hf.New(token) },
		NewDynamic: func() (dynamic.Interface, error) {
			cfg, err := restConfig(os.Stderr)
			if err != nil {
				return nil, err
			}
			return dynamic.NewForConfig(cfg)
		},
		NewLogReader: func() (kube.LogReader, error) {
			cfg, err := restConfig(os.Stderr)
			if err != nil {
				return nil, err
			}
			return kube.NewLogReader(cfg)
		},
		Exec: func(ctx context.Context, stdout, stderr io.Writer, name string, args ...string) error {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Stdout, cmd.Stderr, cmd.Stdin = stdout, stderr, os.Stdin
			return cmd.Run()
		},
		Output:   runOutput,
		Launcher: launcher.Files(),
		Now:      time.Now,
		Sleep:    time.Sleep,
		Version:  version,
	}
}

// runOutput is deps.Output for real (P03 T1): stdin is the null device, so a prompt reads EOF at
// once; the command is killed when timeout passes, and WaitDelay stops a grandchild that kept its
// output pipes open from holding the call past the kill.
func runOutput(ctx context.Context, timeout time.Duration, name string, args ...string) ([]byte, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, &stdout, &stderr
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("%s: %w", name, context.DeadlineExceeded)
	}
	return stdout.Bytes(), stderr.Bytes(), err
}

// restConfig is the client config for the current kubeconfig context, shared by the dynamic client
// and the log reader, with D-033's warning filter installed.
func restConfig(stderr io.Writer) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, err
	}
	cfg.WarningHandler = autopilotWarnings{w: stderr}
	return cfg, nil
}

// autopilotWarnings drops GKE Autopilot's admission warnings, by kube.KeepWarning's rule (D-033).
// Autopilot adds tolerations and default resources to every GPU pod and says so on each apply
// ("autopilot-workload-defaulter:...", "autopilot-default-resources-mutator:..."); they are expected
// and harmless. Every other warning still reaches the user, as client-go would print it.
type autopilotWarnings struct{ w io.Writer }

func (h autopilotWarnings) HandleWarningHeader(code int, _ string, text string) {
	if !kube.KeepWarning(code, text) {
		return
	}
	fmt.Fprintf(h.w, "Warning: %s\n", text)
}
