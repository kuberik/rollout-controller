/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// AppliedByKind is the Flux kind that applies the target.
// +kubebuilder:validation:Enum=Kustomization;HelmRelease
type AppliedByKind string

const (
	AppliedByKustomization AppliedByKind = "Kustomization"
	AppliedByHelmRelease   AppliedByKind = "HelmRelease"
)

// AppliedBy scopes a target to what a Flux Kustomization or HelmRelease applies.
type AppliedBy struct {
	// Kind of the applier.
	Kind AppliedByKind `json:"kind"`
	// Name of the applier.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Namespace of the applier. Defaults to the ResourceHealthCheck's namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// ResourceTarget names what a ResourceHealthCheck checks.
// +kubebuilder:validation:XValidation:rule="has(self.appliedBy) || (has(self.kind) && size(self.kind) > 0)",message="kind is required when appliedBy is not set"
type ResourceTarget struct {
	// AppliedBy scopes the check to what a Flux Kustomization or HelmRelease
	// applies, keeping that applier's own health rules.
	// +optional
	AppliedBy *AppliedBy `json:"appliedBy,omitempty"`

	// Group of the target kind. Empty is the core group.
	// +optional
	Group string `json:"group,omitempty"`

	// Kind of the target. Required when appliedBy is not set.
	// +optional
	Kind string `json:"kind,omitempty"`

	// Name selects one object by exact name.
	// +optional
	Name string `json:"name,omitempty"`

	// Namespace of the target. Defaults to the ResourceHealthCheck's namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// Selector selects objects of the kind by label.
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`
}

// ResourceHealthCheckSpec defines the desired state of ResourceHealthCheck
type ResourceHealthCheckSpec struct {
	// Target names what to check.
	Target ResourceTarget `json:"target"`

	// Bake is copied to the generated HealthCheck's spec.bake. The generated
	// HealthCheck also carries this object's labels and annotations (continuously
	// synced, without kubectl and flux bookkeeping keys).
	// +optional
	Bake *BakeSpec `json:"bake,omitempty"`
}

// ResourceHealthCheckStatus defines the observed state of ResourceHealthCheck.
type ResourceHealthCheckStatus struct {
	// HealthCheckName is the HealthCheck generated for this resource.
	// +optional
	HealthCheckName string `json:"healthCheckName,omitempty"`

	// Conditions of the ResourceHealthCheck. Ready is True once the HealthCheck
	// exists and matches the spec.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// ResourceHealthCheck is the Schema for the resourcehealthchecks API
type ResourceHealthCheck struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ResourceHealthCheck
	// +required
	Spec ResourceHealthCheckSpec `json:"spec"`

	// status defines the observed state of ResourceHealthCheck
	// +optional
	Status ResourceHealthCheckStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ResourceHealthCheckList contains a list of ResourceHealthCheck
type ResourceHealthCheckList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ResourceHealthCheck `json:"items"`
}

func init() {
	register(&ResourceHealthCheck{}, &ResourceHealthCheckList{})
}
