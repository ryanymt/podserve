package operator

// probe.go is the readiness probe (D11, docs/design/operator.md "The readiness probe"): one POST
// through the Gateway, no retries, telling the model's own answer from one of the responder's —
// an answer carrying ResponderHeader means the Gateway hasn't routed to the model yet.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync/atomic"

	"github.com/ryanymt/podserve/pkg/platform"
)

// probeBody is the probe request, exactly as operator.md gives it.
type probeBody struct {
	Model     string `json:"model"`
	Prompt    string `json:"prompt"`
	MaxTokens int    `json:"max_tokens"`
}

// HTTPProber is the Prober the binary uses: operator.md "The readiness probe", over client.
// address is the Gateway's address, optionally with :PORT (tests); the request goes to
// http://<address>/v1/completions with Content-Type application/json and the body
// {"model":"<SERVED>","prompt":"ping","max_tokens":1}, with a ProbeTimeout deadline.
func HTTPProber(client *http.Client) Prober {
	return httpProber{client: client}
}

type httpProber struct {
	client *http.Client
}

// Probe sends one request through the Gateway, marked with platform.ProbeHeader so the responder
// doesn't take it for a client's. Reached is true only for HTTP 200 without the responder's header,
// Responder for any answer with it; otherwise Message is RouteNotReady's message, by case.
func (p httpProber) Probe(ctx context.Context, address, servedName string) ProbeResult {
	body, err := json.Marshal(probeBody{Model: servedName, Prompt: "ping", MaxTokens: 1})
	if err != nil {
		return ProbeResult{Message: fmt.Sprintf(MsgTransport, err)}
	}
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"http://"+strings.TrimPrefix(address, "http://")+"/v1/completions", bytes.NewReader(body))
	if err != nil {
		return ProbeResult{Message: fmt.Sprintf(MsgTransport, err)}
	}
	req.Header.Set("Content-Type", "application/json")
	// The operator's mark (v0.3): the responder answers it all the same, but neither wakes a model
	// for it nor counts it.
	req.Header.Set(platform.ProbeHeader, "true")

	// A request that was written to a connection and then got no answer before the deadline was taken by a
	// backend that kept it (v0.4): a timeout. A connection that failed or was refused is not.
	var written atomic.Bool // set by the transport's goroutine
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) { written.Store(info.Err == nil) },
	}))

	resp, err := p.client.Do(req)
	if err != nil {
		return ProbeResult{Timeout: written.Load() && errors.Is(err, context.DeadlineExceeded), Message: fmt.Sprintf(MsgTransport, err)}
	}
	defer drain(resp)

	// Any value of the header means the responder answered; "pool" says it was through the model's pool.
	if values, ok := resp.Header[http.CanonicalHeaderKey(platform.ResponderHeader)]; ok {
		pool := len(values) > 0 && values[0] == platform.ResponderPool
		return ProbeResult{Status: resp.StatusCode, Responder: true, Pool: pool, Message: fmt.Sprintf(MsgResponderHit, resp.StatusCode)}
	}
	if resp.StatusCode == http.StatusOK {
		return ProbeResult{Reached: true, Status: resp.StatusCode}
	}
	return ProbeResult{Status: resp.StatusCode, Message: fmt.Sprintf(MsgOtherStatus, resp.StatusCode)}
}

// drain empties and closes the body so the connection can be reused.
func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}
