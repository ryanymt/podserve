package kube_test

// Parked spine test (P07 T3) for T9: `git mv` it to pkg/kube/kvcache_test.go, unchanged. ParseLoad reads the engine's
// real KV cache from vllm:cache_config_info (docs/design/operator.md "The real KV cache"; P07 D8, K8), and an odd line
// never costs the idle check its page.

import (
	"strings"
	"testing"

	"github.com/ryanymt/podserve/pkg/kube"
)

func TestTheKVCacheOnALivePage(t *testing.T) {
	for _, name := range []string{"metrics-idle.txt", "metrics-loaded.txt"} {
		got, err := kube.ParseLoad(strings.NewReader(vllmPage(t, name)))
		if want := (kube.KVCache{Known: true, Tokens: 19760}); err != nil || got.KVCache != want {
			t.Errorf("%s: %+v, error %v; want %+v", name, got.KVCache, err, want)
		}
	}
}

func TestTheKVCacheLine(t *testing.T) {
	const gauges = "vllm:num_requests_running{engine=\"0\"} 2\nvllm:num_requests_waiting{engine=\"0\"} 1\n"
	for name, c := range map[string]struct {
		line string
		want kube.KVCache
	}{
		"tokens":                {`vllm:cache_config_info{engine="0",kv_cache_size_tokens="43424"} 1.0`, kube.KVCache{Known: true, Tokens: 43424}},
		"none":                  {`vllm:cache_config_info{engine="0",kv_cache_size_tokens="None",num_gpu_blocks="1"} 1.0`, kube.KVCache{Known: true, None: true}},
		"a space after a comma": {`vllm:cache_config_info{a="b", kv_cache_size_tokens="7"} 1`, kube.KVCache{Known: true, Tokens: 7}},
		"an odd value first":    {`vllm:cache_config_info{a="x,\"}kv_cache_size_tokens=\"9\"",kv_cache_size_tokens="7"} 1`, kube.KVCache{Known: true, Tokens: 7}},
		"a longer name":         {`vllm:cache_config_info{my_kv_cache_size_tokens="9"} 1`, kube.KVCache{}},
		"another series":        {`vllm:cache_config_info_created{kv_cache_size_tokens="9"} 1`, kube.KVCache{}},
		"no line":               {"", kube.KVCache{}},
		"no label":              {`vllm:cache_config_info{engine="0"} 1.0`, kube.KVCache{}},
		"no labels at all":      {`vllm:cache_config_info 1.0`, kube.KVCache{}},
		"zero":                  {`vllm:cache_config_info{kv_cache_size_tokens="0"} 1.0`, kube.KVCache{}},
		"negative":              {`vllm:cache_config_info{kv_cache_size_tokens="-1"} 1.0`, kube.KVCache{}},
		"a fraction":            {`vllm:cache_config_info{kv_cache_size_tokens="1.5"} 1.0`, kube.KVCache{}},
		"too large":             {`vllm:cache_config_info{kv_cache_size_tokens="99999999999999999999"} 1.0`, kube.KVCache{}},
		"never closed":          {`vllm:cache_config_info{kv_cache_size_tokens="43424`, kube.KVCache{}},
	} {
		got, err := kube.ParseLoad(strings.NewReader(gauges + c.line + "\n"))
		if err != nil || got.KVCache != c.want || got.Running != 2 || got.Waiting != 1 {
			t.Errorf("%s: %+v, error %v; want the load as ever and %+v", name, got, err, c.want)
		}
	}
	two := gauges + `vllm:cache_config_info{engine="0"} 1` + "\n" + `vllm:cache_config_info{engine="1",kv_cache_size_tokens="5"} 1` + "\n" +
		`vllm:cache_config_info{engine="2",kv_cache_size_tokens="6"} 1` + "\n"
	if got, err := kube.ParseLoad(strings.NewReader(two)); err != nil || got.KVCache != (kube.KVCache{Known: true, Tokens: 5}) {
		t.Errorf("several lines: %+v, error %v; want the first that says it", got.KVCache, err)
	}
}
