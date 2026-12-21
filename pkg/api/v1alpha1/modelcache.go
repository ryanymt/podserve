package v1alpha1

// modelcache.go is the ModelCache API (v0.4, P06 AC7, D7, D13): what podserve has cached for one model
// revision. Types only, plus the entry rule T4 implements; docs/design/modelservice.md "ModelCache"
// explains each field.

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	ModelCacheKind     = "ModelCache"
	ModelCacheResource = "modelcaches"
)

// ModelCacheGroupVersionResource addresses ModelCache objects through the dynamic client.
var ModelCacheGroupVersionResource = GroupVersion.WithResource(ModelCacheResource)

// ModelCacheGroupVersionKind is the ModelCache kind.
var ModelCacheGroupVersionKind = GroupVersion.WithKind(ModelCacheKind)

// MaxCacheEntries bounds ModelCacheStatus.Entries (its MaxItems): the least recently used goes first.
const MaxCacheEntries = 8

// ModelCache reports what podserve has cached for one model revision: its weights in the model bucket,
// and, per engine configuration (cache key), its compile cache and its snapshot. The operator creates it
// at the revision's first fetch, named platform.ModelCacheName(repo, sha), and keeps it when the
// revision's last model goes (D7): it has no owner reference. Only the operator writes it.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mcache,categories=podserve
// +kubebuilder:printcolumn:name="Repo",type=string,JSONPath=`.spec.repo`
// +kubebuilder:printcolumn:name="Revision",type=string,JSONPath=`.spec.revision`
// +kubebuilder:printcolumn:name="Weights",type=string,JSONPath=`.status.weights.state`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type ModelCache struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelCacheSpec   `json:"spec"`
	Status ModelCacheStatus `json:"status,omitempty"`
}

// ModelCacheList is a list of ModelCache.
//
// +kubebuilder:object:root=true
type ModelCacheList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ModelCache `json:"items"`
}

// ModelCacheSpec names the revision. The operator sets it when it creates the object.
type ModelCacheSpec struct {
	// Repo is the Hugging Face repo id, ORG/MODEL.
	// +kubebuilder:validation:MaxLength=200
	Repo string `json:"repo"`

	// Revision is the commit SHA.
	// +kubebuilder:validation:MaxLength=128
	Revision string `json:"revision"`
}

// ModelCacheStatus is what is cached, written through the /status subresource.
type ModelCacheStatus struct {
	// Weights are the revision's files in the model bucket, from the fetch.
	// +optional
	Weights *CachedWeights `json:"weights,omitempty"`

	// Entries holds one engine configuration each, by cache key, the most recently used first. At most
	// MaxCacheEntries are kept; the least recently used goes first.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	Entries []CacheEntry `json:"entries,omitempty"`
}

// CachedWeights is the state of the revision's weights.
type CachedWeights struct {
	// State is pending while a fetch runs, present once one copied, reused or found the weights, and
	// failed when the last fetch failed.
	State CacheState `json:"state"`

	// Bytes is what the fetch copied; only a copied fetch has it.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`

	// Code is the fetch's error code when State is failed, e.g. GATED_NO_TOKEN.
	// +optional
	Code string `json:"code,omitempty"`

	// UpdatedAt is when State last changed.
	UpdatedAt metav1.Time `json:"updatedAt"`
}

// CacheEntry is one engine configuration of the revision: a cache key, and what is stored under it.
type CacheEntry struct {
	// Key is the cache key (platform.CacheKey), as status.cacheKey and the pods' label have it.
	// +kubebuilder:validation:MaxLength=63
	Key string `json:"key"`

	// GPUType is the GPU the configuration runs on, for a reader; the key covers more (platform.md).
	// +optional
	GPUType string `json:"gpuType,omitempty"`

	// LastUsedAt is the last time the operator rendered a model with this key or read a report for it.
	LastUsedAt metav1.Time `json:"lastUsedAt"`

	// CompileCache is vLLM's compile cache archive in the cache bucket, from the launcher's report.
	// +optional
	CompileCache *CachedItem `json:"compileCache,omitempty"`

	// Snapshot is the configuration's Pod snapshot, from GKE's PodSnapshot objects (T20).
	// +optional
	Snapshot *CachedItem `json:"snapshot,omitempty"`
}

// CachedItem is the state of one stored thing: a compile cache archive or a snapshot.
type CachedItem struct {
	// State is present, absent, pending (being made), rejected (a compile cache vLLM refused: it stays
	// under its key until removed by hand) or failed (a snapshot given up for its key).
	State CacheState `json:"state"`

	// Bytes is the archive's size, when known.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`

	// Message says why, for rejected and failed.
	// +optional
	Message string `json:"message,omitempty"`

	// UpdatedAt is when State last changed.
	UpdatedAt metav1.Time `json:"updatedAt"`
}

// CacheState is the state of a cached thing.
// +kubebuilder:validation:Enum=pending;present;absent;rejected;failed
type CacheState string

const (
	CachePending  CacheState = "pending"
	CachePresent  CacheState = "present"
	CacheAbsent   CacheState = "absent"
	CacheRejected CacheState = "rejected"
	CacheFailed   CacheState = "failed"
)
