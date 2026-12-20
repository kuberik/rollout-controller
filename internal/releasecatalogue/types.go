// Package releasecatalogue holds the read side of release-controller's
// catalogue (kuberik.com/v1alpha1): a typed mirror of ReleaseSlice and the
// status shape every release source kind publishes.
//
// Sources are never typed here. OCIReleaseSource, HTTPReleaseSource and the
// deprecated ReleaseSource are read as unstructured objects and only their
// status (see SourceStatus) is decoded, the way Flux's Kustomization reads
// status.artifact of whatever sourceRef.kind names. The package deliberately
// has no +groupName marker so controller-gen never emits CRDs for it:
// release-controller owns and installs them. Unknown fields are ignored on
// decode.
//
// +kubebuilder:object:generate=true
// +kubebuilder:skip
package releasecatalogue

import (
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	// SourceLabel labels every ReleaseSlice with the name of the source that owns it.
	SourceLabel = "kuberik.com/release-source"
	// SourceKindLabel labels a ReleaseSlice with the kind of the source that
	// owns it. Slices of the deprecated ReleaseSource have no such label.
	SourceKindLabel = "kuberik.com/release-source-kind"

	// Source kinds (all kuberik.com/v1alpha1).
	KindOCIReleaseSource  = "OCIReleaseSource"
	KindHTTPReleaseSource = "HTTPReleaseSource"
	// KindReleaseSource is the deprecated kind that OCIReleaseSource replaces.
	KindReleaseSource = "ReleaseSource"
	KindReleaseSlice  = "ReleaseSlice"
)

// SourceKinds are the kinds a Rollout may name in spec.releaseSourceRef.kind.
var SourceKinds = []string{KindOCIReleaseSource, KindHTTPReleaseSource}

// SliceKind returns the kind of the source that owns the slice. A slice
// without the kind label belongs to the deprecated ReleaseSource.
func SliceKind(s *ReleaseSlice) string {
	if k := s.Labels[SourceKindLabel]; k != "" {
		return k
	}
	return KindReleaseSource
}

// SliceSource returns the name of the source that owns the slice.
func SliceSource(s *ReleaseSlice) string {
	if n := s.Labels[SourceLabel]; n != "" {
		return n
	}
	return s.Source
}

var (
	GroupVersion  = schema.GroupVersion{Group: "kuberik.com", Version: "v1alpha1"}
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)
	AddToScheme   = SchemeBuilder.AddToScheme
)

func addKnownTypes(s *runtime.Scheme) error {
	s.AddKnownTypes(GroupVersion, &ReleaseSlice{}, &ReleaseSliceList{})
	metav1.AddToGroupVersion(s, GroupVersion)
	return nil
}

// SourceStatus is the part of a release source's status that consumers read
// (the source contract): the same shape on every source kind.
type SourceStatus struct {
	ObservedGeneration int64       `json:"observedGeneration,omitempty"`
	Newest             *ReleaseRef `json:"newest,omitempty"`
	Count              int32       `json:"count,omitempty"`
	// BackfillComplete is true once the source has listed its upstream at least
	// once and admitted everything the retention window keeps.
	BackfillComplete bool               `json:"backfillComplete,omitempty"`
	Artifact         *ArtifactMetadata  `json:"artifact,omitempty"`
	Conditions       []metav1.Condition `json:"conditions,omitempty"`
}

type ReleaseRef struct {
	Tag      string       `json:"tag"`
	Created  *metav1.Time `json:"created,omitempty"`
	Revision string       `json:"revision,omitempty"`
}

// ArtifactMetadata describes the newest release's artifact.
type ArtifactMetadata struct {
	Type        *string `json:"type,omitempty"`
	SourceURL   *string `json:"sourceURL,omitempty"`
	Title       *string `json:"title,omitempty"`
	Description *string `json:"description,omitempty"`
}

// StatusOf decodes the status of a release source read as unstructured.
func StatusOf(u *unstructured.Unstructured) (SourceStatus, error) {
	var st SourceStatus
	raw, found, err := unstructured.NestedMap(u.Object, "status")
	if err != nil {
		return st, fmt.Errorf("%s %s/%s: status is not an object: %w", u.GetKind(), u.GetNamespace(), u.GetName(), err)
	}
	if !found {
		return st, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("%s %s/%s: decoding status: %w", u.GetKind(), u.GetNamespace(), u.GetName(), err)
	}
	return st, nil
}

// ReleaseSlice mirrors release-controller's ReleaseSlice (no spec/status).
// +kubebuilder:object:root=true
type ReleaseSlice struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Source        string       `json:"source"`
	Sealed        bool         `json:"sealed"`
	OldestCreated *metav1.Time `json:"oldestCreated,omitempty"`
	NewestCreated *metav1.Time `json:"newestCreated,omitempty"`
	Releases      []Release    `json:"releases"`
}

type Release struct {
	Tag      string  `json:"tag"`
	Digest   *string `json:"digest,omitempty"`
	Version  *string `json:"version,omitempty"`
	Revision *string `json:"revision,omitempty"`
	// Sequence is the admission sequence; readers order by it, never by created.
	Sequence        int64       `json:"sequence"`
	Created         metav1.Time `json:"created"`
	CreatedObserved bool        `json:"createdObserved,omitempty"`
	FirstSeen       metav1.Time `json:"firstSeen"`
	// Preexisting marks releases admitted by the source's initial build: their
	// age starts at Created, not at FirstSeen.
	Preexisting        bool              `json:"preexisting,omitempty"`
	Requires           map[string]string `json:"requires,omitempty"`
	MetadataUnresolved bool              `json:"metadataUnresolved,omitempty"`
	URL                *string           `json:"url,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
}

// +kubebuilder:object:root=true
type ReleaseSliceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ReleaseSlice `json:"items"`
}
