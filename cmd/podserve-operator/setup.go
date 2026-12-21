package main

// setup.go is the part of the operator's start-up a test can call (setup_test.go): its logging, and
// the clients it builds from the in-cluster config (P04 D4). run calls setupLogging before anything
// else, rest.InClusterConfig included, since client-go logs too.

import (
	"fmt"
	"io"
	"log/slog"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"

	"github.com/ryanymt/podserve/pkg/kube"
)

// setupLogging makes every line the operator writes one JSON object on w (docs/design/operator.md,
// "Logs"), with "ts" for the time, and returns the logger it made. It sets that logger as slog's
// default, which the standard library's log package then writes through too (http.Server's errors),
// and as klog's (klog.SetSlogLogger), which client-go logs through.
func setupLogging(w io.Writer) *slog.Logger {
	logger := slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				a.Key = "ts"
			}
			return a
		},
	}))
	slog.SetDefault(logger)
	klog.SetSlogLogger(logger)
	return logger
}

// How many requests a second each of the operator's Kubernetes clients sends, and how many at once after a
// quiet spell (docs/design/operator.md, "Runtime"; P05). client-go's defaults, 5 and 10, are reached by about
// nine Ready models or two starting ones, and every pass then waits its turn. The API server has its own
// fairness limits.
const (
	apiQPS   = 20
	apiBurst = 40
)

// clientConfig is the config both of the operator's clients are built from: a copy of base with
// kube.LogWarnings(log) as its WarningHandler, and apiQPS and apiBurst as its limits.
func clientConfig(base *rest.Config, log *slog.Logger) *rest.Config {
	cfg := rest.CopyConfig(base)
	cfg.WarningHandler = kube.LogWarnings(log)
	cfg.QPS, cfg.Burst = apiQPS, apiBurst
	return cfg
}

// newKube builds the operator's only Kubernetes clients, the dynamic client, the pod-log reader and (v0.4)
// the discovery client, from clientConfig: each copies the config, so a field set after they are built is never used. run
// passes rest.InClusterConfig()'s result, and builds no client of its own.
func newKube(base *rest.Config, log *slog.Logger) (*kube.Client, error) {
	cfg := clientConfig(base, log)
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building the dynamic client: %w", err)
	}
	logs, err := kube.NewLogReader(cfg)
	if err != nil {
		return nil, fmt.Errorf("building the log reader: %w", err)
	}
	// v0.4: whether the cluster serves CapacityBuffers (the warm node) and ModelCaches (P06 D6, D13).
	disc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building the discovery client: %w", err)
	}
	return &kube.Client{Dynamic: dyn, Logs: logs, Discovery: disc}, nil
}
