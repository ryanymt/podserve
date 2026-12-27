package operator_test

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/operator"
	"github.com/ryanymt/podserve/pkg/platform"
)

// Only a POST names a model (v0.6, P08 T14). A request with no body keeps the routing header its client set, so
// GET /metrics or HEAD of any path naming a sleeping model must wake nothing and be counted nowhere.
func TestOnlyAPostNamesAModel(t *testing.T) {
	for _, c := range [][2]string{{"GET", "/metrics"}, {"POST", "/metrics"}, {"GET", "/metrics/"}, {"HEAD", "/v1/completions"},
		{"GET", "/v1/models/Qwen/Qwen3-8B"}, {"OPTIONS", "/v1/chat/completions"}, {"DELETE", "/v1/completions"}} {
		var calls []string
		h := operator.Responder(poolModels, operator.ForPool(),
			operator.OnRequest(func(name string) { calls = append(calls, "request "+name) }),
			operator.OnAnswer(func(name, code string) { calls = append(calls, "answer "+name+" "+code) }),
			operator.OnPool(func(name string) { calls = append(calls, "pool "+name) }))
		req := httptest.NewRequest(c[0], c[1], nil)
		req.Header.Set(platform.ModelHeader, "Qwen/Qwen3-8B")
		req.Header.Set(platform.BaseModelHeader, "Qwen/Qwen3-8B")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 404 || !strings.Contains(rec.Body.String(), `"code":"not_found"`) {
			t.Errorf("%v: %d %s", c, rec.Code, rec.Body)
		}
		if len(calls) != 0 {
			t.Errorf("%v: %v", c, calls)
		}
	}
}
