package kube

// podmetrics.go reads vLLM's own metrics from a model's pods, over plain HTTP at each pod's IP, so the
// operator needs no RBAC, no IAM and no metrics pipeline to know whether a model is idle (P05 D5;
// docs/design/operator.md, "Is it idle?").
//
// Spine file (P05 T2): types and the contract; T6 implements the two functions. No new dependency, and
// never prometheus/*, which go.sum lists only because others use it: the parser is a few lines.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/ryanymt/podserve/pkg/platform"
)

// The series that say whether a vLLM pod is busy (vLLM v0.32.0). Each has one line per label set.
const (
	MetricRunning   = "vllm:num_requests_running"
	MetricWaiting   = "vllm:num_requests_waiting"
	MetricSucceeded = "vllm:request_success_total" // a counter, one series per finished_reason
)

// MetricCacheConfig is an info gauge, always 1, whose label CacheTokensLabel is the size of the KV cache in
// tokens, or None (v0.5, P07 D8; the spike's answer 7). It has no model_name label.
const (
	MetricCacheConfig = "vllm:cache_config_info"
	CacheTokensLabel  = "kv_cache_size_tokens"
)

// MetricLoRARequests is a LoRA base's info gauge (v0.6, P08 T1): the adapters its requests use now, in two labels, each
// a list of names joined by commas, "" for none. Its value is a time in seconds, and vLLM keeps every earlier label
// set's series: the one with the highest value is the current one. It has no model_name label.
const (
	MetricLoRARequests = "vllm:lora_requests_info"
	LoRARunningLabel   = "running_lora_adapters"
	LoRAWaitingLabel   = "waiting_lora_adapters"
)

// PodMetricsDeadline is the longest a read of all of a model's pods may take, together.
const PodMetricsDeadline = 2 * time.Second

// Load is what one vLLM metrics page says about its pod.
type Load struct {
	Running   int64 // MetricRunning, summed over its series
	Waiting   int64 // MetricWaiting, summed
	Succeeded int64 // MetricSucceeded, summed
	KVCache   KVCache
}

// KVCache is what a page's MetricCacheConfig line says of the engine's KV cache (v0.5, P07 D8). It never makes a
// page an error: without a line that says it, Known is false.
type KVCache struct {
	Known  bool
	None   bool  // kv_cache_size_tokens="None": the model has no KV cache (K8)
	Tokens int64 // above 0 when Known and not None
}

// PodLoad is one pod's Load, or why it couldn't be read.
type PodLoad struct {
	Pod  string
	Load Load // zero when Err is set
	// Adapters are the names in the current MetricLoRARequests series' two labels, sorted, each once (v0.6; T9); nil
	// without such a series, or with one that can't be read: like KVCache, it never makes a page an error.
	Adapters []string
	Err      error // the pod didn't answer in time, answered other than 200, or its page has no such series
}

// Uses says whether the pod has a request that runs or waits on the adapter (v0.6). The series isn't written again when
// the last request ends, so with nothing running or waiting it says nothing.
func (p PodLoad) Uses(adapter string) bool {
	return p.Load.Running+p.Load.Waiting > 0 && slices.Contains(p.Adapters, adapter)
}

// PodMetrics reads the pods' loads. The operator takes it as an interface, so its tests need no HTTP.
type PodMetrics interface {
	// Read returns one PodLoad per pod, in the order of pods. It never fails as a whole.
	Read(ctx context.Context, pods []unstructured.Unstructured) []PodLoad
}

// HTTPPodMetrics is the real PodMetrics: GET http://<status.podIP>:<Port>/metrics on every pod at once,
// all under one deadline, PodMetricsDeadline, so that one pod that doesn't answer delays the operator's
// single worker by 2 s at most, however many there are. A pod with no IP has an Err and gets no
// request. Redirects aren't followed, and at most 4 MiB of a page is read.
type HTTPPodMetrics struct {
	Client *http.Client // nil: a client of its own, with no proxy
	Port   int          // 0: platform.ServingPort
}

// maxMetricsPage caps a pod's page at 4 MiB: a metrics endpoint has no reason to send more, and a
// pod that does is broken in a way worth an error, not a hang.
const maxMetricsPage = 4 << 20

// Read implements PodMetrics.
func (h *HTTPPodMetrics) Read(ctx context.Context, pods []unstructured.Unstructured) []PodLoad {
	out := make([]PodLoad, len(pods))
	port := h.Port
	if port == 0 {
		port = platform.ServingPort
	}
	// One deadline for all the pods together, so one that doesn't answer delays the operator's
	// single worker by PodMetricsDeadline at most, however many there are.
	ctx, cancel := context.WithTimeout(ctx, PodMetricsDeadline)
	defer cancel()
	// Redirects aren't followed: a pod that answers /metrics with a 302 says so, and nothing at the
	// target of the redirect is this pod's page. The client is copied, never changed in place.
	client := h.Client
	if client == nil {
		// No proxy: the pods are reached directly. No keep-alives: the transport lives for this one
		// read, so an idle connection kept for the next would stay open, with its goroutines, until
		// the process ends — and the operator reads every few seconds, for as long as it runs.
		client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	}
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	// One goroutine per pod, each writing its own slot: nothing is shared but the client, which is
	// safe for concurrent use, and wg.
	var wg sync.WaitGroup
	for i := range pods {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out[i] = readPod(ctx, &direct, port, pods[i])
		}(i)
	}
	wg.Wait()
	return out
}

// readPod reads one pod's page. It never blocks past ctx: the deadline covers the body too.
func readPod(ctx context.Context, client *http.Client, port int, pod unstructured.Unstructured) PodLoad {
	load := PodLoad{Pod: pod.GetName()}
	ip, ok, _ := unstructured.NestedString(pod.Object, "status", "podIP")
	if !ok || ip == "" {
		load.Err = fmt.Errorf("pod %s: no IP yet", pod.GetName())
		return load
	}
	url := "http://" + net.JoinHostPort(ip, strconv.Itoa(port)) + "/metrics"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		load.Err = fmt.Errorf("pod %s: %w", pod.GetName(), err)
		return load
	}
	resp, err := client.Do(req)
	if err != nil {
		load.Err = fmt.Errorf("pod %s: %w", pod.GetName(), err)
		return load
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		load.Err = fmt.Errorf("pod %s: HTTP %s", pod.GetName(), resp.Status)
		return load
	}
	// Read once, read twice: the page feeds the three counted series and, from v0.6, the LoRA gauge.
	page, err := io.ReadAll(io.LimitReader(resp.Body, maxMetricsPage))
	if err != nil {
		load.Err = fmt.Errorf("pod %s: %w", pod.GetName(), err)
		return load
	}
	l, err := ParseLoad(bytes.NewReader(page))
	if err != nil {
		load.Err = fmt.Errorf("pod %s: %w", pod.GetName(), err)
		return load
	}
	load.Load = l
	load.Adapters = loraAdapters(page)
	return load
}

// countedMetrics is the slice the three series are summed into, in Load's field order.
var countedMetrics = [...]string{MetricRunning, MetricWaiting, MetricSucceeded}

// ParseLoad reads a Prometheus text page and sums each of the three series over its label sets. Only
// the exact names count: not vllm:num_requests_waiting_by_reason, nor vllm:request_success_created.
// Comments, blank lines and every other series are skipped. An error when MetricRunning or
// MetricWaiting has no line, or a counted line's value isn't a finite number: such a page can't show
// that the pod is idle. MetricSucceeded may be missing, and is then 0. The KV cache comes from the
// first MetricCacheConfig line whose CacheTokensLabel says it; a line of that name that says nothing,
// or can't be read, is never an error — the idle check needs the rest of the page (v0.5, P07 D8).
func ParseLoad(r io.Reader) (Load, error) {
	var sums [3]float64
	var seen [3]bool
	var kv KVCache
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxMetricsPage) // a label value may be long; the page is capped anyway
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r") // Windows line ends
		name, rest := sampleName(line)
		if name == MetricCacheConfig {
			// The engine's KV cache: the first line that says it counts (P07 D8), whatever comes before
			// or after it that doesn't.
			if k, ok := cacheTokens(rest); ok && !kv.Known {
				kv = k
			}
			continue
		}
		which := -1
		for i, m := range countedMetrics {
			if name == m {
				which = i
				break
			}
		}
		if which < 0 {
			continue // a comment, a blank line, or another series: nothing to check, nothing to sum
		}
		if labels, ok := strings.CutPrefix(rest, "{"); ok {
			end, err := labelsEnd(labels)
			if err != nil {
				return Load{}, fmt.Errorf("%s: %w", name, err)
			}
			rest = labels[end+1:]
		}
		v, err := sampleValue(rest)
		if err != nil {
			return Load{}, fmt.Errorf("%s: %w", name, err)
		}
		sums[which] += v
		seen[which] = true
	}
	if err := sc.Err(); err != nil {
		return Load{}, err
	}
	for i, m := range countedMetrics[:2] { // MetricSucceeded may be missing; the two gauges may not
		if !seen[i] {
			return Load{}, fmt.Errorf("the page has no %s line", m)
		}
	}
	return Load{Running: int64(sums[0]), Waiting: int64(sums[1]), Succeeded: int64(sums[2]), KVCache: kv}, nil
}

// loraAdapters is what a page's MetricLoRARequests says the pod's requests use now (v0.6, P08 T9): the
// names in the two labels of its current series, sorted, each once. The gauge's value is a time, and
// vLLM keeps every earlier label set's series, so the one with the highest value is the current one.
// A series whose labels never close or whose value isn't a number is skipped, and a page without a
// readable series says nothing: like the KV cache, it never makes the page an error.
func loraAdapters(page []byte) []string {
	var names []string
	var best float64
	var have bool
	sc := bufio.NewScanner(bytes.NewReader(page))
	sc.Buffer(make([]byte, 0, 64*1024), maxMetricsPage) // a label value may be long; the page is capped anyway
	for sc.Scan() {
		name, rest := sampleName(strings.TrimSuffix(sc.Text(), "\r"))
		if name != MetricLoRARequests || !strings.HasPrefix(rest, "{") {
			continue // a comment, a blank line, or another series
		}
		labels := rest[1:]
		end, err := labelsEnd(labels)
		if err != nil {
			continue // the gauge always has labels; a line that can't be read says nothing
		}
		v, err := sampleValue(labels[end+1:])
		if err != nil {
			continue
		}
		if have && v <= best {
			continue // an earlier label set's series: the highest value is the current one
		}
		running, _ := labelValue(labels[:end], LoRARunningLabel)
		waiting, _ := labelValue(labels[:end], LoRAWaitingLabel)
		have, best, names = true, v, adapterNames(running, waiting)
	}
	return names
}

// adapterNames is the names in the two label values, each a list of names joined by commas and ""
// for none: sorted, each once. Nothing readable is nil.
func adapterNames(running, waiting string) []string {
	var out []string
	for _, list := range [2]string{running, waiting} {
		for _, name := range strings.Split(list, ",") {
			if name != "" && !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	slices.Sort(out)
	return out
}

// cacheTokens is the KV cache a MetricCacheConfig line tells of, from its CacheTokensLabel label:
// None for "None" (K8), a whole number of tokens above 0 otherwise. No labels, no such label, a block
// that never closes, or a value that is neither — 0, a negative, a fraction, one too large — says
// nothing, and is never an error.
func cacheTokens(rest string) (KVCache, bool) {
	if !strings.HasPrefix(rest, "{") {
		return KVCache{}, false // no labels at all
	}
	v, ok := labelValue(rest[1:], CacheTokensLabel)
	if !ok {
		return KVCache{}, false
	}
	if v == "None" {
		return KVCache{Known: true, None: true}, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return KVCache{}, false
	}
	return KVCache{Known: true, Tokens: n}, true
}

// labelValue is the value of the label called name in a Prometheus label block that starts just past
// its `{`: pairs of `name="value"` between commas, read as pairs because a value may hold `,`, `}`,
// an escaped quote (`\"`), and so another label's name (P07 D8). ok is false when the block ends or is
// malformed, or has no such label.
func labelValue(block, name string) (string, bool) {
	for i := 0; i < len(block); {
		eq := strings.IndexByte(block[i:], '=')
		if eq < 0 {
			return "", false
		}
		label := strings.TrimSpace(block[i : i+eq])
		i += eq + 1
		if i >= len(block) || block[i] != '"' {
			return "", false // the value isn't quoted
		}
		i++
		start := i
		for i < len(block) && block[i] != '"' {
			if block[i] == '\\' {
				i++ // the next character, even a quote, is escaped
			}
			i++
		}
		if i >= len(block) {
			return "", false // the value never ends
		}
		value := block[start:i]
		i++ // the closing quote
		if label == name {
			return value, true
		}
		for i < len(block) && (block[i] == ' ' || block[i] == '\t') {
			i++ // the format's space after a comma
		}
		if i >= len(block) || block[i] != ',' {
			return "", false // the block's end, or a malformed one
		}
		i++
		for i < len(block) && (block[i] == ' ' || block[i] == '\t') {
			i++
		}
	}
	return "", false
}

// sampleName splits a line into the metric name and what follows it: a name runs to the first space,
// tab or `{`. A line of nothing but spaces has no name.
func sampleName(line string) (name, rest string) {
	i := strings.IndexAny(line, " \t{")
	if i < 0 {
		return line, ""
	}
	return line[:i], line[i:]
}

// labelsEnd returns the index of the `}` that closes a label block that starts just past `{`, walking
// the quoted label values instead of trusting the first `}`: a value may hold spaces, braces and
// escaped quotes (`\"`). The block may be empty, so the search starts at its first character.
func labelsEnd(s string) (int, error) {
	for i := 0; i < len(s); {
		switch s[i] {
		case '"':
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' {
					i++ // the next character, even a quote, is escaped
				}
				i++
			}
			if i >= len(s) {
				return 0, errors.New("a label value never ends")
			}
			i++
		case '}':
			return i, nil
		default:
			i++
		}
	}
	return 0, errors.New("the label block never closes")
}

// sampleValue reads "value [timestamp]" the way the text format writes it: the value is a number,
// and a timestamp may follow it. NaN and the infinities say nothing about load, so they are errors.
func sampleValue(s string) (float64, error) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0, errors.New("has no value")
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a number", fields[0])
	}
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("%q is not a finite number", fields[0])
	}
	return v, nil
}
