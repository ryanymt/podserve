package hf_test

// Spine test (P01 T2; v0.5's optional files, P07 T2), parked under testdata/spine/hf/. P07's T4 moves it to
// pkg/hf/ with `git mv`, in place of the one there, unchanged. An httptest server plays the Hugging Face Hub from the recordings in testdata/hf/
// (hack/record-hf-fixture.py); every model hf.Client returns must equal what internal/hffixture
// (an independent implementation of the same contract) derives from the same files.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/hf"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

type fakeHub struct {
	mu       sync.Mutex
	fixtures map[string]*hffixture.Fixture // by repo
	requests []string                      // "AUTH METHOD PATH" ("-" when no Authorization header)
	failInfo int                           // when non-zero, the model-info call returns this status
	failFile map[string]int                // the status to answer for a file of any repo, by its name
	t        *testing.T
}

func newFakeHub(t *testing.T) (*fakeHub, *httptest.Server) {
	h := &fakeHub{fixtures: map[string]*hffixture.Fixture{}, t: t}
	repos, err := hffixture.Repos()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range repos {
		f, err := hffixture.Load(r)
		if err != nil {
			t.Fatal(err)
		}
		h.fixtures[r] = f
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, srv
}

func (h *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		auth = "-"
	}
	h.mu.Lock()
	h.requests = append(h.requests, auth+" "+r.Method+" "+r.URL.Path)
	h.mu.Unlock()

	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	switch {
	// /api/models/ORG/MODEL/revision/REV
	case len(parts) == 6 && parts[0] == "api" && parts[1] == "models" && parts[4] == "revision":
		if h.failInfo != 0 {
			w.WriteHeader(h.failInfo)
			return
		}
		f, ok := h.fixtures[parts[2]+"/"+parts[3]]
		if !ok || (parts[5] != "main" && parts[5] != f.Info.SHA) {
			http.Error(w, `{"error":"Repository not found"}`, http.StatusNotFound)
			return
		}
		if r.URL.Query().Get("blobs") != "true" {
			h.t.Errorf("model-info request without blobs=true: %s", r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(f.InfoJSON)
	// /ORG/MODEL/resolve/SHA/FILE
	// /ORG/MODEL/resolve/SHA/FOLDER/config.json
	case len(parts) >= 5 && parts[2] == "resolve":
		f, ok := h.fixtures[parts[0]+"/"+parts[1]]
		if !ok || parts[3] != f.Info.SHA {
			http.NotFound(w, r)
			return
		}
		name := strings.Join(parts[4:], "/")
		if status := h.failFile[name]; status != 0 {
			w.WriteHeader(status)
			return
		}
		switch name {
		case "config.json":
			if f.ConfigJSON == nil && f.Meta.ConfigStatus == http.StatusNotFound { // recorded: no such file
				http.NotFound(w, r)
				return
			}
			if f.ConfigJSON == nil {
				http.Error(w, "Access to model is restricted", http.StatusUnauthorized)
				return
			}
			w.Write(f.ConfigJSON)
		case "model.safetensors.index.json":
			if f.IndexJSON == nil {
				http.NotFound(w, r)
				return
			}
			w.Write(f.IndexJSON)
		default:
			b, ok := f.Extra[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Write(b)
		}
	default:
		http.NotFound(w, r)
	}
}

func (h *fakeHub) reset() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.requests
	h.requests = nil
	return r
}

func client(srv *httptest.Server, token string) *hf.Client {
	return &hf.Client{BaseURL: srv.URL, HTTP: srv.Client(), Token: token}
}

func TestEveryFixtureMatchesTheReference(t *testing.T) {
	hub, srv := newFakeHub(t)
	c := client(srv, "")
	for repo, f := range hub.fixtures {
		t.Run(repo, func(t *testing.T) {
			hub.reset()
			got, err := c.Model(context.Background(), repo, "main")
			if err != nil {
				t.Fatal(err)
			}
			want, err := f.Model(false)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("model mismatch\n got: %+v\nwant: %+v", got, want)
				if got.Config != nil && want.Config != nil {
					t.Errorf("config\n got: %+v\nwant: %+v", *got.Config, *want.Config)
				}
			}
			reqs := hub.reset()
			if want.Gated && len(reqs) != 1 {
				t.Errorf("a gated model without a token makes one request, the model info; got %v", reqs)
			}
			listed := map[string]bool{}
			for _, file := range want.Files {
				listed[file.Name] = true
			}
			for _, r := range reqs {
				_, name, ok := strings.Cut(r, "/resolve/"+f.Info.SHA+"/")
				if ok && name != "config.json" && !listed[name] {
					t.Errorf("%s requested, which the revision doesn't list", name)
				}
				if !strings.HasPrefix(r, "- ") {
					t.Errorf("sent an Authorization header with no token: %s", r)
				}
			}
		})
	}
}

func TestRevisionBySHA(t *testing.T) {
	hub, srv := newFakeHub(t)
	sha := hub.fixtures["Qwen/Qwen3-8B"].Info.SHA
	got, err := client(srv, "").Model(context.Background(), "Qwen/Qwen3-8B", sha)
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != sha || got.Config == nil {
		t.Errorf("revision %q config %v", got.Revision, got.Config)
	}
}

func TestTokenIsSentOnEveryRequest(t *testing.T) {
	hub, srv := newFakeHub(t)
	if _, err := client(srv, "hf_test").Model(context.Background(), "Qwen/Qwen3-8B", "main"); err != nil {
		t.Fatal(err)
	}
	reqs := hub.reset()
	if len(reqs) < 3 { // info, config, index
		t.Fatalf("want at least 3 requests, got %v", reqs)
	}
	for _, r := range reqs {
		if !strings.HasPrefix(r, "Bearer hf_test ") {
			t.Errorf("request without the token: %s", r)
		}
	}
}

func TestGatedWithTokenButRefused(t *testing.T) {
	_, srv := newFakeHub(t)
	_, err := client(srv, "hf_test").Model(context.Background(), "meta-llama/Llama-3.1-8B-Instruct", "main")
	if !errors.Is(err, hf.ErrAccessDenied) {
		t.Fatalf("want ErrAccessDenied, got %v", err)
	}
}

func TestNotFound(t *testing.T) {
	_, srv := newFakeHub(t)
	for _, tc := range [][2]string{{"nobody/nothing", "main"}, {"Qwen/Qwen3-8B", "no-such-branch"}} {
		_, err := client(srv, "").Model(context.Background(), tc[0], tc[1])
		if !errors.Is(err, hf.ErrNotFound) {
			t.Errorf("%s@%s: want ErrNotFound, got %v", tc[0], tc[1], err)
		}
	}
}

func TestOtherStatusIsAnError(t *testing.T) {
	hub, srv := newFakeHub(t)
	hub.failInfo = http.StatusInternalServerError
	_, err := client(srv, "").Model(context.Background(), "Qwen/Qwen3-8B", "main")
	if err == nil || !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), "/api/models/Qwen/Qwen3-8B") {
		t.Fatalf("want an error naming status 500 and the URL, got %v", err)
	}
	if errors.Is(err, hf.ErrNotFound) || errors.Is(err, hf.ErrAccessDenied) {
		t.Errorf("a 500 must not look like not-found or access-denied: %v", err)
	}
}

func TestNewUsesThePublicHub(t *testing.T) {
	c := hf.New("tok")
	if c.BaseURL != hf.DefaultBaseURL || c.Token != "tok" || c.HTTP == nil {
		t.Errorf("New: %+v", c)
	}
}

func TestFetchScratchBytes(t *testing.T) {
	for repo := range map[string]bool{"Qwen/Qwen3-8B": true, "JackFram/llama-160m": true, "mistralai/Ministral-8B-Instruct-2410": true} {
		f, err := hffixture.Load(repo)
		if err != nil {
			t.Fatal(err)
		}
		m, _ := f.Model(false)
		// v0.4 (P06 D12): the two largest files the fetch copies, since one downloads while the other uploads.
		var first, second int64
		for _, file := range m.Files {
			if !platform.FetchFileAllowed(file.Name) {
				continue
			}
			if file.Size > first {
				first, second = file.Size, first
			} else if file.Size > second {
				second = file.Size
			}
		}
		want := first + second
		if got := hf.FetchScratchBytes(m); got != want || got == 0 {
			t.Errorf("%s: FetchScratchBytes = %d, want %d", repo, got, want)
		}
	}
}

// ---- v0.5: the files detection reads (P07 T4) -----------------------------------------------------

const madeSHA = "0123456789abcdef0123456789abcdef01234567"

// addModel puts a made-up model into the hub: its config.json, and the other files by name. A file in
// listed is among the siblings with nothing recorded, so the hub answers 404 for it.
func (h *fakeHub) addModel(t *testing.T, repo, config string, files map[string]string, listed ...string) {
	t.Helper()
	f := &hffixture.Fixture{ConfigJSON: []byte(config), Extra: map[string][]byte{}}
	names := append([]string{"config.json", "model.safetensors"}, listed...)
	for name, body := range files {
		f.Extra[name] = []byte(body)
		names = append(names, name)
	}
	var siblings []map[string]any
	for _, n := range names {
		siblings = append(siblings, map[string]any{"rfilename": n, "size": 10})
	}
	var err error
	if f.InfoJSON, err = json.Marshal(map[string]any{"id": repo, "sha": madeSHA, "gated": false, "siblings": siblings}); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(f.InfoJSON, &f.Info); err != nil {
		t.Fatal(err)
	}
	h.fixtures[repo] = f
}

// fileRequests are the files requested, in order.
func fileRequests(reqs []string) []string {
	var out []string
	for _, r := range reqs {
		if _, name, ok := strings.Cut(r, "/resolve/"+madeSHA+"/"); ok {
			out = append(out, name)
		}
	}
	return out
}

const (
	poolingModules = `[{"idx":0,"name":"0","path":"","type":"sentence_transformers.models.Transformer"},
		{"idx":1,"name":"1","path":"1_Pooling","type":"sentence_transformers.models.Pooling"}]`
	poolingFile = "1_Pooling/config.json"
)

func embedder() map[string]string {
	return map[string]string{
		"chat_template.jinja":       "{{ messages }}\n",
		"tokenizer_config.json":     `{"model_max_length": 8192, "chat_template": "from the tokenizer"}`,
		"modules.json":              poolingModules,
		"sentence_bert_config.json": `{"max_seq_length": 512}`,
		poolingFile:                 `{"word_embedding_dimension": 384, "pooling_mode_mean_tokens": true, "pooling_mode_cls_token": false}`,
	}
}

func TestOptionalFiles(t *testing.T) {
	hub, srv := newFakeHub(t)
	hub.addModel(t, "made/embedder", `{"architectures":["BertModel"]}`, embedder())
	got, err := client(srv, "hf_test").Model(context.Background(), "made/embedder", "main")
	if err != nil {
		t.Fatal(err)
	}
	if got.ChatTemplate != "{{ messages }}\n" || got.TokenizerMaxLength != 8192 || got.MaxSeqLength != 512 ||
		!reflect.DeepEqual(got.PoolingModes, []string{"mean_tokens"}) || len(got.Modules) != 2 || got.Modules[1].Path != "1_Pooling" {
		t.Errorf("got %+v", got)
	}
	reqs := hub.reset()
	want := []string{"config.json", "chat_template.jinja", "tokenizer_config.json", "modules.json", "sentence_bert_config.json", poolingFile}
	if files := fileRequests(reqs); !reflect.DeepEqual(files, want) {
		t.Errorf("requested %v, want %v", files, want)
	}
	for _, r := range reqs {
		if !strings.HasPrefix(r, "Bearer hf_test ") {
			t.Errorf("request without the token: %s", r)
		}
	}
}

// A listed file that answers 404 counts as absent; one the revision doesn't list isn't asked for.
func TestOptionalFilesAbsent(t *testing.T) {
	hub, srv := newFakeHub(t)
	hub.addModel(t, "made/plain", `{"architectures":["LlamaForCausalLM"]}`, nil)
	hub.addModel(t, "made/missing", `{"architectures":["LlamaForCausalLM"]}`, map[string]string{"modules.json": poolingModules},
		"chat_template.jinja", "tokenizer_config.json", "sentence_bert_config.json", poolingFile)
	for repo, requests := range map[string]int{"made/plain": 1, "made/missing": 6} {
		hub.reset()
		got, err := client(srv, "").Model(context.Background(), repo, "main")
		if err != nil {
			t.Fatalf("%s: %v", repo, err)
		}
		if got.ChatTemplate != "" || got.TokenizerMaxLength != 0 || got.MaxSeqLength != 0 || got.PoolingModes != nil {
			t.Errorf("%s: got %+v", repo, got)
		}
		if files := fileRequests(hub.reset()); len(files) != requests {
			t.Errorf("%s: requested %v, want %d files", repo, files, requests)
		}
	}
}

func TestOptionalFilesThatFail(t *testing.T) {
	for name := range embedder() {
		for status, want := range map[int]error{http.StatusUnauthorized: hf.ErrAccessDenied, http.StatusForbidden: hf.ErrAccessDenied, http.StatusBadGateway: nil} {
			hub, srv := newFakeHub(t)
			hub.addModel(t, "made/embedder", `{"architectures":["BertModel"]}`, embedder())
			hub.failFile = map[string]int{name: status}
			_, err := client(srv, "hf_test").Model(context.Background(), "made/embedder", "main")
			switch {
			case err == nil || !strings.Contains(err.Error(), "/resolve/"+madeSHA+"/"+name):
				t.Errorf("%s answering %d: want an error naming it, got %v", name, status, err)
			case want != nil && !errors.Is(err, want):
				t.Errorf("%s answering %d: want %v, got %v", name, status, want, err)
			case want == nil && (errors.Is(err, hf.ErrAccessDenied) || !strings.Contains(err.Error(), "502")):
				t.Errorf("%s answering %d: want an error with the status, got %v", name, status, err)
			}
		}
		if strings.HasSuffix(name, ".jinja") { // a template is any text
			continue
		}
		hub, srv := newFakeHub(t)
		files := embedder()
		files[name] = "version https://git-lfs.github.com/spec/v1"
		hub.addModel(t, "made/embedder", `{"architectures":["BertModel"]}`, files)
		if _, err := client(srv, "").Model(context.Background(), "made/embedder", "main"); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s that isn't JSON: want an error naming it, got %v", name, err)
		}
	}
}

func TestChatTemplateAndTokenizerLength(t *testing.T) {
	const named = `{"chat_template": [{"name": "default", "template": "D"}, {"name": "rag", "template": "R"}%s]}`
	for _, c := range []struct {
		name, tokenizer, jinja string
		template               string
		length                 int
	}{
		{"a string", `{"chat_template": "S", "model_max_length": 4096}`, "", "S", 4096},
		{"the file wins", `{"chat_template": "S"}`, "J", "J", 0},
		{"named, with one for tools", fmt.Sprintf(named, `, {"name": "tool_use", "template": "T"}`), "", "T", 0},
		{"named, without", fmt.Sprintf(named, ""), "", "D", 0},
		{"named, neither", `{"chat_template": [{"name": "rag", "template": "R"}]}`, "", "", 0},
		{"null", `{"chat_template": null, "model_max_length": null}`, "", "", 0},
		{"no limit, as transformers writes it", `{"model_max_length": 1000000000000000019884624838656}`, "", "", 0},
		{"the largest", `{"model_max_length": 2147483647}`, "", "", 2147483647},
		{"above it", `{"model_max_length": 2147483648}`, "", "", 0},
		{"zero", `{"model_max_length": 0}`, "", "", 0},
		{"a string length", `{"model_max_length": "4096"}`, "", "", 0},
	} {
		hub, srv := newFakeHub(t)
		files := map[string]string{"tokenizer_config.json": c.tokenizer}
		if c.jinja != "" {
			files["chat_template.jinja"] = c.jinja
		}
		hub.addModel(t, "made/m", `{}`, files)
		got, err := client(srv, "").Model(context.Background(), "made/m", "main")
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got.ChatTemplate != c.template || got.TokenizerMaxLength != c.length {
			t.Errorf("%s: template %q, length %d; want %q, %d", c.name, got.ChatTemplate, got.TokenizerMaxLength, c.template, c.length)
		}
	}
}

func TestPoolingSettings(t *testing.T) {
	module := func(typ, path string) string {
		return fmt.Sprintf(`[{"idx":0,"path":"","type":"sentence_transformers.models.Transformer"},{"idx":1,"path":%q,"type":%q}]`, path, typ)
	}
	const pooling = "sentence_transformers.models.Pooling"
	for _, c := range []struct {
		name, modules, file, settings string
		want                          []string
		asked                         bool
	}{
		{"two modes, sorted", module(pooling, "1_Pooling"), poolingFile, `{"pooling_mode_mean_tokens": true, "pooling_mode_cls_token": true}`, []string{"cls_token", "mean_tokens"}, true},
		{"the newer key", module(pooling, "1_Pooling"), poolingFile, `{"pooling_mode": "lasttoken"}`, []string{"lasttoken"}, true},
		{"the newer key, a list", module(pooling, "1_Pooling"), poolingFile, `{"pooling_mode": ["mean", "cls"]}`, []string{"cls", "mean"}, true},
		{"none on", module(pooling, "1_Pooling"), poolingFile, `{"pooling_mode_mean_tokens": false}`, nil, true},
		{"another module", module("sentence_transformers.models.Dense", "2_Dense"), "2_Dense/config.json", `{"pooling_mode_mean_tokens": true}`, nil, false},
		{"a path out of the repo", module(pooling, "../other"), "../other/config.json", `{"pooling_mode_mean_tokens": true}`, nil, false},
		{"a nested path", module(pooling, "a/b"), "a/b/config.json", `{"pooling_mode_mean_tokens": true}`, nil, false},
	} {
		hub, srv := newFakeHub(t)
		hub.addModel(t, "made/m", `{}`, map[string]string{"modules.json": c.modules, c.file: c.settings})
		got, err := client(srv, "").Model(context.Background(), "made/m", "main")
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if !reflect.DeepEqual(got.PoolingModes, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got.PoolingModes, c.want)
		}
		files := fileRequests(hub.reset())
		if asked := len(files) == 3; asked != c.asked {
			t.Errorf("%s: requested %v", c.name, files)
		}
	}
}

// The recordings cover the common formats; these are the rest of the contract's rules.
func TestParseConfigV05(t *testing.T) {
	for _, c := range []struct {
		name, config string
		labels       int
		method       string
		quant        profile.Quant
	}{
		{"num_labels", `{"num_labels": 1, "id2label": {"0": "a", "1": "b"}}`, 1, "", profile.Quant{}},
		{"id2label", `{"id2label": {"0": "a", "1": "b"}}`, 2, "", profile.Quant{}},
		{"labels in text_config", `{"text_config": {"id2label": {"0": "a"}}}`, 1, "", profile.Quant{}},
		{"compression_config", `{"compression_config": {"quant_method": "compressed-tensors", "format": "dense"}}`, 0, "compressed-tensors", profile.Quant{Format: "dense"}},
		{"quantization_config first", `{"compression_config": {"quant_method": "x"}, "quantization_config": {"quant_method": "awq", "bits": 4}}`, 0, "awq", profile.Quant{Bits: 4}},
		{"in text_config", `{"text_config": {"quantization_config": {"quant_method": "gptq", "bits": 8}}}`, 0, "gptq", profile.Quant{Bits: 8}},
		{"sparse", `{"quantization_config": {"sparsity_config": {"format": "sparse-bitmask"}}}`, 0, "", profile.Quant{Sparse: true}},
		{"dense sparsity", `{"quantization_config": {"sparsity_config": {"format": "dense"}}}`, 0, "", profile.Quant{}},
		{"groups", `{"quantization_config": {"config_groups": {
			"group_1": {"weights": {"num_bits": 8, "type": "int"}, "input_activations": {"num_bits": 4}},
			"group_0": {"weights": {"num_bits": 4, "type": "int"}, "input_activations": {"num_bits": 8}}}}}`, 0, "",
			profile.Quant{Bits: 4, Type: "int", Mixed: true, ActivationBits: 4}},
		{"groups alike", `{"quantization_config": {"config_groups": {
			"a": {"weights": {"num_bits": 8, "type": "float"}, "input_activations": null},
			"b": {"weights": {"num_bits": 8, "type": "float"}}}}}`, 0, "", profile.Quant{Bits: 8, Type: "float"}},
	} {
		got, err := hf.ParseConfig([]byte(c.config))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got.NumLabels != c.labels || got.QuantMethod != c.method || got.Quant != c.quant {
			t.Errorf("%s: labels %d, method %q, quant %+v; want %d, %q, %+v", c.name, got.NumLabels, got.QuantMethod, got.Quant, c.labels, c.method, c.quant)
		}
	}
}
