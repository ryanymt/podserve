package v1alpha1

// modelcache_entries.go keeps ModelCacheStatus.Entries in use order (docs/design/modelservice.md
// "ModelCache", the entries; P06 T4): one entry per cache key, the most recently used first, at most
// MaxCacheEntries. It is a separate file from modelcache.go, whose markers generate the CRD.

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Entry returns the key's entry with LastUsedAt set to now, moved to the front and keeping its other
// fields, or a new entry {Key, LastUsedAt} put at the front; entries past MaxCacheEntries are dropped
// from the end. The pointer is to the front entry, &s.Entries[0].
func (s *ModelCacheStatus) Entry(key string, now metav1.Time) *CacheEntry {
	i := len(s.Entries)
	for j := range s.Entries {
		if s.Entries[j].Key == key {
			i = j
			break
		}
	}
	e := CacheEntry{Key: key, LastUsedAt: now}
	if i < len(s.Entries) {
		e = s.Entries[i] // the entry keeps its other fields
		e.LastUsedAt = now
	} else {
		s.Entries = append(s.Entries, e) // room to shift into
	}
	copy(s.Entries[1:], s.Entries[:i]) // shift the entries before i right one, making room at the front
	s.Entries[0] = e
	if len(s.Entries) > MaxCacheEntries {
		s.Entries = s.Entries[:MaxCacheEntries]
	}
	return &s.Entries[0]
}

// FindEntry returns a pointer to the key's entry, or nil when there is none. It changes nothing: no
// order, no LastUsedAt.
func (s *ModelCacheStatus) FindEntry(key string) *CacheEntry {
	for i := range s.Entries {
		if s.Entries[i].Key == key {
			return &s.Entries[i]
		}
	}
	return nil
}
