package gcp

// Parked spine test (P03 T10) for P03 T13: `git mv` it to pkg/gcp/gcp_test.go, unchanged.
// pkg/gcp's three calls (docs/design/operator.md "Google APIs", D9, D16) against a local server that
// answers with the responses recorded live in P03 T9 (testdata/gcp/). The latest scale-up result
// joined to the pod's decisions by eventId decides the cause: an errorMsg gives its kind and zone, a
// result without one (the scale-up worked) gives Cause{}.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	token      = "fake-access-token-never-logged"
	quotaPod   = "qwen3-8b-68496b54d4-5gcgc"
	stockPod   = "qwen3-8b-598cd857fb-5ws2p"
	project    = "my-gcp-project"
	secretName = "projects/my-gcp-project/secrets/podserve-hf-token"
)

type server struct {
	t          *testing.T
	mu         sync.Mutex
	tokenCalls int
	logBodies  []map[string]any
	logEntries []json.RawMessage // a recorded entries:list response's entries; nil fails every request
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case r.URL.Path == "/token":
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing Metadata-Flavor", http.StatusForbidden)
			return
		}
		s.tokenCalls++
		_, _ = io.WriteString(w, `{"access_token":"`+token+`","expires_in":3573,"token_type":"Bearer"}`)
	case r.Header.Get("Authorization") != "Bearer "+token:
		http.Error(w, "no token", http.StatusUnauthorized)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/"+secretName+"/versions/latest:access":
		_, _ = io.WriteString(w, `{"name":"x","payload":{"data":"`+base64.StdEncoding.EncodeToString([]byte("hf_secret_value"))+`"}}`)
	case r.Method == http.MethodGet && r.URL.Path == "/v1/projects/my-gcp-project/secrets/empty/versions/latest:access":
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write(read(s.t, "../../testdata/gcp/secretmanager-access-no-version.json"))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/projects/my-gcp-project/secrets/forbidden/"):
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":403,"message":"Permission denied","status":"PERMISSION_DENIED"}}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v2/entries:list":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.logBodies = append(s.logBodies, body)
		if s.logEntries == nil {
			http.Error(w, "no recording", http.StatusBadRequest)
			return
		}
		// Like Cloud Logging: the filter's time window applies, then the result is paged (here in
		// two pages joined by nextPageToken "page-2").
		filter, _ := body["filter"].(string)
		m := window.FindStringSubmatch(filter)
		if m == nil {
			http.Error(w, "no time window in the filter", http.StatusBadRequest)
			return
		}
		var in []json.RawMessage
		for _, e := range s.logEntries {
			var ts struct {
				Timestamp string `json:"timestamp"`
			}
			_ = json.Unmarshal(e, &ts)
			at, _ := time.Parse(time.RFC3339Nano, ts.Timestamp)
			from, _ := time.Parse(time.RFC3339, m[1])
			to, _ := time.Parse(time.RFC3339, m[2])
			if !at.Before(from) && !at.After(to) {
				in = append(in, e)
			}
		}
		half := len(in) / 2
		var resp []byte
		switch page, _ := body["pageToken"].(string); page {
		case "":
			resp, _ = json.Marshal(map[string]any{"entries": in[:half], "nextPageToken": "page-2"})
		case "page-2":
			resp, _ = json.Marshal(map[string]any{"entries": in[half:]})
		default:
			http.Error(w, "unknown page", http.StatusBadRequest)
			return
		}
		_, _ = w.Write(resp)
	default:
		http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusTeapot)
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var window = regexp.MustCompile(`timestamp>="([^"]+)" AND timestamp<="([^"]+)"`)

// recorded reads a recorded entries:list response's entries.
func recorded(t *testing.T, path string) []json.RawMessage {
	t.Helper()
	var d struct {
		Entries []json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(read(t, path), &d); err != nil {
		t.Fatal(err)
	}
	return d.Entries
}

func newClient(t *testing.T, s *server) (*Client, *time.Time) {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	c := New()
	c.HTTP = srv.Client()
	c.MetadataURL = srv.URL + "/token"
	c.SecretManagerURL = srv.URL
	c.LoggingURL = srv.URL
	c.now = func() time.Time { return now }
	return c, &now
}

func TestNewUsesTheRealEndpoints(t *testing.T) {
	c := New()
	if c.MetadataURL != MetadataURL || c.SecretManagerURL != SecretManagerURL || c.LoggingURL != LoggingURL || c.HTTP == nil {
		t.Errorf("New: got %+v", c)
	}
}

func TestTokenIsCachedUntilAMinuteBeforeItExpires(t *testing.T) {
	s := &server{t: t}
	c, now := newClient(t, s)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		got, err := c.Token(ctx)
		if err != nil || got != token {
			t.Fatalf("token: got %q, %v", got, err)
		}
	}
	if s.tokenCalls != 1 {
		t.Errorf("three Token calls within its lifetime: want 1 metadata request, got %d", s.tokenCalls)
	}
	*now = now.Add(3573*time.Second - 61*time.Second)
	_, _ = c.Token(ctx)
	if s.tokenCalls != 1 {
		t.Errorf("61 s before expiry: want the cached token, got %d requests", s.tokenCalls)
	}
	*now = now.Add(2 * time.Second)
	_, _ = c.Token(ctx)
	if s.tokenCalls != 2 {
		t.Errorf("59 s before expiry: want a new token, got %d requests", s.tokenCalls)
	}
}

func TestAccessSecret(t *testing.T) {
	s := &server{t: t}
	c, _ := newClient(t, s)
	ctx := context.Background()

	v, found, err := c.AccessSecret(ctx, secretName)
	if err != nil || !found || string(v) != "hf_secret_value" {
		t.Errorf("a secret with a version: got %q, %v, %v", v, found, err)
	}
	v, found, err = c.AccessSecret(ctx, "projects/my-gcp-project/secrets/empty")
	if err != nil || found || v != nil {
		t.Errorf("no version (404, T9): want not found and no error, got %q, %v, %v", v, found, err)
	}
	_, _, err = c.AccessSecret(ctx, "projects/my-gcp-project/secrets/forbidden")
	if err == nil {
		t.Fatal("403: want an error")
	}
	if msg := err.Error(); !strings.Contains(msg, "secret manager") || !strings.Contains(msg, "403") || strings.Contains(msg, token) {
		t.Errorf("403: the error must name the call and the status, never the token: %q", msg)
	}
}

func TestScaleUpCauseQuota(t *testing.T) {
	s := &server{t: t, logEntries: recorded(t, "../../testdata/gcp/logging-autoscaler-quota-exceeded.json")}
	c, _ := newClient(t, s)
	from := time.Date(2026, 11, 19, 4, 0, 0, 0, time.UTC)
	to := time.Date(2026, 11, 19, 5, 0, 0, 0, time.UTC)

	got, err := c.ScaleUpCause(context.Background(), project, ScaleUpEvent{Pod: quotaPod}, from, to)
	if err != nil {
		t.Fatal(err)
	}
	want := Cause{Kind: CauseQuota, MessageID: MsgQuotaExceeded, Zone: "us-central1-a",
		At: time.Date(2026, 11, 19, 4, 35, 23, 327361152, time.UTC)}
	if got != want {
		t.Errorf("P02's quota run:\n got %+v\nwant %+v", got, want)
	}

	if len(s.logBodies) != 2 {
		t.Fatalf("two pages: want 2 requests, got %d", len(s.logBodies))
	}
	first := s.logBodies[0]
	wantFilter := `logName="projects/my-gcp-project/logs/container.googleapis.com%2Fcluster-autoscaler-visibility" AND timestamp>="2026-11-19T04:00:00Z" AND timestamp<="2026-11-19T05:00:00Z"`
	if f, _ := first["filter"].(string); f != wantFilter {
		t.Errorf("filter:\n got %s\nwant %s", f, wantFilter)
	}
	if rn, _ := first["resourceNames"].([]any); len(rn) != 1 || rn[0] != "projects/my-gcp-project" {
		t.Errorf("resourceNames: got %v", first["resourceNames"])
	}
	if first["orderBy"] != "timestamp asc" || first["pageSize"] != float64(1000) {
		t.Errorf("orderBy and pageSize: got %v, %v", first["orderBy"], first["pageSize"])
	}
	if _, ok := first["pageToken"]; ok {
		t.Errorf("the first request carries no pageToken")
	}
	if s.logBodies[1]["pageToken"] != "page-2" {
		t.Errorf("the second request must carry nextPageToken: got %v", s.logBodies[1]["pageToken"])
	}
}

func TestScaleUpCauseOutOfResourcesLatestWins(t *testing.T) {
	s := &server{t: t, logEntries: recorded(t, "../../testdata/gcp/logging-autoscaler-out-of-resources.json")}
	c, _ := newClient(t, s)
	from := time.Date(2026, 11, 29, 13, 38, 0, 0, time.UTC)
	to := time.Date(2026, 11, 29, 13, 46, 0, 0, time.UTC)

	// T7's stockout, while it lasted: three out-of-resources results, in zones c, a and b; the
	// latest is b's.
	got, err := c.ScaleUpCause(context.Background(), project, ScaleUpEvent{Pod: stockPod}, from, to)
	if err != nil {
		t.Fatal(err)
	}
	want := Cause{Kind: CauseOutOfResources, MessageID: MsgOutOfResources, Zone: "us-central1-b",
		At: time.Date(2026, 11, 29, 13, 45, 25, 260298402, time.UTC)}
	if got != want {
		t.Errorf("T7's stockout:\n got %+v\nwant %+v", got, want)
	}

	// The pod's last three scale-ups (13:49-13:52) worked, and clear nothing: the event the cause is
	// for still says why the pod waited (V5).
	got, err = c.ScaleUpCause(context.Background(), project, ScaleUpEvent{Pod: stockPod}, from, time.Date(2026, 11, 29, 13, 53, 0, 0, time.UTC))
	if err != nil || got != want {
		t.Errorf("after the node came: want %+v, got %+v, %v", want, got, err)
	}

	// A pod with no scale-up decision has no cause.
	got, err = c.ScaleUpCause(context.Background(), project, ScaleUpEvent{Pod: "no-such-pod"}, from, to)
	if err != nil || got != (Cause{}) {
		t.Errorf("unknown pod: want Cause{}, got %+v, %v", got, err)
	}
}

func TestScaleUpCauseALaterSuccessClearsIt(t *testing.T) {
	// The quota file's pod qwen3-8b-68496b54d4-tmwsd had two scale-ups, both without an error.
	s := &server{t: t, logEntries: recorded(t, "../../testdata/gcp/logging-autoscaler-quota-exceeded.json")}
	c, _ := newClient(t, s)
	got, err := c.ScaleUpCause(context.Background(), project, ScaleUpEvent{Pod: "qwen3-8b-68496b54d4-tmwsd"},
		time.Date(2026, 11, 19, 4, 0, 0, 0, time.UTC), time.Date(2026, 11, 19, 5, 0, 0, 0, time.UTC))
	if err != nil || got != (Cause{}) {
		t.Errorf("scale-ups that worked: want Cause{}, got %+v, %v", got, err)
	}
}

func TestErrorsNeverCarryTheToken(t *testing.T) {
	s := &server{t: t} // no recording: every logging request fails with 400
	c, _ := newClient(t, s)
	_, err := c.ScaleUpCause(context.Background(), project, ScaleUpEvent{Pod: quotaPod}, time.Now(), time.Now())
	if err == nil {
		t.Fatal("a 400 from Logging: want an error")
	}
	if msg := err.Error(); !strings.Contains(msg, "cloud logging") || !strings.Contains(msg, "400") || strings.Contains(msg, token) {
		t.Errorf("the error must name the call and the status, never the token: %q", msg)
	}
}
