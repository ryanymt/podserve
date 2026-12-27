package kube

// launchers.go is how the operator talks to each model pod's launcher on platform.LauncherPort, at the
// pod's IP as PodMetrics reads vLLM (docs/design/platform.md "The launcher"; operator.md "The label pool",
// "ModelCache"; P06 D13, D16): GET /report, POST /drain and POST /undrain and, from v0.6, POST
// /loras/sync. The report's shape is the launcher's own JSON.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/platform"
)

// Report is one launcher's GET /report.
type Report struct {
	EnvHash      string             `json:"envHash"`
	CacheKey     string             `json:"cacheKey"`
	CompileCache ReportCompileCache `json:"compileCache"`
	ReadAhead    ReportReadAhead    `json:"readAhead"`
	Engine       ReportEngine       `json:"engine"`
}

// ReportAdapter is one adapter's part: State is pending, loading, loaded or failed. Error is why it failed, or,
// while it is loaded, why its unload did (docs/design/platform.md, "The launcher and the adapters").
type ReportAdapter struct {
	Name    string  `json:"name"`
	URI     string  `json:"uri"`
	State   string  `json:"state"`
	Bytes   int64   `json:"bytes"`
	Seconds float64 `json:"seconds"`
	Error   string  `json:"error"`
}

// ReportCompileCache is the compile cache's part: State is off, pending, hit, miss, stored, exists,
// not-stored, rejected or error; Error holds the reason for the last three.
type ReportCompileCache struct {
	State   string  `json:"state"`
	Bytes   int64   `json:"bytes"`
	Seconds float64 `json:"seconds"`
	Error   string  `json:"error"`
}

// ReportReadAhead is the read-ahead's part: State is off, running, done, timeout or error.
type ReportReadAhead struct {
	State   string  `json:"state"`
	Files   int64   `json:"files"`
	Bytes   int64   `json:"bytes"`
	Seconds float64 `json:"seconds"`
}

// ReportEngine is vLLM's part: Ready is the start done.
type ReportEngine struct {
	Starts      int  `json:"starts"`
	PID         int  `json:"pid,omitempty"`
	Started     bool `json:"started"`
	Ready       bool `json:"ready"`
	Draining    bool `json:"draining"`
	Terminating bool `json:"terminating"`
}

// PodReport is one pod's report, or why it couldn't be read.
type PodReport struct {
	Pod    string
	Report Report
	// Adapters is the report's "adapters", a LoRA base's only (v0.6, P08; T9 reads it): what the last list the
	// launcher took names, and what the pod still holds, sorted by name; nil from any other pod. It is here and not
	// in Report, which its callers compare.
	Adapters []ReportAdapter
	Err      error
}

// LauncherDeadline bounds one read of every pod's report, or one drain of every pod, as
// PodMetricsDeadline bounds the metrics.
const LauncherDeadline = PodMetricsDeadline

// maxReportBody caps a launcher's report at 1 MiB: the report has no reason to be longer, and a
// launcher that sends more is broken in a way worth an error, not a hang.
const maxReportBody = 1 << 20

// maxSyncAnswer caps a sync's refusal at 1 KiB: the launcher's reasons are short (platform.md), and a
// longer answer than that is worth naming in the error, not quoting.
const maxSyncAnswer = 1 << 10

// HTTPLaunchers asks the launchers over HTTP at each pod's status.podIP and Port (platform.LauncherPort
// when 0), all pods at once under LauncherDeadline. Client nil means http.DefaultClient.
type HTTPLaunchers struct {
	Client *http.Client
	Port   int
}

// launcherCall is what Reports and Drain share: one deadline for all the pods together, so one that
// doesn't answer delays the operator's single worker by LauncherDeadline at most, however many there
// are; the port; and a client of its own, with no proxy and no keep-alives (the transport lives for
// this one call, and the operator calls every few seconds for as long as it runs) that doesn't follow
// redirects (a launcher on the pod's IP has no reason to send one).
func (h *HTTPLaunchers) launcherCall(ctx context.Context) (context.Context, context.CancelFunc, *http.Client, int) {
	ctx, cancel := context.WithTimeout(ctx, LauncherDeadline)
	client := h.Client
	if client == nil {
		client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	}
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	port := h.Port
	if port == 0 {
		port = platform.LauncherPort
	}
	return ctx, cancel, &direct, port
}

// launcherURL is http://<status.podIP>:<port><path>; a pod with no IP yet can't be asked.
func launcherURL(pod unstructured.Unstructured, port int, path string) (string, error) {
	ip, ok, _ := unstructured.NestedString(pod.Object, "status", "podIP")
	if !ok || ip == "" {
		return "", fmt.Errorf("pod %s: no IP yet", pod.GetName())
	}
	return "http://" + net.JoinHostPort(ip, strconv.Itoa(port)) + path, nil
}

// Reports reads GET /report from each pod, in pods' order: a pod with no IP, a transport error, a status
// other than 200 or a body that isn't the report's JSON is that pod's Err.
func (h *HTTPLaunchers) Reports(ctx context.Context, pods []unstructured.Unstructured) []PodReport {
	out := make([]PodReport, len(pods))
	if len(pods) == 0 {
		return out
	}
	ctx, cancel, client, port := h.launcherCall(ctx)
	defer cancel()
	// One goroutine per pod, each writing its own slot: nothing is shared but the client, which is
	// safe for concurrent use, and wg.
	var wg sync.WaitGroup
	for i := range pods {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out[i] = readReport(ctx, client, port, pods[i])
		}(i)
	}
	wg.Wait()
	return out
}

// readReport reads one pod's report. It never blocks past ctx: the deadline covers the body too.
func readReport(ctx context.Context, client *http.Client, port int, pod unstructured.Unstructured) PodReport {
	got := PodReport{Pod: pod.GetName()}
	url, err := launcherURL(pod, port, "/report")
	if err != nil {
		got.Err = err
		return got
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		got.Err = fmt.Errorf("pod %s: %w", pod.GetName(), err)
		return got
	}
	resp, err := client.Do(req)
	if err != nil {
		got.Err = fmt.Errorf("pod %s: %w", pod.GetName(), err)
		return got
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		got.Err = fmt.Errorf("pod %s: HTTP %s", pod.GetName(), resp.Status)
		return got
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReportBody+1))
	if err != nil {
		got.Err = fmt.Errorf("pod %s: %w", pod.GetName(), err)
		return got
	}
	if len(body) > maxReportBody {
		got.Err = fmt.Errorf("pod %s: a report of %d bytes, over the %d one may take", pod.GetName(), len(body), maxReportBody)
		return got
	}
	var r struct {
		Report
		Adapters []ReportAdapter `json:"adapters"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		got.Err = fmt.Errorf("pod %s: %w", pod.GetName(), err)
		return got
	}
	got.Report = r.Report
	// nil when the pod reports no adapters key at all — a pod of a base without spec.lora, or one
	// from before it (v0.6): the operator pushes it nothing (operator.md, step 12). An empty list is
	// a base's pod that holds none.
	got.Adapters = r.Adapters
	return got
}

// Drain sends POST /drain to each pod's launcher (drain true) or POST /undrain (false), and returns the
// first failure, naming its pod; every pod is asked whatever the others answer. A pod with no IP fails.
func (h *HTTPLaunchers) Drain(ctx context.Context, pods []unstructured.Unstructured, drain bool) error {
	if len(pods) == 0 {
		return nil
	}
	path := "/undrain"
	if drain {
		path = "/drain"
	}
	ctx, cancel, client, port := h.launcherCall(ctx)
	defer cancel()
	errs := make([]error, len(pods))
	var wg sync.WaitGroup
	for i := range pods {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = drainPod(ctx, client, port, pods[i], path)
		}(i)
	}
	wg.Wait()
	for _, err := range errs { // the first failure in pods' order, not the first to answer
		if err != nil {
			return err
		}
	}
	return nil
}

// drainPod sends one pod its POST; 200 ok is the only answer the launcher gives on success.
func drainPod(ctx context.Context, client *http.Client, port int, pod unstructured.Unstructured, path string) error {
	url, err := launcherURL(pod, port, path)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return fmt.Errorf("pod %s: %w", pod.GetName(), err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("pod %s: %w", pod.GetName(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("pod %s: HTTP %s", pod.GetName(), resp.Status)
	}
	return nil
}

// SyncAdapters sends POST /loras/sync to each pod's launcher with the list, render.AdapterList's
// JSON, as it is given, and returns the first failure in pods' order, naming its pod; every pod is
// asked whatever the others answer. A pod with no IP fails. It is the operator's AdapterSyncer
// (docs/design/platform.md, "The launcher and the adapters"; operator.md, step 12).
func (h *HTTPLaunchers) SyncAdapters(ctx context.Context, pods []unstructured.Unstructured, list []byte) error {
	if len(pods) == 0 {
		return nil
	}
	ctx, cancel, client, port := h.launcherCall(ctx)
	defer cancel()
	errs := make([]error, len(pods))
	var wg sync.WaitGroup
	for i := range pods {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = syncPod(ctx, client, port, pods[i], list)
		}(i)
	}
	wg.Wait()
	for _, err := range errs { // the first failure in pods' order, not the first to answer
		if err != nil {
			return err
		}
	}
	return nil
}

// syncPod sends one pod its POST; 200 ok is the only answer that takes the list, and any other
// carries the reason the launcher refused it.
func syncPod(ctx context.Context, client *http.Client, port int, pod unstructured.Unstructured, list []byte) error {
	url, err := launcherURL(pod, port, platform.LorasSyncPath)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(list))
	if err != nil {
		return fmt.Errorf("pod %s: %w", pod.GetName(), err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("pod %s: %w", pod.GetName(), err)
	}
	defer resp.Body.Close()
	reason, _ := io.ReadAll(io.LimitReader(resp.Body, maxSyncAnswer))
	if resp.StatusCode != http.StatusOK {
		if len(reason) > 0 {
			return fmt.Errorf("pod %s: HTTP %s: %s", pod.GetName(), resp.Status, bytes.TrimSpace(reason))
		}
		return fmt.Errorf("pod %s: HTTP %s", pod.GetName(), resp.Status)
	}
	return nil
}
