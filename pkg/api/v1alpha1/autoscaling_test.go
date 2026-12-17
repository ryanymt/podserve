package v1alpha1_test

// Parked spine test (P05 T2) for T4: `git mv` it to pkg/api/v1alpha1/autoscaling_test.go, unchanged.
// It pins spec.autoscaling's defaults and every message, and the reserved names, to
// docs/design/modelservice.md (P05 AC1, AC7; D4).

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

// withAutoscaling is the valid ModelService with an autoscaling block in YAML flow form.
func withAutoscaling(block string) string {
	return valid + "  autoscaling: " + block + "\n"
}

func TestAutoscalingDefaults(t *testing.T) {
	cases := map[string]struct {
		block     string
		min       int32
		idleAfter string
	}{
		"a minimum of 0 gets the idle period":     {`{minReplicas: 0, maxReplicas: 3}`, 0, "15m"},
		"an idle period given is kept":            {`{minReplicas: 0, maxReplicas: 3, idleAfter: 5m}`, 0, "5m"},
		"an omitted minimum is 1, never 0":        {`{maxReplicas: 3}`, 1, ""},
		"a minimum of 1 or more gets no idle one": {`{minReplicas: 2, maxReplicas: 3}`, 2, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ms := load(t, withAutoscaling(c.block))
			v1alpha1.Default(ms)
			a := ms.Spec.Autoscaling
			if a == nil || a.MinReplicas == nil || *a.MinReplicas != c.min || a.IdleAfter != c.idleAfter || a.MaxReplicas != 3 {
				t.Errorf("defaulted to %+v; want min %d, idleAfter %q, max 3", a, c.min, c.idleAfter)
			}
			if errs := v1alpha1.Validate(ms); len(errs) != 0 {
				t.Errorf("valid spec rejected: %v", errs)
			}
			again := ms.DeepCopy()
			v1alpha1.Default(again)
			if !reflect.DeepEqual(again, ms) {
				t.Errorf("defaulting twice changed it: %+v", again.Spec.Autoscaling)
			}
		})
	}
}

// Without spec.autoscaling nothing changes: a v0.2.1 object defaults and validates as it did.
func TestAModelWithoutAutoscalingIsUnchanged(t *testing.T) {
	ms := load(t, valid+"  replicas: 2\n")
	v1alpha1.Default(ms)
	if ms.Spec.Autoscaling != nil || ms.Spec.Replicas == nil || *ms.Spec.Replicas != 2 {
		t.Errorf("defaulting a fixed model gave %+v", ms.Spec)
	}
	if errs := v1alpha1.Validate(ms); len(errs) != 0 {
		t.Errorf("valid spec rejected: %v", errs)
	}
}

// The CRD's default puts replicas: 1 on every object, so the two together are valid (D4).
func TestAutoscalingBesideReplicasIsValid(t *testing.T) {
	ms := load(t, withAutoscaling(`{minReplicas: 2, maxReplicas: 4}`)+"  replicas: 1\n")
	v1alpha1.Default(ms)
	if errs := v1alpha1.Validate(ms); len(errs) != 0 {
		t.Errorf("rejected: %v", errs)
	}
}

func TestAutoscalingProblems(t *testing.T) {
	const (
		min  = "spec.autoscaling.minReplicas"
		max  = "spec.autoscaling.maxReplicas"
		idle = "spec.autoscaling.idleAfter"

		idleRange = "must be a duration from 5m to 24h, such as 15m"
		idleMin   = "needs spec.autoscaling.minReplicas 0 (only a model that can sleep has an idle period)"
	)
	cases := map[string]struct {
		block string
		want  []v1alpha1.FieldError
	}{
		"no maximum":            {`{minReplicas: 0}`, []v1alpha1.FieldError{{Path: max, Message: "required, between 1 and 8"}}},
		"maximum too high":      {`{maxReplicas: 9}`, []v1alpha1.FieldError{{Path: max, Message: "must be between 1 and 8"}}},
		"maximum negative":      {`{maxReplicas: -1}`, []v1alpha1.FieldError{{Path: max, Message: "must be between 1 and 8"}}},
		"minimum negative":      {`{minReplicas: -1, maxReplicas: 2}`, []v1alpha1.FieldError{{Path: min, Message: "must be between 0 and 8"}}},
		"minimum too high":      {`{minReplicas: 9, maxReplicas: 2}`, []v1alpha1.FieldError{{Path: min, Message: "must be between 0 and 8"}}},
		"maximum below minimum": {`{minReplicas: 3, maxReplicas: 2}`, []v1alpha1.FieldError{{Path: max, Message: "must be at least spec.autoscaling.minReplicas (3)"}}},
		"idle period, minimum 1": {`{minReplicas: 1, maxReplicas: 2, idleAfter: 15m}`,
			[]v1alpha1.FieldError{{Path: idle, Message: idleMin}}},
		"idle period, minimum omitted": {`{maxReplicas: 2, idleAfter: 15m}`,
			[]v1alpha1.FieldError{{Path: idle, Message: idleMin}}},
		"idle period too short": {`{minReplicas: 0, maxReplicas: 2, idleAfter: 4m59s}`,
			[]v1alpha1.FieldError{{Path: idle, Message: idleRange}}},
		"idle period too long": {`{minReplicas: 0, maxReplicas: 2, idleAfter: 24h1s}`,
			[]v1alpha1.FieldError{{Path: idle, Message: idleRange}}},
		"idle period not a duration": {`{minReplicas: 0, maxReplicas: 2, idleAfter: soon}`,
			[]v1alpha1.FieldError{{Path: idle, Message: idleRange}}},
		"every problem, in field order": {`{minReplicas: -1, maxReplicas: 0, idleAfter: 1s}`, []v1alpha1.FieldError{
			{Path: min, Message: "must be between 0 and 8"},
			{Path: max, Message: "required, between 1 and 8"},
			{Path: idle, Message: idleMin}}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			ms := load(t, withAutoscaling(c.block))
			v1alpha1.Default(ms)
			if got := v1alpha1.Validate(ms); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got  %v\nwant %v", got, c.want)
			}
		})
	}
	// The bounds themselves are valid.
	for _, d := range []string{"5m", "24h", "1h30m"} {
		ms := load(t, withAutoscaling(`{minReplicas: 0, maxReplicas: 1, idleAfter: `+d+`}`))
		v1alpha1.Default(ms)
		if errs := v1alpha1.Validate(ms); len(errs) != 0 {
			t.Errorf("idleAfter %s rejected: %v", d, errs)
		}
	}
}

func TestReservedNames(t *testing.T) {
	const (
		prefix = `must not start with "podserve-" (podserve's own objects use those names)`
		suffix = `must not end with "-epp" (a model's endpoint picker uses that name)`
	)
	for name, want := range map[string]string{
		"podserve-router": prefix, "podserve-x": prefix, "podserve-epp": prefix, "qwen3-8b-epp": suffix,
		"podserve": "", "my-podserve-model": "", "epp": "", "deep-epp-1": "",
	} {
		ms := load(t, strings.Replace(valid, "name: qwen3-8b", "name: "+name, 1))
		v1alpha1.Default(ms)
		var wantErrs []v1alpha1.FieldError
		if want != "" {
			wantErrs = []v1alpha1.FieldError{{Path: "metadata.name", Message: want}}
		}
		if got := v1alpha1.Validate(ms); !reflect.DeepEqual(got, wantErrs) {
			t.Errorf("%s: got %v, want %v", name, got, wantErrs)
		}
	}
}

// A requested minimum of 0 survives the trip through the unstructured form podserve applies, and an
// omitted one doesn't become 0 (P05 D4).
func TestAMinimumOfZeroSurvivesTheRoundTrip(t *testing.T) {
	for block, want := range map[string]any{`{minReplicas: 0, maxReplicas: 2}`: int64(0), `{maxReplicas: 2}`: nil} {
		ms := load(t, withAutoscaling(block))
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(ms)
		if err != nil {
			t.Fatal(err)
		}
		got, _, _ := unstructured.NestedFieldNoCopy(m, "spec", "autoscaling", "minReplicas")
		if got != want {
			t.Errorf("%s: minReplicas is %v in the object, want %v", block, got, want)
		}
		var back v1alpha1.ModelService
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(m, &back); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(back.Spec, ms.Spec) {
			t.Errorf("%s: came back as %+v", block, back.Spec.Autoscaling)
		}
	}
}
