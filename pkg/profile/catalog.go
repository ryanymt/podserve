package profile

import (
	"bufio"
	"bytes"
	"fmt"
	"strings"

	"sigs.k8s.io/yaml"
)

// Spine file (P01 T1): loading the embedded data files is part of the contract, not of T3.

// LoadCatalog parses catalog/gpus.yaml.
func LoadCatalog(data []byte) (Catalog, error) {
	var c Catalog
	if err := yaml.UnmarshalStrict(data, &c); err != nil {
		return Catalog{}, fmt.Errorf("gpu catalog: %w", err)
	}
	if len(c.GPUs) == 0 {
		return Catalog{}, fmt.Errorf("gpu catalog: no gpus")
	}
	for _, g := range c.GPUs {
		if g.Type == "" || g.UsableMiB <= 0 || len(g.Shapes) == 0 {
			return Catalog{}, fmt.Errorf("gpu catalog: %q needs a type, usableMiB and shapes", g.Type)
		}
	}
	return c, nil
}

// LoadArchitectures joins the two lists of what podserve serves (v0.5, P07 D2): text is
// catalog/vllm-<version>-architectures.txt, one name per line (blank lines and lines starting with #
// are ignored), and kinds is catalog/kinds.yaml. lora marks the text architectures that take adapters (v0.6);
// one that isn't in text is an error.
func LoadArchitectures(text, kinds []byte, lora LoRARules) (Architectures, error) {
	a := Architectures{}
	s := bufio.NewScanner(bytes.NewReader(text))
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			a[line] = Roles{Text: true}
		}
	}
	var k struct {
		Vision         []string `json:"vision"`
		EmbedEncoders  []string `json:"embedEncoders"`
		EmbedDecoders  []string `json:"embedDecoders"`
		RerankEncoders []string `json:"rerankEncoders"`
	}
	if err := yaml.UnmarshalStrict(kinds, &k); err != nil {
		return nil, fmt.Errorf("architecture kinds: %w", err)
	}
	for _, list := range []struct {
		names []string
		roles Roles
	}{
		{k.Vision, Roles{Vision: true}},
		{k.EmbedEncoders, Roles{Embed: true, Encoder: true}},
		{k.EmbedDecoders, Roles{Embed: true}},
		{k.RerankEncoders, Roles{Rerank: true, Encoder: true}},
	} {
		for _, name := range list.names {
			if _, ok := a[name]; ok {
				return nil, fmt.Errorf("architecture kinds: %s is listed twice", name)
			}
			a[name] = list.roles
		}
	}
	for name := range lora.Architectures {
		r, ok := a[name]
		if !ok || !r.Text {
			return nil, fmt.Errorf("lora catalog: %s is not a text architecture", name)
		}
		r.LoRA = true
		a[name] = r
	}
	return a, nil
}

// LoadLoRARules parses catalog/vllm-<version>-lora.yaml (v0.6, P08 T2).
func LoadLoRARules(data []byte) (LoRARules, error) {
	var r LoRARules
	if err := yaml.UnmarshalStrict(data, &r); err != nil {
		return LoRARules{}, fmt.Errorf("lora catalog: %w", err)
	}
	if len(r.Ranks) == 0 || len(r.RefusedFields) == 0 || len(r.InitWeights) == 0 || len(r.Architectures) == 0 {
		return LoRARules{}, fmt.Errorf("lora catalog: a list is empty")
	}
	return r, nil
}

// Find returns the catalog entry for a GPU type.
func (c Catalog) Find(gpuType string) (GPU, bool) {
	for _, g := range c.GPUs {
		if g.Type == gpuType {
			return g, true
		}
	}
	return GPU{}, false
}
