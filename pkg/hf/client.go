package hf

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/profile"
)

// Client talks to the Hub. The zero value is not usable; call New.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	Token   string // "" for anonymous access
}

// New returns a Client for the public Hub. token may be "".
func New(token string) *Client {
	return &Client{BaseURL: DefaultBaseURL, HTTP: http.DefaultClient, Token: token}
}

// indexName is the sharded-weights manifest; its weight_map names the weight files.
const indexName = "model.safetensors.index.json"

// infoResponse is what Model reads from the model-info endpoint.
type infoResponse struct {
	ID          string `json:"id"`
	SHA         string `json:"sha"`
	Gated       any    `json:"gated"` // false, "auto" or "manual"
	PipelineTag string `json:"pipeline_tag"`
	CardData    struct {
		License   string `json:"license"`
		BaseModel any    `json:"base_model"` // a string or a list (v0.6); read by Adapter, ignored by Model
	} `json:"cardData"`
	Siblings []struct {
		RFilename string `json:"rfilename"`
		Size      int64  `json:"size"`
	} `json:"siblings"`
}

// Model reads one revision of repo ("ORG/MODEL"). revision is a branch, tag or SHA. It resolves the
// revision to its commit SHA and reads config.json, model.safetensors.index.json and, from v0.5, the
// optional files detection reads (readExtras) from that SHA. For a gated model without a token the
// Hub refuses every resolve call, so Config and IndexWeightFiles stay nil and only the model info is
// requested.
func (c *Client) Model(ctx context.Context, repo, revision string) (profile.Model, error) {
	info, err := c.modelInfo(ctx, repo, revision)
	if err != nil {
		return profile.Model{}, err
	}
	m := profile.Model{
		Repo:        info.ID,
		Revision:    info.SHA,
		PipelineTag: info.PipelineTag,
		Gated:       info.Gated == "auto" || info.Gated == "manual",
		License:     info.CardData.License,
	}
	for _, s := range info.Siblings {
		m.Files = append(m.Files, profile.File{Name: s.RFilename, Size: s.Size})
	}

	// A gated model answers 401 to every resolve made anonymously; the settings engine refuses
	// with GATED_NO_TOKEN, so there is nothing more to read.
	if m.Gated && c.Token == "" {
		return m, nil
	}
	if m.Config, err = c.fetchConfig(ctx, repo, info.SHA); err != nil {
		return profile.Model{}, err
	}
	for _, f := range m.Files { // only sharded revisions have an index
		if f.Name != indexName {
			continue
		}
		if m.IndexWeightFiles, err = c.fetchIndexWeightFiles(ctx, repo, info.SHA); err != nil {
			return profile.Model{}, err
		}
		break
	}
	if err = c.readExtras(ctx, repo, info.SHA, &m); err != nil {
		return profile.Model{}, err
	}
	return m, nil
}

// infoPath is the model-info endpoint for one revision. The revision is one path segment, so a "/" in it
// (refs/pr/1, release/v2) must be escaped; the repo id keeps its own "/".
func infoPath(repo, revision string) string {
	return "/api/models/" + repo + "/revision/" + url.PathEscape(revision) + "?blobs=true"
}

// modelInfo resolves revision and returns the trimmed model-info response.
func (c *Client) modelInfo(ctx context.Context, repo, revision string) (*infoResponse, error) {
	path := infoPath(repo, revision)
	status, body, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("GET %s: %w", path, ErrNotFound)
	}
	if status/100 != 2 {
		return nil, fmt.Errorf("GET %s: unexpected status %d", path, status)
	}
	var info infoResponse
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	return &info, nil
}

// resolvePath is a file's URL path under one revision.
func resolvePath(repo, sha, name string) string {
	return "/" + repo + "/resolve/" + sha + "/" + name
}

// fetchConfig reads config.json and maps it to profile.Config with the alias table (config.go). A
// revision without a config yields a nil Config.
func (c *Client) fetchConfig(ctx context.Context, repo, sha string) (*profile.Config, error) {
	path := resolvePath(repo, sha, "config.json")
	status, body, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return nil, fmt.Errorf("GET %s: %w", path, ErrAccessDenied)
	}
	if status == http.StatusNotFound {
		return nil, nil // no config.json in the revision
	}
	if status/100 != 2 {
		return nil, fmt.Errorf("GET %s: unexpected status %d", path, status)
	}
	cfg, err := ParseConfig(body)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	return cfg, nil
}

// fetchIndexWeightFiles reads model.safetensors.index.json and returns its weight_map's distinct
// file names, sorted.
func (c *Client) fetchIndexWeightFiles(ctx context.Context, repo, sha string) ([]string, error) {
	path := resolvePath(repo, sha, indexName)
	status, body, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		return nil, fmt.Errorf("GET %s: unexpected status %d", path, status)
	}
	var index struct {
		WeightMap map[string]string `json:"weight_map"`
	}
	if err := json.Unmarshal(body, &index); err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	set := make(map[string]bool, len(index.WeightMap))
	for _, file := range index.WeightMap {
		set[file] = true
	}
	files := make([]string, 0, len(set)) // non-nil even with an empty weight_map
	for file := range set {
		files = append(files, file)
	}
	sort.Strings(files)
	return files, nil
}

// readExtras fills what detection reads from the revision's other files (v0.5): chat_template.jinja,
// tokenizer_config.json, modules.json, sentence_bert_config.json and the Pooling module's settings,
// in this order, after config.json and the index (pkg/hf/types.go). Each is requested only when the
// revision lists it; a listed one that answers 404 counts as absent and leaves the fields it feeds at
// their zero values.
func (c *Client) readExtras(ctx context.Context, repo, sha string, m *profile.Model) error {
	listed := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		listed[f.Name] = true
	}
	// fetchOptional reads one optional file: body, true; or nil, false when the revision doesn't list
	// it or the Hub answers 404 (absent). Any other non-2xx is an error naming the path (401 and 403:
	// ErrAccessDenied).
	fetchOptional := func(name string) ([]byte, bool, error) {
		if !listed[name] {
			return nil, false, nil
		}
		path := resolvePath(repo, sha, name)
		status, body, err := c.get(ctx, path)
		if err != nil {
			return nil, false, err
		}
		switch {
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			return nil, false, fmt.Errorf("GET %s: %w", path, ErrAccessDenied)
		case status == http.StatusNotFound:
			return nil, false, nil // listed, but the Hub no longer has it: absent
		case status/100 != 2:
			return nil, false, fmt.Errorf("GET %s: unexpected status %d", path, status)
		}
		return body, true, nil
	}
	// fetchJSON is fetchOptional plus the JSON decode, whose failure names the file: podserve must not
	// serve an embedding model with settings it couldn't read.
	fetchJSON := func(name string, v any) (bool, error) {
		body, ok, err := fetchOptional(name)
		if err != nil || !ok {
			return false, err
		}
		if err := json.Unmarshal(body, v); err != nil {
			return false, fmt.Errorf("GET %s: %w", resolvePath(repo, sha, name), err)
		}
		return true, nil
	}

	// ChatTemplate: the file's text as it is, even when the file is empty; the tokenizer's template
	// (read next) only counts without it.
	jinja, haveJinja, err := fetchOptional("chat_template.jinja")
	if err != nil {
		return err
	}
	var tok struct {
		Max      any `json:"model_max_length"`
		Template any `json:"chat_template"` // a string, or a list of {"name", "template"}
	}
	if _, err := fetchJSON("tokenizer_config.json", &tok); err != nil {
		return err
	}
	// A number from 1 to 2^31-1; some repositories write 1e30 for "no limit", which must not overflow.
	if n, ok := tok.Max.(float64); ok && n >= 1 && n <= 1<<31-1 {
		m.TokenizerMaxLength = int(n)
	}
	switch t := tok.Template.(type) {
	case string:
		m.ChatTemplate = t
	case []any: // named templates: the one for tools, else the default
		named := map[string]string{}
		for _, e := range t {
			if o, ok := e.(map[string]any); ok {
				name, _ := o["name"].(string)
				named[name], _ = o["template"].(string)
			}
		}
		if m.ChatTemplate = named["tool_use"]; m.ChatTemplate == "" {
			m.ChatTemplate = named["default"]
		}
	}
	if haveJinja {
		m.ChatTemplate = string(jinja)
	}
	if _, err := fetchJSON("modules.json", &m.Modules); err != nil {
		return err
	}
	var sbert struct {
		Max int `json:"max_seq_length"`
	}
	if _, err := fetchJSON("sentence_bert_config.json", &sbert); err != nil {
		return err
	}
	if sbert.Max > 0 {
		m.MaxSeqLength = sbert.Max
	}

	// The Pooling module's settings: the first Pooling module, at FOLDER/config.json. The file isn't
	// requested when the module's path isn't one plain folder (profile.Module.ConfigFile).
	mod, ok := profile.PoolingModule(m.Modules)
	if !ok {
		return nil
	}
	name := mod.ConfigFile()
	if name == "" {
		return nil
	}
	var pooling map[string]any
	if _, err := fetchJSON(name, &pooling); err != nil {
		return err
	}
	for k, v := range pooling {
		if mode, ok := strings.CutPrefix(k, "pooling_mode_"); ok {
			if on, ok := v.(bool); ok && on {
				m.PoolingModes = append(m.PoolingModes, mode)
			}
		}
	}
	switch v := pooling["pooling_mode"].(type) { // the newer key: a string or a list of strings
	case string:
		m.PoolingModes = append(m.PoolingModes, v)
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok {
				m.PoolingModes = append(m.PoolingModes, s)
			}
		}
	}
	sort.Strings(m.PoolingModes)
	return nil
}

// newRequest is a GET of BaseURL+path (with the token, if any), for get and for the ranged request
// adapter.go makes.
func (c *Client) newRequest(ctx context.Context, path string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.BaseURL, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return req, nil
}

// get issues GET BaseURL+path (with the token, if any) and returns the status and body.
func (c *Client) get(ctx context.Context, path string) (int, []byte, error) {
	req, err := c.newRequest(ctx, path)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

// FetchExtraFiles are the files of m's subfolders the fetch Job copies beside the top-level ones: the
// Pooling module's settings, when modules.json names a plain folder for them and the revision lists the file
// (v0.5, P07 D2; docs/design/platform.md "The fetch Job interface"). nil for a model without them.
func FetchExtraFiles(m profile.Model) []string {
	mod, ok := profile.PoolingModule(m.Modules)
	name := mod.ConfigFile()
	if !ok || name == "" {
		return nil
	}
	for _, f := range m.Files {
		if f.Name == name {
			return []string{name}
		}
	}
	return nil
}

// FetchScratchBytes is what the fetch Job's scratch volume must hold of m's files (the files
// platform.FetchFileAllowed accepts); the volume is sized from it. From v0.4 the fetch keeps one file
// downloading while the previous one uploads (P06 D12), so it is the sum of the two largest files.
func FetchScratchBytes(m profile.Model) int64 {
	var largest, second int64
	for _, f := range m.Files {
		if !platform.FetchFileAllowed(f.Name) {
			continue
		}
		if f.Size > largest {
			largest, second = f.Size, largest
		} else if f.Size > second {
			second = f.Size
		}
	}
	return largest + second
}
