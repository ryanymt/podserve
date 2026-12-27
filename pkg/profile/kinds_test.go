package profile_test

// Spine test (P07 T2): catalog/kinds.yaml is kept by hand, so each name must be in vLLM's own table for its
// kind (testdata/vllm-v0.32.0-tables.txt, by hack/vllm-archs.py --tables).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/catalog"
	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/profile"
)

func TestKindsAreInVLLMsTables(t *testing.T) {
	root, err := hffixture.Root()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(root), "vllm-"+catalog.VLLMVersion+"-tables.txt"))
	if err != nil {
		t.Fatal(err)
	}
	tables := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		tables[line] = true
	}
	counts := map[string]int{}
	for arch, r := range architectures(t) {
		table := ""
		for name, on := range map[string]bool{"text": r.Text, "multimodal": r.Vision, "embedding": r.Embed, "classification": r.Rerank} {
			if !on {
				continue
			}
			if table != "" {
				t.Errorf("%s has two roles, %s and %s", arch, table, name)
			}
			table = name
		}
		if !tables[table+" "+arch] {
			t.Errorf("%s: not in vLLM's %s table", arch, table)
		}
		if r.Encoder && !r.Embed && !r.Rerank {
			t.Errorf("%s: an encoder that is neither an embedding model nor a reranker", arch)
		}
		counts[table]++
	}
	if counts["text"] < 100 || counts["multimodal"] < 5 || counts["embedding"] < 5 || counts["classification"] < 2 {
		t.Errorf("architectures by table: %v", counts)
	}
}

func TestLoadArchitecturesRefuses(t *testing.T) {
	for what, kinds := range map[string]string{
		"an unknown list": "visions: [A]\n",
		"a name twice":    "vision: [A]\nembedEncoders: [A]\n",
		"a text one":      "vision: [T]\n",
	} {
		if a, err := profile.LoadArchitectures([]byte("# text\nT\n\n"), []byte(kinds), profile.LoRARules{}); err == nil {
			t.Errorf("%s: no error, %v", what, a)
		}
	}
}
