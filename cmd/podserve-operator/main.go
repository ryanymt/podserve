// Command podserve-operator is the v0.2 operator (docs/design/operator.md): it reconciles every
// ModelService in the podserve namespace from informers and a workqueue (D7), relays the Gateway
// Service's connections to the Gateway itself (D12), answers what the Gateway's catch-all route
// sends it (D19), and probes each model through the Gateway to decide Ready (D11).
//
// Three listeners in the pod: the TCP forwarder on :8080, the HTTP responder on :8081, nothing else
// (operator.md "Runtime"). Logs are one JSON line per event on stderr. SIGTERM ends the loop and
// the servers; a server that fails for its own reasons exits non-zero, so Kubernetes restarts the
// pod.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/rest"

	"github.com/ryanymt/podserve/pkg/gcp"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/kube"
	"github.com/ryanymt/podserve/pkg/modelservice"
	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

func main() {
	os.Exit(run())
}

// run wires the operator's outside world together and serves until ctx ends.
func run() int {
	// One JSON line per event on stderr, "ts" for the time (operator.md "Logs").
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				a.Key = "ts"
			}
			return a
		},
	})))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := rest.InClusterConfig()
	if err != nil {
		slog.Error("reading the in-cluster config", "err", err.Error())
		return 1
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		slog.Error("building the dynamic client", "err", err.Error())
		return 1
	}
	logs, err := kube.NewLogReader(cfg)
	if err != nil {
		slog.Error("building the log reader", "err", err.Error())
		return 1
	}

	r := &operator.Reconciler{
		Kube:    &kube.Client{Dynamic: dyn, Logs: logs},
		GCP:     gcp.New(),
		Hubs:    func(token string) modelservice.Hub { return hf.New(token) },
		Prober:  operator.HTTPProber(&http.Client{}),
		Clock:   realClock{},
		Version: buildVersion(),
	}

	// The loop's informers, already namespaced to podserve.
	informers := dynamicinformer.NewFilteredDynamicSharedInformerFactory(dyn, 0, platform.Namespace, nil)

	// Everything below serves until ctx ends; the first server that fails for its own reasons ends
	// the process non-zero.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failed := make(chan error, 3)

	// The TCP forwarder on :8080 (D12): each connection reads the Gateway's address again, so the
	// relay follows the load balancer the Gateway points at.
	forward, err := net.Listen("tcp", fmt.Sprintf(":%d", platform.ForwardPort))
	if err != nil {
		slog.Error("listening on the forwarder port", "err", err.Error())
		return 1
	}
	go func() {
		if err := operator.Forward(ctx, forward, gatewayTarget(ctx, r), slog.Default()); err != nil {
			failed <- err
		}
	}()

	// The HTTP responder on :8081 (D19), behind the catch-all route and the pod's probes.
	responder := &http.Server{
		Addr:              fmt.Sprintf(":%d", platform.RespondPort),
		Handler:           operator.Responder(models(ctx, r)),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := responder.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()
	go func() {
		<-ctx.Done()
		_ = responder.Shutdown(context.Background())
	}()

	// The reconcile loop (D7).
	go func() {
		if err := operator.Run(ctx, r, informers); err != nil {
			failed <- err
		}
	}()

	slog.Info("podserve operator started",
		"version", r.Version, "namespace", platform.Namespace,
		"forwardPort", platform.ForwardPort, "respondPort", platform.RespondPort)

	select {
	case err := <-failed:
		slog.Error("a server failed", "err", err.Error())
		cancel()
		return 1
	case <-ctx.Done():
		slog.Info("podserve operator stopping")
		return 0
	}
}

// gatewayTarget is what the forwarder relays to: the Gateway's first status address on port 80, or
// "" while there is none (D12).
func gatewayTarget(ctx context.Context, r *operator.Reconciler) func() string {
	return func() string {
		addr, err := r.Kube.GatewayAddress(ctx)
		if err != nil {
			slog.Warn("reading the gateway's address", "err", err.Error())
			return ""
		}
		if addr == "" {
			return ""
		}
		return addr + ":80"
	}
}

// models is what the responder knows (D19): every ModelService, as its served name, phase and
// creation time. A failing list is logged and answered as no models at all.
func models(ctx context.Context, r *operator.Reconciler) func() []operator.Model {
	return func() []operator.Model {
		list, err := r.Kube.List(ctx)
		if err != nil {
			slog.Warn("listing modelservices", "err", err.Error())
			return nil
		}
		out := make([]operator.Model, 0, len(list))
		for i := range list {
			ms := &list[i]
			served := ms.Spec.ServedModelName
			if served == "" {
				served = strings.TrimPrefix(ms.Spec.Model.Source, "hf://")
			}
			out = append(out, operator.Model{
				ServedName: served,
				Phase:      ms.Status.Phase,
				Created:    ms.CreationTimestamp.Time,
			})
		}
		return out
	}
}

// realClock is the time.
type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

// version is the version the image build linked in with -X main.version (the CLI's version, passed
// as the _VERSION build substitution; docs/design/operator.md "Identity and image"). It is empty
// when the binary was built without it, as `go build` by hand does.
var version string

// buildVersion is the linked-in version (main.version), or the module version Go recorded at build
// time (D-030), or "dev" when there was neither.
func buildVersion() string {
	if version != "" {
		return version
	}
	info, ok := debug.ReadBuildInfo()
	if !ok || info == nil || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return "dev"
	}
	return info.Main.Version
}
