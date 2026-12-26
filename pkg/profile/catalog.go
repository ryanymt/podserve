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
// are ignored), and kinds is catalog/kinds.yaml.
func LoadArchitectures(text, kinds []byte) (Architectures, error) {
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
	return a, nil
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
