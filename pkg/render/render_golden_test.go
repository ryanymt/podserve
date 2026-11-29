package render_test

// Parked spine test (P01 T2; parked again by P03 T1) for P03 T5: `git mv` it to
// pkg/render/render_golden_test.go, unchanged. Each case of render_test.go renders the five objects
// and compares them with testdata/render/<case>.golden.yaml as parsed objects (null, empty-map,
// empty-list and empty-string values pruned on both sides), so serializer noise like
// `creationTimestamp: null` can't fail it but every real field, including false and 0, must match.
// P03 T1 added the fetch Job's PODSERVE_VERSION to both goldens, from render.Input.Version (the
// cases set "v0.1.0-test", the CLI test harness's version, since TestDeployDryRun reads the same
// golden).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/ryanymt/podserve/internal/hffixture"
	"github.com/ryanymt/podserve/pkg/platform"
	"github.com/ryanymt/podserve/pkg/render"
)

func goldenDocs(t *testing.T, name string) []any {
	t.Helper()
	root, err := hffixture.Root() // .../testdata/hf
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(root), "render", name))
	if err != nil {
		t.Fatal(err)
	}
	var docs []any
	for _, d := range strings.Split(string(b), "\n---\n") {
		j, err := yaml.YAMLToJSON([]byte(d))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var v any
		if err := json.Unmarshal(j, &v); err != nil {
			t.Fatal(err)
		}
		docs = append(docs, prune(v))
	}
	if len(docs) != 5 {
		t.Fatalf("%s: want 5 documents, have %d", name, len(docs))
	}
	return docs
}

func diff(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		g, _ := yaml.Marshal(got)
		w, _ := yaml.Marshal(want)
		t.Errorf("%s differs from the golden\n--- got:\n%s\n--- want:\n%s", what, g, w)
	}
}

func TestRenderMatchesGoldens(t *testing.T) {
	for _, c := range cases() {
		t.Run(c.golden, func(t *testing.T) {
			want := goldenDocs(t, c.golden)

			rec, err := render.Record(c.in)
			if err != nil {
				t.Fatalf("Record: %v", err)
			}
			diff(t, "Record", toGeneric(t, rec), want[0])

			job, err := render.FetchJob(c.in)
			if err != nil {
				t.Fatalf("FetchJob: %v", err)
			}
			diff(t, "FetchJob", toGeneric(t, job), want[1])
			if job.Name != platform.FetchJobName(c.in.Repo, c.in.Revision) {
				t.Errorf("fetch Job name %q, want %q", job.Name, platform.FetchJobName(c.in.Repo, c.in.Revision))
			}

			dep, svc, pm, err := render.Serving(c.in, c.owner)
			if err != nil {
				t.Fatalf("Serving: %v", err)
			}
			diff(t, "Deployment", toGeneric(t, dep), want[2])
			diff(t, "Service", toGeneric(t, svc), want[3])
			diff(t, "PodMonitoring", toGeneric(t, pm), want[4])
		})
	}
}
