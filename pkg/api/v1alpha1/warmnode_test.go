package v1alpha1_test

// Parked spine test (P06 T2) for T4: `git mv` it to pkg/api/v1alpha1/warmnode_test.go, unchanged. The warm
// node's field (docs/design/modelservice.md, "Validation beyond the schema" rule 6 and "The warm node";
// P06 D6) and the ModelCache's entries (modelservice.md "ModelCache"; AC7).

import (
	"fmt"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/ryanymt/podserve/pkg/api/v1alpha1"
)

func TestWarmNodeNeedsAModelThatSleeps(t *testing.T) {
	for name, c := range map[string]struct {
		spec   string
		errors []string
		warm   bool
	}{
		"asleep at 0":         {`{minReplicas: 0, maxReplicas: 1, warmNode: true}`, nil, true},
		"off":                 {`{minReplicas: 0, maxReplicas: 1}`, nil, false},
		"a floor of 1":        {`{minReplicas: 1, maxReplicas: 2, warmNode: true}`, []string{"spec.autoscaling.warmNode: needs spec.autoscaling.minReplicas 0 (only a model that sleeps has a warm node)"}, false},
		"no minimum: 1":       {`{maxReplicas: 2, warmNode: true}`, []string{"spec.autoscaling.warmNode: needs spec.autoscaling.minReplicas 0 (only a model that sleeps has a warm node)"}, false},
		"after idleAfter's":   {`{minReplicas: 1, maxReplicas: 2, idleAfter: 10m, warmNode: true}`, []string{"spec.autoscaling.idleAfter: needs spec.autoscaling.minReplicas 0 (only a model that can sleep has an idle period)", "spec.autoscaling.warmNode: needs spec.autoscaling.minReplicas 0 (only a model that sleeps has a warm node)"}, false},
		"false, with a floor": {`{minReplicas: 2, maxReplicas: 2, warmNode: false}`, nil, false},
	} {
		ms := load(t, valid+"  autoscaling: "+c.spec+"\n")
		v1alpha1.Default(ms)
		var got []string
		for _, e := range v1alpha1.Validate(ms) {
			got = append(got, e.Error())
		}
		if fmt.Sprint(got) != fmt.Sprint(c.errors) {
			t.Errorf("%s: Validate = %q, want %q", name, got, c.errors)
		}
		if v1alpha1.WarmNode(ms) != c.warm {
			t.Errorf("%s: WarmNode = %v, want %v", name, !c.warm, c.warm)
		}
	}
	fixed := load(t, valid)
	v1alpha1.Default(fixed)
	if v1alpha1.WarmNode(fixed) {
		t.Error("a fixed model: WarmNode = true")
	}
}

func TestCacheEntries(t *testing.T) {
	at := func(m int) metav1.Time { return metav1.NewTime(time.Date(2026, 12, 18, 10, m, 0, 0, time.UTC)) }
	var s v1alpha1.ModelCacheStatus
	if s.FindEntry("k1") != nil {
		t.Fatal("FindEntry on an empty status")
	}
	e := s.Entry("k1", at(0))
	if e == nil || e.Key != "k1" || !e.LastUsedAt.Equal(&[]metav1.Time{at(0)}[0]) || len(s.Entries) != 1 {
		t.Fatalf("a new entry: %+v, %d entries", e, len(s.Entries))
	}
	e.GPUType = "nvidia-l4"
	e.CompileCache = &v1alpha1.CachedItem{State: v1alpha1.CachePresent, Bytes: 47_500_000, UpdatedAt: at(0)}

	// A new key goes first; an old one used again moves to the front, keeping what it holds.
	s.Entry("k2", at(1))
	if entryKeys(s) != "[k2 k1]" {
		t.Fatalf("after k2: %s", entryKeys(s))
	}
	again := s.Entry("k1", at(2))
	if entryKeys(s) != "[k1 k2]" || again.CompileCache == nil || again.CompileCache.Bytes != 47_500_000 || again.GPUType != "nvidia-l4" {
		t.Fatalf("k1 used again: %s, %+v", entryKeys(s), again)
	}
	if !again.LastUsedAt.Equal(&[]metav1.Time{at(2)}[0]) {
		t.Errorf("k1's LastUsedAt %v, want %v", again.LastUsedAt, at(2))
	}

	// At most MaxCacheEntries: the least recently used goes.
	for i := 3; i < 3+v1alpha1.MaxCacheEntries; i++ {
		s.Entry(fmt.Sprintf("n%d", i), at(i))
	}
	if len(s.Entries) != v1alpha1.MaxCacheEntries || s.FindEntry("k1") != nil || s.FindEntry("k2") != nil {
		t.Errorf("after %d more keys: %s", v1alpha1.MaxCacheEntries, entryKeys(s))
	}
	if s.Entries[0].Key != fmt.Sprintf("n%d", 2+v1alpha1.MaxCacheEntries) {
		t.Errorf("the newest first: %s", entryKeys(s))
	}

	// FindEntry changes nothing.
	before := entryKeys(s)
	if f := s.FindEntry("n5"); f == nil || f.Key != "n5" || entryKeys(s) != before || !f.LastUsedAt.Equal(&[]metav1.Time{at(5)}[0]) {
		t.Errorf("FindEntry(n5) = %+v; order %s, was %s", f, entryKeys(s), before)
	}
}

func entryKeys(s v1alpha1.ModelCacheStatus) string {
	var k []string
	for _, e := range s.Entries {
		k = append(k, e.Key)
	}
	return fmt.Sprint(k)
}
