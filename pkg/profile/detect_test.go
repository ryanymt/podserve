package profile_test

// Spine test (P07 T2) for T5: `git mv` it to pkg/profile/detect_test.go, unchanged. It runs every case in
// testdata/profile/plan-cases.json through profile.Detect and compares the answer with
// testdata/profile/detect-expected.json, which testdata/spine/profile/expected.py generates from
// docs/design/profile.md "Detecting the kind" independently of the Go code. A case may change its fixture
// ("model", by profile.Model's JSON names); that is how the conflicts no recorded repository has are covered.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/profile"
)

type expectedCase struct {
	Name      string          `json:"name"`
	Detection json.RawMessage `json:"detection"`
	Result    json.RawMessage `json:"result"`
	Refusal   *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"refusal"`
}

func readTestdata(t *testing.T, rel string, v any) {
	t.Helper()
	root, err := hffixture.Root() // .../testdata/hf
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(root), rel))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
}

// eachCase runs f, as a subtest, on each case's model and request with its entry of the expected file.
func eachCase(t *testing.T, expected string, f func(*testing.T, profile.Model, profile.Request, expectedCase)) {
	t.Helper()
	var cases struct {
		Cases []struct {
			Name    string          `json:"name"`
			Repo    string          `json:"repo"`
			Request profile.Request `json:"request"`
			Model   json.RawMessage `json:"model"`
		} `json:"cases"`
	}
	var want struct {
		Cases []expectedCase `json:"cases"`
	}
	readTestdata(t, "profile/plan-cases.json", &cases)
	readTestdata(t, expected, &want)
	if len(cases.Cases) != len(want.Cases) || len(want.Cases) < 100 {
		t.Fatalf("plan-cases.json has %d cases, %s %d: regenerate it", len(cases.Cases), expected, len(want.Cases))
	}
	repos := map[string]bool{}
	for i, c := range cases.Cases {
		repos[c.Repo] = true
		exp := want.Cases[i]
		t.Run(c.Name, func(t *testing.T) {
			if exp.Name != c.Name {
				t.Fatalf("%s case %d is %q, want %q", expected, i, exp.Name, c.Name)
			}
			fixture, err := hffixture.Load(c.Repo)
			if err != nil {
				t.Fatal(err)
			}
			model, err := fixture.Model(c.Request.HasToken)
			if err != nil {
				t.Fatal(err)
			}
			if c.Model != nil {
				if err := json.Unmarshal(c.Model, &model); err != nil {
					t.Fatal(err)
				}
			}
			f(t, model, c.Request, exp)
		})
	}
	all, err := hffixture.Repos()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range all {
		if !repos[r] {
			t.Errorf("no case for the recorded repository %s", r)
		}
	}
}

func checkRefusal(t *testing.T, exp expectedCase, got any, err error) {
	t.Helper()
	var r *profile.Refusal
	if !errors.As(err, &r) {
		t.Fatalf("want refusal %s, got %+v, err %v", exp.Refusal.Code, got, err)
	}
	if string(r.Code) != exp.Refusal.Code || r.Message != exp.Refusal.Message {
		t.Errorf("refusal\n got: %s %q\nwant: %s %q", r.Code, r.Message, exp.Refusal.Code, exp.Refusal.Message)
	}
}

func TestDetectMatchesReference(t *testing.T) {
	archs := architectures(t)
	codes := map[string]bool{}
	eachCase(t, "profile/detect-expected.json", func(t *testing.T, model profile.Model, req profile.Request, exp expectedCase) {
		got, err := profile.Detect(model, req, archs)
		if exp.Refusal != nil {
			codes[exp.Refusal.Code] = true
			checkRefusal(t, exp, got, err)
			return
		}
		if err != nil {
			t.Fatalf("want a detection, got error %v", err)
		}
		// The keys are Detection's field names with a small first letter; encoding/json ignores case.
		var want profile.Detection
		if err := json.Unmarshal(exp.Detection, &want); err != nil {
			t.Fatal(err)
		}
		if len(got.Warnings) == 0 {
			got.Warnings = nil
		}
		if len(want.Warnings) == 0 {
			want.Warnings = nil
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("\n got: %+v\nwant: %+v", got, want)
		}
	})
	for _, c := range []profile.Code{profile.LoRAAdapter, profile.UnsupportedKind, profile.GatedNoToken, profile.InvalidConfig,
		profile.UnsupportedArchitecture, profile.TaskMismatch, profile.NotAReranker, profile.UnsupportedReranker,
		profile.UnsupportedPooling, profile.UnsupportedQuantization} {
		if !codes[string(c)] {
			t.Errorf("no case is refused with %s", c)
		}
	}
}

// Detect reads the model; it never changes it.
func TestDetectLeavesTheModelAlone(t *testing.T) {
	fixture, err := hffixture.Load("intfloat/e5-small-v2")
	if err != nil {
		t.Fatal(err)
	}
	m, err := fixture.Model(false)
	if err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(m)
	if _, err := profile.Detect(m, profile.Request{}, architectures(t)); err != nil {
		t.Fatal(err)
	}
	if after, _ := json.Marshal(m); string(after) != string(before) {
		t.Errorf("Detect changed the model\n was: %s\n now: %s", before, after)
	}
}
