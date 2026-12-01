package main

// portforward.go is `podserve port-forward`: forward a local port to a model's Service (v0.1,
// D-018), or with no name, from v0.2, to the gateway through the operator's TCP forwarder (D12;
// docs/design/cli.md). Moved out of list.go in P03 T10; T17 adds the no-name form.

import (
	"context"
	"errors"
	"fmt"
	"os/exec"

	"github.com/spf13/cobra"

	"github.com/ryanymt/podserve/pkg/platform"
)

func portForwardCmd(d deps) *cobra.Command {
	var port int
	cmd := &cobra.Command{
		Use:   "port-forward [NAME]",
		Short: "Forward a local port to a model's service, or, with no name, to the gateway",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if len(args) == 0 {
				fmt.Fprintf(d.Stdout, "Forwarding localhost:%d -> the gateway (Ctrl-C to stop)\n", port)
				return runKubectl(ctx, d, "port-forward", "-n", platform.Namespace,
					"svc/"+platform.GatewayProxyName, fmt.Sprintf("%d:%d", port, platform.ForwardPort))
			}
			name := args[0]
			kc, err := clusterClient(d, 0, nil)
			if err != nil {
				return err
			}
			if _, err := kc.Get(ctx, name); err != nil {
				return notFoundOrFail(name, err)
			}
			fmt.Fprintf(d.Stdout, "Forwarding localhost:%d -> %s (Ctrl-C to stop)\n", port, name)
			return runKubectl(ctx, d, "port-forward", "-n", platform.Namespace,
				"svc/"+name, fmt.Sprintf("%d:%d", port, platform.ServingPort))
		},
	}
	cmd.Flags().IntVar(&port, "port", platform.ServingPort, "the local port to forward")
	return cmd
}

// runKubectl execs kubectl with its own output passed through, and maps its exit code through
// (D-018). Both forms of port-forward use it.
func runKubectl(ctx context.Context, d deps, args ...string) error {
	err := d.Exec(ctx, d.Stdout, d.Stderr, "kubectl", args...)
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() >= 0 {
		return &exitError{code: ee.ExitCode()} // kubectl's own exit code (D-018)
	}
	return failf(exitUnexpected, "%s", err)
}
