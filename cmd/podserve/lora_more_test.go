package main

// More tests of deploy's LoRA flags (v0.6, P08 T12), from its review: what the spine's tests didn't pin.

import (
	"strings"
	"testing"
)

// Any one of the three limits turns LoRA on, with the defaults of the other two; --lora=false alone doesn't.
func TestEachLoRALimitAloneTurnsItOn(t *testing.T) {
	for _, c := range []struct {
		flag string
		args string // the engine's three limits, in the pod's order; "" without LoRA
	}{
		{"--max-loras=2", "- --max-loras=2\n- --max-lora-rank=32\n- --max-cpu-loras=8\n"},
		{"--max-lora-rank=16", "- --max-loras=4\n- --max-lora-rank=16\n- --max-cpu-loras=8\n"},
		{"--max-cpu-loras=12", "- --max-loras=4\n- --max-lora-rank=32\n- --max-cpu-loras=12\n"},
		{"--lora=false", ""},
	} {
		e := newEnv(t, false)
		if code := e.run("deploy", "hf://Qwen/Qwen3-8B", "--dry-run", c.flag); code != 0 {
			t.Fatalf("%s: exit %d\n%s", c.flag, code, e.stderr.String())
		}
		var got string
		for _, l := range strings.Split(e.stdout.String(), "\n") {
			l = strings.TrimSpace(l)
			for _, limit := range []string{"- --max-loras=", "- --max-lora-rank=", "- --max-cpu-loras="} {
				if strings.HasPrefix(l, limit) {
					got += l + "\n"
				}
			}
		}
		if got != c.args {
			t.Errorf("%s: the pod's limits are\n%swant\n%s", c.flag, got, c.args)
		}
	}
	for _, c := range [][3]string{
		{"--max-cpu-loras=99", "", "podserve: invalid spec: spec.lora.maxCpuLoras: "},
		{"--max-cpu-loras=12", "--snapshots", "podserve: invalid spec: spec.lora: can't be used with spec.snapshots\n"},
	} {
		e := newEnv(t, false)
		args := []string{"deploy", "hf://Qwen/Qwen3-8B", c[0]}
		if c[1] != "" {
			args = append(args, c[1])
		}
		if code := e.run(args...); code != 2 || !strings.HasPrefix(e.stderr.String(), c[2]) {
			t.Errorf("%v: exit %d, %q, want 2 and %q", c[:2], code, e.stderr.String(), c[2])
		}
	}
}
