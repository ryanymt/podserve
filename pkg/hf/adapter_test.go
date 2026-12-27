package hf_test

// Spine test (P08 T2) for T4: `git mv` it to pkg/hf/adapter_test.go, unchanged. An httptest server plays the Hub
// for LoRA adapters from the recordings in testdata/hf; what the client returns must equal what
// internal/hffixture, an independent implementation of pkg/hf/types.go's AdapterReader, derives from them.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/profile"
)

var _ hf.AdapterReader = (*hf.Client)(nil)

const (
	askdafa  = "koiralasmn/askdafa-qwen3-8b-lora"
	adapterH = "hensmth/Llama-3.1-8B-Instruct-NullSpace-LoRA-GRPO"
)

// adapterHub serves recordings, and lets a test change one.
type adapterHub struct {
	mu          sync.Mutex
	t           *testing.T
	repos       map[string]*hffixture.Fixture
	info        map[string]string // a repo's model info, in place of its recording's
	config      string            // adapter_config.json, in place of the recording's
	weights     []byte            // adapter_model.safetensors, in place of one made from the recorded header
	status      map[string]int    // the status to answer, by the path's end
	ignoreRange bool
	requests    []string // "PATH" or "PATH RANGE"
	auth        map[string]bool
	sent        int64 // bytes of adapter_model.safetensors written
}

func newAdapterHub(t *testing.T) (*adapterHub, *httptest.Server) {
	h := &adapterHub{t: t, repos: map[string]*hffixture.Fixture{}, info: map[string]string{}, status: map[string]int{}, auth: map[string]bool{}}
	repos, err := hffixture.Repos()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repos {
		if h.repos[r], err = hffixture.Load(r); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, srv
}

// safetensors is a file with this header, and some weights after it.
func safetensors(header []byte) []byte {
	b := binary.LittleEndian.AppendUint64(nil, uint64(len(header)))
	b = append(b, header...)
	return append(b, make([]byte, 1000)...)
}

// recordedWeights gives the recorded header the fields the recorder drops.
func (h *adapterHub) recordedWeights(f *hffixture.Fixture) []byte {
	var tensors map[string]map[string]any
	if err := json.Unmarshal(f.AdapterHeader, &tensors); err != nil {
		h.t.Error(err)
	}
	for _, t := range tensors {
		t["data_offsets"] = []int{0, 4}
	}
	tensors["__metadata__"] = map[string]any{"format": "pt"}
	b, _ := json.Marshal(tensors)
	return safetensors(b)
}

func (h *adapterHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	req := r.URL.Path
	if rng := r.Header.Get("Range"); rng != "" {
		req += " " + rng
	}
	h.requests = append(h.requests, req)
	h.auth[r.Header.Get("Authorization")] = true
	for end, status := range h.status {
		if strings.HasSuffix(r.URL.Path, end) {
			w.WriteHeader(status)
			return
		}
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	case len(parts) == 6 && parts[0] == "api" && parts[4] == "revision":
		repo := parts[2] + "/" + parts[3]
		if info, ok := h.info[repo]; ok {
			w.Write([]byte(info))
			return
		}
		f, ok := h.repos[repo]
		if !ok || (parts[5] != "main" && parts[5] != f.Info.SHA) {
			http.NotFound(w, r)
			return
		}
		w.Write(f.InfoJSON)
	case len(parts) == 5 && parts[2] == "resolve":
		f, ok := h.repos[parts[0]+"/"+parts[1]]
		if !ok || parts[3] != f.Info.SHA {
			http.NotFound(w, r)
			return
		}
		switch parts[4] {
		case "adapter_config.json":
			if h.config != "" {
				w.Write([]byte(h.config))
				return
			}
			w.Write(f.AdapterConfigJSON)
		case "adapter_model.safetensors":
			h.serveWeights(w, r, f)
		default:
			h.t.Errorf("unexpected request for %s", r.URL.Path)
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func (h *adapterHub) serveWeights(w http.ResponseWriter, r *http.Request, f *hffixture.Fixture) {
	b := h.weights
	if b == nil {
		b = h.recordedWeights(f)
	}
	from, to, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Range"), "bytes="), "-")
	first, err1 := strconv.Atoi(from)
	last, err2 := strconv.Atoi(to)
	if !ok || err1 != nil || err2 != nil {
		h.t.Errorf("the weights were requested without a range (%q)", r.Header.Get("Range"))
	}
	if h.ignoreRange { // the whole file, 200: the header and then weights without end, up to 256 MiB
		w.WriteHeader(http.StatusOK)
		n, _ := w.Write(b)
		h.sent += int64(n)
		for chunk := make([]byte, 1<<20); h.sent < 256<<20; {
			n, err := w.Write(chunk)
			if h.sent += int64(n); err != nil {
				return
			}
		}
		return
	}
	if first >= len(b) {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	last = min(last, len(b)-1)
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", first, last, len(b)))
	w.WriteHeader(http.StatusPartialContent)
	w.Write(b[first : last+1])
}

func adapterClient(srv *httptest.Server, token string) *hf.Client {
	return &hf.Client{BaseURL: srv.URL, Token: token, HTTP: srv.Client()}
}

func TestEveryRecordedAdapterMatchesTheReference(t *testing.T) {
	h, srv := newAdapterHub(t)
	adapters := 0
	for repo, f := range h.repos {
		if f.AdapterConfigJSON == nil {
			continue
		}
		adapters++
		want, err := f.Adapter(false)
		if err != nil {
			t.Fatal(err)
		}
		got, err := adapterClient(srv, "").Adapter(context.Background(), repo, "main")
		if err != nil {
			t.Errorf("%s: %v", repo, err)
			continue
		}
		if len(got.Tensors) == 0 || !reflect.DeepEqual(got, want) {
			got.Tensors, want.Tensors = nil, nil
			t.Errorf("%s (tensors left out)\n got: %+v %+v\nwant: %+v %+v", repo, got, got.Config, want, want.Config)
		}
	}
	if adapters < 6 {
		t.Errorf("%d recorded adapters, want D13's six", adapters)
	}
}

func TestAdapterRequests(t *testing.T) {
	h, srv := newAdapterHub(t)
	sha := h.repos[adapterH].Info.SHA
	n := 0
	for i, b := range h.recordedWeights(h.repos[adapterH])[:8] {
		n |= int(b) << (8 * i)
	}
	if _, err := adapterClient(srv, "tok").Adapter(context.Background(), adapterH, "main"); err != nil {
		t.Fatal(err)
	}
	file := "/" + adapterH + "/resolve/" + sha + "/"
	want := []string{
		"/api/models/" + adapterH + "/revision/main",
		file + "adapter_config.json",
		file + "adapter_model.safetensors bytes=0-7",
		file + "adapter_model.safetensors bytes=8-" + strconv.Itoa(7+n),
		"/api/models/unsloth/Meta-Llama-3.1-8B-Instruct/revision/main",
	}
	if !reflect.DeepEqual(h.requests, want) {
		t.Errorf("requests\n got: %s\nwant: %s", strings.Join(h.requests, "\n      "), strings.Join(want, "\n      "))
	}
	if !reflect.DeepEqual(h.auth, map[string]bool{"Bearer tok": true}) {
		t.Errorf("Authorization headers: %v, want the token on every request", h.auth)
	}
}

// infoOf is a model info with these fields.
func infoOf(repo, sha, gated, base string, files ...string) string {
	var siblings []string
	for _, f := range files {
		siblings = append(siblings, fmt.Sprintf(`{"rfilename": %q, "size": 7}`, f))
	}
	return fmt.Sprintf(`{"id": %q, "sha": %q, "gated": %s, "cardData": {"license": "mit", "base_model": %s}, "siblings": [%s]}`,
		repo, sha, gated, base, strings.Join(siblings, ","))
}

func TestAdapterStopsEarly(t *testing.T) {
	h, srv := newAdapterHub(t)
	sha := h.repos[askdafa].Info.SHA
	for name, c := range map[string]struct {
		info     string
		token    string
		requests int
	}{
		"gated without a token":        {infoOf(askdafa, sha, `"manual"`, `"Q/b"`, "adapter_config.json", "adapter_model.safetensors"), "", 1},
		"gated with one":               {infoOf(askdafa, sha, `"auto"`, `"Q/b"`, "adapter_config.json", "adapter_model.safetensors"), "tok", 5},
		"no adapter_config.json":       {infoOf(askdafa, sha, `false`, `"Q/b"`, "config.json", "old/adapter_config.json", "adapter_model.safetensors"), "", 1},
		"no adapter_model.safetensors": {infoOf(askdafa, sha, `false`, `"Q/b"`, "adapter_config.json", "adapter_model.bin", "x/adapter_model.safetensors"), "", 3},
	} {
		h.info, h.requests = map[string]string{askdafa: c.info}, nil
		a, err := adapterClient(srv, c.token).Adapter(context.Background(), askdafa, "main")
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(h.requests) != c.requests {
			t.Errorf("%s: requests %v, want %d", name, h.requests, c.requests)
		}
		if (a.Config != nil) != (c.requests > 1) || (a.Tensors != nil) != (c.requests == 5) {
			t.Errorf("%s: config %+v, %d tensors", name, a.Config, len(a.Tensors))
		}
		if a.Repo != askdafa || a.Revision != sha || a.License != "mit" || !reflect.DeepEqual(a.CardBase, []string{"Q/b"}) || len(a.Files) < 2 {
			t.Errorf("%s: %+v", name, a)
		}
	}
}

func TestAdapterConfigFields(t *testing.T) {
	h, srv := newAdapterHub(t)
	for name, c := range map[string]struct {
		json string
		want profile.AdapterConfig
	}{
		"nulls": {`{"peft_type": null, "r": null, "lora_alpha": null, "rank_pattern": null, "base_model_name_or_path": null, "bias": null,
			"modules_to_save": null, "init_lora_weights": null, "target_modules": null, "use_dora": null}`,
			profile.AdapterConfig{Missing: []string{"r", "lora_alpha", "target_modules"}}},
		"empty": {`{}`, profile.AdapterConfig{Missing: []string{"r", "lora_alpha", "target_modules"}}},
		"everything": {`{"peft_type": "LORA", "r": 8, "lora_alpha": 12.5, "rank_pattern": {"q_proj": 64, "v_proj": "x"}, "base_model_name_or_path": "/data/m",
			"bias": "all", "modules_to_save": ["lm_head", 3], "init_lora_weights": "pissa", "target_modules": "all-linear", "use_dora": true}`,
			profile.AdapterConfig{PeftType: "LORA", R: 8, LoraAlpha: 12.5, RankPattern: map[string]int{"q_proj": 64, "v_proj": 0}, BaseModel: "/data/m", Bias: "all",
				ModulesToSave: []string{"lm_head"}, InitWeights: "pissa", Set: []string{"base_model_name_or_path", "bias", "init_lora_weights", "lora_alpha",
					"modules_to_save", "peft_type", "r", "rank_pattern", "target_modules", "use_dora"}}},
		"what Python takes as false": {`{"peft_type": "", "r": 0, "lora_alpha": 0.0, "rank_pattern": {}, "modules_to_save": [], "init_lora_weights": true,
			"target_modules": [], "use_dora": false, "loftq_config": {"a": null}}`,
			profile.AdapterConfig{Set: []string{"init_lora_weights", "loftq_config"}}},
		"other types": {`{"peft_type": 3, "r": "16", "lora_alpha": [1], "rank_pattern": [1], "base_model_name_or_path": {}, "bias": false, "modules_to_save": "lm_head",
			"target_modules": ["q_proj"]}`,
			profile.AdapterConfig{Set: []string{"lora_alpha", "modules_to_save", "peft_type", "r", "rank_pattern", "target_modules"}}},
	} {
		h.config = c.json
		a, err := adapterClient(srv, "").Adapter(context.Background(), askdafa, "main")
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !reflect.DeepEqual(*a.Config, c.want) {
			t.Errorf("%s\n got: %+v\nwant: %+v", name, *a.Config, c.want)
		}
	}
}

func TestCardBaseAndTheOneHop(t *testing.T) {
	h, srv := newAdapterHub(t)
	sha := h.repos[askdafa].Info.SHA
	const hop = "/api/models/some/copy/revision/main"
	for name, c := range map[string]struct {
		base, config string // the card's base_model; the config's base_model_name_or_path
		copyCard     string // some/copy's base_model, "" for a repo that doesn't exist
		copyStatus   int
		card, named  []string
		hops         bool
		fails        bool
	}{
		"a list":                   {base: `["a/b", 4, "", "c/d"]`, config: "some/copy", copyCard: `"the/original"`, card: []string{"a/b", "c/d"}, named: []string{"the/original"}, hops: true},
		"no card":                  {base: `null`, config: "some/copy", copyCard: `["x/y", "z/w"]`, named: []string{"x/y", "z/w"}, hops: true},
		"a path, so the card":      {base: `"some/copy"`, config: "/home/me/copy", copyCard: `"the/original"`, card: []string{"some/copy"}, named: []string{"the/original"}, hops: true},
		"neither is a repo id":     {base: `"my model"`, config: "./copy", card: []string{"my model"}},
		"nothing named":            {base: `""`, config: ""},
		"the base is gone":         {base: `null`, config: "some/copy", hops: true},
		"the base is private":      {base: `null`, config: "some/copy", copyStatus: 401, hops: true},
		"the base is refused":      {base: `null`, config: "some/copy", copyStatus: 403, hops: true},
		"the hub is broken there":  {base: `null`, config: "some/copy", copyStatus: 500, hops: true, fails: true},
		"the base's card has none": {base: `null`, config: "some/copy", copyCard: `null`, hops: true},
	} {
		h.info = map[string]string{askdafa: infoOf(askdafa, sha, "false", c.base, "adapter_config.json")}
		if c.copyCard != "" {
			h.info["some/copy"] = infoOf("some/copy", "abc", "false", c.copyCard, "config.json")
		}
		h.config = fmt.Sprintf(`{"base_model_name_or_path": %q}`, c.config)
		h.status, h.requests = map[string]int{}, nil
		if c.copyStatus != 0 {
			h.status[hop] = c.copyStatus
		}
		a, err := adapterClient(srv, "").Adapter(context.Background(), askdafa, "main")
		if (err != nil) != c.fails {
			t.Errorf("%s: error %v", name, err)
		}
		if err == nil && (!reflect.DeepEqual(a.CardBase, c.card) || !reflect.DeepEqual(a.NamedBaseCard, c.named)) {
			t.Errorf("%s: card %q, named base's card %q; want %q and %q", name, a.CardBase, a.NamedBaseCard, c.card, c.named)
		}
		want := 2
		if c.hops {
			want = 3
		}
		if len(h.requests) != want || c.hops && h.requests[2] != hop {
			t.Errorf("%s: requests %v", name, h.requests)
		}
	}
}

func TestHeaderIsBounded(t *testing.T) {
	h, srv := newAdapterHub(t)
	h.ignoreRange = true
	want, err := h.repos[askdafa].Adapter(false)
	if err != nil {
		t.Fatal(err)
	}
	a, err := adapterClient(srv, "").Adapter(context.Background(), askdafa, "main")
	if err != nil || !reflect.DeepEqual(a.Tensors, want.Tensors) {
		t.Errorf("a server that ignores the range: %d tensors, err %v; want %d", len(a.Tensors), err, len(want.Tensors))
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.sent >= 128<<20 { // two answers; the kernel's buffers take a few MiB of each
		t.Errorf("the client read on through the weights: the server wrote %d MiB", h.sent>>20)
	}
}

func TestUnreadableAdapterFiles(t *testing.T) {
	h, srv := newAdapterHub(t)
	length := func(n uint64) []byte { return append(binary.LittleEndian.AppendUint64(nil, n), make([]byte, 64)...) }
	refusal := func(name, message string) {
		t.Helper()
		h.requests = nil
		_, err := adapterClient(srv, "").Adapter(context.Background(), askdafa, "main")
		var r *profile.Refusal
		if !errors.As(err, &r) || r.Code != profile.InvalidAdapter || r.Message != message {
			t.Errorf("%s: error %v, want INVALID_ADAPTER: %s", name, err, message)
		}
	}
	for name, body := range map[string]string{"not JSON": "<html>", "a list": "[]", "null": "null"} {
		h.config = body
		refusal(name, "adapter_config.json is not a JSON object")
	}
	h.config = ""
	const unreadable = "adapter_model.safetensors has no readable header"
	for name, c := range map[string]struct {
		file    []byte
		message string
	}{
		"5 bytes in all":       {[]byte("short"), unreadable},
		"a header of 0 bytes":  {length(0), "adapter_model.safetensors has a header of 0 bytes; the limit is 4194304"},
		"one byte too many":    {length(4<<20 + 1), "adapter_model.safetensors has a header of 4194305 bytes; the limit is 4194304"},
		"a length above int64": {length(1 << 63), "adapter_model.safetensors has a header of 9223372036854775808 bytes; the limit is 4194304"},
		"shorter than it says": {length(4 << 20), unreadable},
		"not JSON":             {length(64), unreadable},
		"a list":               {safetensors([]byte(`["a"]`)), unreadable},
		"a tensor that isn't":  {safetensors([]byte(`{"a": 5}`)), unreadable},
	} {
		h.weights = c.file
		refusal(name, c.message)
		if strings.Contains(c.message, "limit") && len(h.requests) != 3 {
			t.Errorf("%s: requests %v, want none for the header itself", name, h.requests)
		}
	}
}

func TestAdapterStatuses(t *testing.T) {
	h, srv := newAdapterHub(t)
	get := func(repo string) error {
		_, err := adapterClient(srv, "tok").Adapter(context.Background(), repo, "main")
		return err
	}
	if err := get("no/such-adapter"); !errors.Is(err, hf.ErrNotFound) {
		t.Errorf("a repo that doesn't exist: %v", err)
	}
	for _, file := range []string{"adapter_config.json", "adapter_model.safetensors"} {
		for _, status := range []int{401, 403} {
			h.status = map[string]int{file: status}
			if err := get(askdafa); !errors.Is(err, hf.ErrAccessDenied) {
				t.Errorf("%s answers %d: %v, want ErrAccessDenied", file, status, err)
			}
		}
		h.status = map[string]int{file: 503}
		if err := get(askdafa); err == nil || !strings.Contains(err.Error(), "503") || !strings.Contains(err.Error(), file) {
			t.Errorf("%s answers 503: %v, want an error with the status and the path", file, err)
		}
	}
	h.status = map[string]int{"/revision/main": 500}
	if err := get(askdafa); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("the model info answers 500: %v", err)
	}
}
