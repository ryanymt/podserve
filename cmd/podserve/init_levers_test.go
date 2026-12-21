package main

// A lever output that doesn't parse is refused before anything is built or applied (docs/design/
// cli.md, init): init reads the outputs, so it can tell before spending minutes of Cloud Build, and
// nothing lands on the cluster (P06 T10).

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/ryanymt/podserve/pkg/kube"
)

func TestInitRefusesALeverBeforeAnyBuild(t *testing.T) {
	initDir(t, true)
	b, err := os.ReadFile("terraform-output.json")
	if err != nil {
		t.Fatal(err)
	}
	var outputs map[string]map[string]any
	if err := json.Unmarshal(b, &outputs); err != nil {
		t.Fatal(err)
	}
	outputs["streamer_concurrency"] = map[string]any{"sensitive": false, "type": "string", "value": "many"}
	if b, err = json.Marshal(outputs); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("terraform-output.json", b, 0o644); err != nil {
		t.Fatal(err)
	}

	e := newEnv(t, true)
	if code := e.run("init", "--config", "terraform-output.json"); code != 2 {
		t.Fatalf("exit %d\n%s", code, e.stderr.String())
	}
	want := "podserve: terraform-output.json: streamerConcurrency is \"many\", want a whole number from 0 to 256\n"
	if e.stderr.String() != want {
		t.Errorf("stderr %q; want %q", e.stderr.String(), want)
	}
	if len(e.execs) != 0 {
		t.Errorf("nothing is exec'd before the refusal (no build): got %v", e.execs)
	}
	if _, err := e.cluster.Get(kube.ConfigMaps, "podserve", "podserve-platform"); err == nil {
		t.Error("init applied the ConfigMap anyway")
	}
}
