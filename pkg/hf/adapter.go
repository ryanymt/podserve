package hf

// adapter.go reads a repo as a LoRA adapter (v0.6, P08 T4). The contract is on AdapterReader
// (pkg/hf/types.go); the reference implementation the tests compare with is internal/hffixture.Adapter.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"

	"github.com/ryanymt/podserve/pkg/profile"
)

// *Client reads adapters (the contract on AdapterReader, pkg/hf/types.go).
var _ AdapterReader = (*Client)(nil)

// The adapter's two files (pkg/hf/types.go).
const (
	adapterConfigName  = "adapter_config.json"
	adapterWeightsName = "adapter_model.safetensors"
)

// Adapter reads one revision of repo as a LoRA adapter: the model info, then adapter_config.json, then the
// header of adapter_model.safetensors, then (the one hop, D-117) the base model named by the card of the base
// the adapter itself names. What each request is for and what its answer means is the contract on
// AdapterReader (pkg/hf/types.go). A gated repo without a token, or one without a top-level
// adapter_config.json, stops after the model info, with Config nil.
func (c *Client) Adapter(ctx context.Context, repo, revision string) (profile.Adapter, error) {
	info, err := c.modelInfo(ctx, repo, revision)
	if err != nil {
		return profile.Adapter{}, err
	}
	a := profile.Adapter{
		Repo:     info.ID,
		Revision: info.SHA,
		Gated:    info.Gated == "auto" || info.Gated == "manual",
		License:  info.CardData.License,
		CardBase: cardBases(info.CardData.BaseModel),
	}
	for _, s := range info.Siblings {
		a.Files = append(a.Files, profile.File{Name: s.RFilename, Size: s.Size})
	}
	listed := make(map[string]bool, len(a.Files))
	for _, f := range a.Files {
		listed[f.Name] = true
	}
	// A gated repo answers 401 to every resolve made anonymously (the settings engine refuses with
	// GATED_NO_TOKEN), and a subfolder's adapter_config.json is not the adapter's.
	if (a.Gated && c.Token == "") || !listed[adapterConfigName] {
		return a, nil
	}
	if a.Config, err = c.fetchAdapterConfig(ctx, repo, info.SHA); err != nil {
		return profile.Adapter{}, err
	}
	if listed[adapterWeightsName] {
		if a.Tensors, err = c.fetchAdapterTensors(ctx, repo, info.SHA); err != nil {
			return profile.Adapter{}, err
		}
	}
	if named := a.NamedBase(); profile.IsRepoID(named) {
		if a.NamedBaseCard, err = c.baseCardBases(ctx, named); err != nil {
			return profile.Adapter{}, err
		}
	}
	return a, nil
}

// fetchAdapterConfig reads the adapter_config.json the revision is known to list. 404 and the like are
// errors here, not an absent file: the Hub listed it.
func (c *Client) fetchAdapterConfig(ctx context.Context, repo, sha string) (*profile.AdapterConfig, error) {
	path := resolvePath(repo, sha, adapterConfigName)
	status, body, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	if err := resolveStatus(path, status); err != nil {
		return nil, err
	}
	return parseAdapterConfig(body)
}

// fetchAdapterTensors reads adapter_model.safetensors' header with two ranges, and never the weights after
// it: the first asks for the header's length N, the second, only once N is within the limit, for the header.
func (c *Client) fetchAdapterTensors(ctx context.Context, repo, sha string) ([]profile.Tensor, error) {
	path := resolvePath(repo, sha, adapterWeightsName)
	head, err := c.readRange(ctx, path, 0, 7)
	if err != nil {
		return nil, err
	}
	// The length is a little-endian uint64, checked as one before anything is allocated or narrowed to
	// int: a header of 2^63 bytes would otherwise come out negative and pass.
	n := binary.LittleEndian.Uint64(head)
	if n == 0 || n > profile.AdapterHeaderMaxBytes {
		return nil, &profile.Refusal{Code: profile.InvalidAdapter, Message: fmt.Sprintf(
			"%s has a header of %s bytes; the limit is %d", adapterWeightsName,
			strconv.FormatUint(n, 10), uint64(profile.AdapterHeaderMaxBytes))}
	}
	header, err := c.readRange(ctx, path, 8, int64(n+7))
	if err != nil {
		return nil, err
	}
	return parseAdapterHeader(header)
}

// readRange asks for bytes from..to of path and reads exactly those bytes of the answer, then closes the
// body: a server may ignore the range and answer 200 with the whole file, of hundreds of MB, and the
// weights after the header are never read. 416 is fewer bytes than the file has, which a header reads as
// unreadable, not as an error a caller would retry.
func (c *Client) readRange(ctx context.Context, path string, from, to int64) ([]byte, error) {
	req, err := c.newRequest(ctx, path)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return nil, fmt.Errorf("GET %s: %w", path, ErrAccessDenied)
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		return nil, noHeader()
	case resp.StatusCode/100 != 2:
		return nil, fmt.Errorf("GET %s: unexpected status %d", path, resp.StatusCode)
	}
	buf := make([]byte, to-from+1)
	// A server that honoured the range (206) starts the body at `from` already; one that ignored it (200)
	// sends the whole file, so the bytes asked for begin `from` bytes into the body, reached by dropping
	// what comes before them.
	if resp.StatusCode == http.StatusOK && from > 0 {
		if _, err := io.CopyN(io.Discard, resp.Body, from); err != nil {
			return nil, noHeader()
		}
	}
	if _, err := io.ReadFull(resp.Body, buf); err != nil { // short of what was asked for
		return nil, noHeader()
	}
	return buf, nil
}

// baseCardBases is the one hop (D-117): the card's base_model of repo at "main", read like CardBase.
// Nothing else of that repo is read. A repo that is gone, private, or refused without a licence (404, 401,
// 403) reads as a card without a base model; any other non-2xx status is an error.
func (c *Client) baseCardBases(ctx context.Context, repo string) ([]string, error) {
	path := infoPath(repo, "main")
	status, body, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	switch {
	case status == http.StatusNotFound, status == http.StatusUnauthorized, status == http.StatusForbidden:
		return nil, nil
	case status/100 != 2:
		return nil, fmt.Errorf("GET %s: unexpected status %d", path, status)
	}
	var info infoResponse
	if err := json.Unmarshal(body, &info); err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	return cardBases(info.CardData.BaseModel), nil
}

// resolveStatus is what a resolve call makes of a non-2xx status: 401 and 403 are ErrAccessDenied, any
// other an error naming the status and the path.
func resolveStatus(path string, status int) error {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return fmt.Errorf("GET %s: %w", path, ErrAccessDenied)
	case status/100 != 2:
		return fmt.Errorf("GET %s: unexpected status %d", path, status)
	}
	return nil
}

// noHeader is the refusal for a weights file that gave fewer bytes than were asked for, or whose header
// isn't the JSON object of tensors it should be: a caller retries a refusal, never an error.
func noHeader() *profile.Refusal {
	return &profile.Refusal{Code: profile.InvalidAdapter, Message: adapterWeightsName + " has no readable header"}
}

// parseAdapterHeader reads a safetensors header, {"NAME": {"dtype", "shape", "data_offsets"}}, into the
// tensors sorted by name. The "__metadata__" entry is not a tensor, and anything else that isn't of that
// form leaves the file unreadable.
func parseAdapterHeader(header []byte) ([]profile.Tensor, error) {
	var entries map[string]json.RawMessage
	if err := json.Unmarshal(header, &entries); err != nil || entries == nil { // null is not an object
		return nil, noHeader()
	}
	var tensors []profile.Tensor
	for name, raw := range entries {
		if name == "__metadata__" {
			continue
		}
		var t struct {
			Dtype string `json:"dtype"`
			Shape []int  `json:"shape"`
		}
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, noHeader()
		}
		tensors = append(tensors, profile.Tensor{Name: name, Dtype: t.Dtype, Shape: t.Shape})
	}
	sort.Slice(tensors, func(i, j int) bool { return tensors[i].Name < tensors[j].Name })
	return tensors, nil
}

// parseAdapterConfig maps adapter_config.json to profile.AdapterConfig (the table on AdapterReader): a
// null, or a value of another type than the field's, reads as an absent field.
func parseAdapterConfig(data []byte) (*profile.AdapterConfig, error) {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil || raw == nil {
		return nil, &profile.Refusal{Code: profile.InvalidAdapter, Message: adapterConfigName + " is not a JSON object"}
	}
	str := func(k string) string { s, _ := raw[k].(string); return s }
	num := func(v any) float64 { n, _ := v.(float64); return n }
	cfg := &profile.AdapterConfig{
		PeftType: str("peft_type"), R: int(num(raw["r"])), LoraAlpha: num(raw["lora_alpha"]),
		BaseModel: str("base_model_name_or_path"), Bias: str("bias"), InitWeights: str("init_lora_weights"),
	}
	if p, _ := raw["rank_pattern"].(map[string]any); len(p) > 0 {
		cfg.RankPattern = make(map[string]int, len(p))
		for k, v := range p {
			cfg.RankPattern[k] = int(num(v))
		}
	}
	if l, _ := raw["modules_to_save"].([]any); len(l) > 0 {
		for _, e := range l {
			if s, ok := e.(string); ok {
				cfg.ModulesToSave = append(cfg.ModulesToSave, s)
			}
		}
	}
	for _, k := range []string{"r", "lora_alpha", "target_modules"} { // absent reads as null
		if raw[k] == nil {
			cfg.Missing = append(cfg.Missing, k)
		}
	}
	for k, v := range raw {
		if truthy(v) {
			cfg.Set = append(cfg.Set, k)
		}
	}
	sort.Strings(cfg.Set)
	return cfg, nil
}

// truthy says whether Python takes v as true: not null, false, 0, "", [] or {}. JSON numbers arrive as
// float64, so a whole number in the file is one too.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

// cardBases reads a card's base_model: a string, or a list of strings; "" and anything that isn't a string
// is left out, nil for none.
func cardBases(v any) []string {
	switch b := v.(type) {
	case string:
		if b != "" {
			return []string{b}
		}
	case []any:
		var out []string
		for _, e := range b {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
