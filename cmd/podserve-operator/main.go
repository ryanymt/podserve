// Command podserve-operator is the v0.2 operator (docs/design/operator.md): it reconciles every
// ModelService in the podserve namespace from informers and a workqueue (D7), relays the Gateway
// Service's connections to the Gateway itself (D12), answers what the Gateway's catch-all route
// sends it (D19), probes each model through the Gateway to decide Ready (D11), and serves its own
// metrics (v0.3, P05 D10).
//
// Four servers in the pod: the TCP forwarder on :8080, the HTTP responder on :8081 and, for the label
// pool, on the pool's port :8000 (v0.4, P06 D16), the metrics page on :8082, nothing else (operator.md
// "Runtime"). Logs are one JSON line per event on stderr.
// SIGTERM ends the loop and the servers; a server that fails for its own reasons exits non-zero, so
// Kubernetes restarts the pod.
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
	"sort"
	"strings"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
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
	// One JSON line per event on stderr, "ts" for the time (operator.md "Logs"). Before anything
	// else: client-go logs too, and its lines go through the same logger.
	logger := setupLogging(os.Stderr)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := rest.InClusterConfig()
	if err != nil {
		slog.Error("reading the in-cluster config", "err", err.Error())
		return 1
	}
	kc, err := newKube(cfg, logger)
	if err != nil {
		slog.Error("building the Kubernetes clients", "err", err.Error())
		return 1
	}

	// One Metrics serves the page and takes what the reconciler and the responder tell it.
	metrics := operator.NewMetrics()
	r := newReconciler(kc, metrics)

	// The informers of the podserve namespace (P05 T22): the loop's, and the ones the servers read.
	informers := newInformers(kc)

	// Everything below serves until ctx ends; the first server that fails for its own reasons ends
	// the process non-zero.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failed := make(chan error, 5)

	// The TCP forwarder on :8080 (D12): each connection reads the Gateway's address from the
	// informers' cache (P05 T22), so the relay follows the load balancer the Gateway points at.
	forward, err := net.Listen("tcp", fmt.Sprintf(":%d", platform.ForwardPort))
	if err != nil {
		slog.Error("listening on the forwarder port", "err", err.Error())
		return 1
	}
	go func() {
		if err := operator.Forward(ctx, forward, gatewayTarget(ctx, informers), slog.Default()); err != nil {
			failed <- err
		}
	}()

	// The HTTP responder on :8081 (D19), behind the catch-all route and the pod's probes.
	responder := &http.Server{
		Addr:              fmt.Sprintf(":%d", platform.RespondPort),
		Handler:           newResponder(ctx, informers, r, metrics),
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

	// The same responder on the pool's port :8000 (v0.4, P06 D16), for the models whose pool the
	// operator's pod stands in: its answers say "pool", and each one tells the reconciler that the pool
	// answered through this pod.
	poolResponder := &http.Server{
		Addr:              fmt.Sprintf(":%d", platform.ServingPort),
		Handler:           newPoolResponder(ctx, informers, r, metrics),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := poolResponder.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()
	go func() {
		<-ctx.Done()
		_ = poolResponder.Shutdown(context.Background())
	}()

	// The metrics page on :8082 (v0.3, P05 D10), scraped by the install's PodMonitoring. Never on
	// the responder's port, which the catch-all route opens to the VPC.
	metricsServer := &http.Server{
		Addr:              fmt.Sprintf(":%d", platform.MetricsPort),
		Handler:           operator.MetricsHandler(metrics),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()
	go func() {
		<-ctx.Done()
		_ = metricsServer.Shutdown(context.Background())
	}()

	// The reconcile loop (D7).
	go func() {
		if err := operator.Run(ctx, r, informers); err != nil {
			failed <- err
		}
	}()

	slog.Info("podserve operator started",
		"version", r.Version, "namespace", platform.Namespace,
		"forwardPort", platform.ForwardPort, "respondPort", platform.RespondPort,
		"poolPort", platform.ServingPort, "metricsPort", platform.MetricsPort, "pod", r.PodName)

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

// newReconciler is the reconciler the binary runs, which tells metrics what it does.
func newReconciler(kc *kube.Client, metrics *operator.Metrics) *operator.Reconciler {
	return &operator.Reconciler{
		Kube:    kc,
		GCP:     gcp.New(),
		Hubs:    func(token string) modelservice.Hub { return hf.New(token) },
		Prober:  operator.HTTPProber(&http.Client{}),
		Clock:   realClock{},
		Version: buildVersion(),

		// The v0.3 parts (P05): what reads the serving pods' metrics, so a model with
		// minReplicas 0 can go to sleep, and what the page of its own shows it.
		PodMetrics: &kube.HTTPPodMetrics{},
		Recorder:   metrics,

		// The v0.4 parts (P06): the operator's own pod, which the label pool's labels go on (D16), and
		// what asks the model pods' launchers for their reports and drains them (D13, D16).
		PodName:   os.Getenv("POD_NAME"),
		Launchers: &kube.HTTPLaunchers{},

		// The v0.6 part (P08, D-114): what sends a base's pods the adapters they are to hold.
		Syncer: &kube.HTTPLaunchers{},
	}
}

// cacheWait is how long a request waits for a cache that the informers haven't filled yet
// (operator.md "Runtime"): while the pod starts the caches are empty, and only GET / needs none.
const cacheWait = 5 * time.Second

// newInformers are the informers of the podserve namespace: the loop's, and the ones the servers
// read (P05 T22). It asks for the two the servers read itself, since a factory starts only the
// informers it was asked for before Start, and run builds the servers in goroutines that race with
// the loop's Start. run passes this one factory to operator.Run, the responder and the forwarder.
func newInformers(kc *kube.Client) dynamicinformer.DynamicSharedInformerFactory {
	informers := dynamicinformer.NewFilteredDynamicSharedInformerFactory(kc.Dynamic, 0, platform.Namespace, nil)
	informers.ForResource(kube.ModelServices).Informer()
	informers.ForResource(kube.Gateways).Informer()
	// v0.6: the Adapters, which the responder reads (D19). The resource is always there: `podserve
	// init` installs it, as it does ModelCache, before an operator of this version can run.
	informers.ForResource(kube.Adapters).Informer()
	return informers
}

// cacheReady says whether the informer's cache is there to read, waiting for it as operator.md
// "Runtime" says: at most cacheWait, and no longer than ctx. A cache the wait didn't bring is one
// WARN with the resource's name, and the servers answer as if there were nothing: no models, and no
// address. One helper serves both.
func cacheReady(ctx context.Context, informer cache.SharedIndexInformer, resource string) bool {
	if informer.HasSynced() {
		return true
	}
	syncCtx, cancel := context.WithTimeout(ctx, cacheWait)
	defer cancel()
	if !cache.WaitForCacheSync(syncCtx.Done(), informer.HasSynced) {
		slog.Warn("cache missing", "resource", resource)
		return false
	}
	return true
}

// newResponder is the handler on :8081: a request for an asleep or going-idle model is told to the
// reconciler, which wakes it or cancels its sleep, and every answer about a model is counted. The
// models come from the informers' cache (P05 T22), not from the API.
func newResponder(ctx context.Context, informers dynamicinformer.DynamicSharedInformerFactory,
	r *operator.Reconciler, metrics *operator.Metrics,
) http.Handler {
	return operator.Responder(models(ctx, informers),
		operator.WithAdapters(adapters(ctx, informers)),
		operator.OnRequest(r.Requested),
		operator.OnAnswer(metrics.Answered))
}

// newPoolResponder is the handler on the pool's port :8000 (v0.4, P06 D16): newResponder's, marked as the
// pool's, and each request it answers about a deployed model is recorded as an answer through that model's
// pool (Reconciler.PoolAnswered), which the sleep's wait reads.
func newPoolResponder(ctx context.Context, informers dynamicinformer.DynamicSharedInformerFactory,
	r *operator.Reconciler, metrics *operator.Metrics,
) http.Handler {
	return operator.Responder(models(ctx, informers),
		operator.ForPool(),
		operator.WithAdapters(adapters(ctx, informers)),
		operator.OnRequest(r.Requested),
		operator.OnAnswer(metrics.Answered),
		operator.OnPool(r.PoolAnswered))
}

// gatewayTarget is what the forwarder relays to: the Gateway's first status address on port 80, or
// "" while there is none (D12). The Gateway comes from the informers' cache (P05 T22), which the
// loop keeps, not from the API again for each connection.
func gatewayTarget(ctx context.Context, informers dynamicinformer.DynamicSharedInformerFactory) func() string {
	informer := informers.ForResource(kube.Gateways).Informer()
	return func() string {
		if !cacheReady(ctx, informer, kube.Gateways.Resource) {
			return ""
		}
		obj, found, err := informer.GetStore().GetByKey(platform.Namespace + "/" + platform.GatewayName)
		if err != nil || !found {
			return ""
		}
		gw, ok := obj.(*unstructured.Unstructured)
		if !ok {
			return ""
		}
		if addr := kube.AddressOf(gw); addr != "" {
			return addr + ":80"
		}
		return ""
	}
}

// models is what the responder knows (D19): every ModelService in the informers' cache, as its name,
// served name, phase, reason, the start under way and its creation time. The cache is the loop's
// (P05 T22), so a client's request makes no Kubernetes API request. A cache that hasn't come is
// answered as no models at all, and an object that can't be converted is logged and left out. A
// store's objects are shared: none of them is changed. They come sorted by name: a store has no order, and
// of two models with one served name the responder takes the first.
func models(ctx context.Context, informers dynamicinformer.DynamicSharedInformerFactory) func() []operator.Model {
	informer := informers.ForResource(kube.ModelServices).Informer()
	return func() []operator.Model {
		if !cacheReady(ctx, informer, kube.ModelServices.Resource) {
			return nil
		}
		items := informer.GetStore().List()
		out := make([]operator.Model, 0, len(items))
		for _, item := range items {
			u, ok := item.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			ms, err := kube.AsModelService(u)
			if err != nil {
				slog.Warn("reading a cached modelservice", "model", u.GetName(), "err", err.Error())
				continue
			}
			served := ms.Spec.ServedModelName
			if served == "" {
				served = strings.TrimPrefix(ms.Spec.Model.Source, "hf://")
			}
			// The start under way: its kind while it hasn't ended with the model Ready.
			var start v1alpha1.StartKind
			if ls := ms.Status.LastStart; ls != nil && ls.ReadyAt == nil {
				start = ls.Kind
			}
			out = append(out, operator.Model{
				Name:       ms.Name,
				ServedName: served,
				Phase:      ms.Status.Phase,
				Reason:     ms.Status.Reason,
				Start:      start,
				Created:    ms.CreationTimestamp.Time,
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return out
	}
}

// adapters is what the responder knows of the Adapters (v0.6, D19): every Adapter in the informers'
// cache, as its name, served name, base, phase, reason and creation time, as models() knows the
// ModelServices. An Adapter whose spec.servedModelName is empty serves its repo id. The cache is the
// loop's, so a client's request makes no Kubernetes API request; a cache that hasn't come, or an
// object that can't be converted, is answered as no adapters at all, or logged and left out. They come
// sorted by name: a store has no order, and of two adapters with one served name the responder takes
// the first.
func adapters(ctx context.Context, informers dynamicinformer.DynamicSharedInformerFactory) func() []operator.Adapter {
	informer := informers.ForResource(kube.Adapters).Informer()
	return func() []operator.Adapter {
		if !cacheReady(ctx, informer, kube.Adapters.Resource) {
			return nil
		}
		items := informer.GetStore().List()
		out := make([]operator.Adapter, 0, len(items))
		for _, item := range items {
			u, ok := item.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			a, err := kube.AsAdapter(u)
			if err != nil {
				slog.Warn("reading a cached adapter", "adapter", u.GetName(), "err", err.Error())
				continue
			}
			served := a.Spec.ServedModelName
			if served == "" {
				served = strings.TrimPrefix(a.Spec.Source, "hf://")
			}
			out = append(out, operator.Adapter{
				Name:       a.Name,
				ServedName: served,
				Base:       a.Spec.Base,
				Phase:      a.Status.Phase,
				Reason:     a.Status.Reason,
				Created:    a.CreationTimestamp.Time,
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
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
