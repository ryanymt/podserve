package platform_test

// P07 T2 (spine): the readiness request by kind, byte for byte (docs/design/platform.md "The readiness
// request"). The launcher's own copy is pinned by its tests.

import (
	"testing"

	"github.com/ryanymt/podserve/pkg/platform"
)

func TestReadyRequest(t *testing.T) {
	completion := `{"model":"org/m","prompt":"ping","max_tokens":1}`
	for _, c := range []struct{ kind, path, body string }{
		{"", "/v1/completions", completion},
		{"text", "/v1/completions", completion},
		{"vision", "/v1/completions", completion},
		{"embed", "/v1/embeddings", `{"model":"org/m","input":"ping"}`},
		{"rerank", "/v1/rerank", `{"model":"org/m","query":"ping","documents":["ping"]}`},
	} {
		if path, body := platform.ReadyRequest(c.kind, "org/m"); path != c.path || string(body) != c.body {
			t.Errorf("%q: %s %s, want %s %s", c.kind, path, body, c.path, c.body)
		}
	}
}
