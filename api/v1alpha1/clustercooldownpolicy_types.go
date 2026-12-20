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

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// ClusterCooldownPolicySpec defines the desired state of ClusterCooldownPolicy
type ClusterCooldownPolicySpec struct {
	// RolloutSelector selects the Rollouts this policy applies to.
	// An empty selector matches every Rollout.
	// +required
	RolloutSelector metav1.LabelSelector `json:"rolloutSelector"`

	// NamespaceSelector restricts the policy to Rollouts in matching namespaces.
	// A nil selector matches every namespace.
	// +optional
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`

	// MinAge is how old a release must be before the policy lets a Rollout
	// take it. A release's age starts at its created time if it already
	// existed when its ReleaseSource first listed the repository, else at the
	// later of created and the time the catalogue first saw it.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="minAge must be greater than zero"
	// +required
	MinAge metav1.Duration `json:"minAge"`
}

// ClusterCooldownPolicyStatus defines the observed state of ClusterCooldownPolicy.
type ClusterCooldownPolicyStatus struct {
	// Rollouts lists the matched Rollouts, sorted, as <namespace>/<name>.
	// +optional
	Rollouts []string `json:"rollouts,omitempty"`

	// conditions represent the current state of the ClusterCooldownPolicy resource.
	// Ready is True with reason GatesSynced when every gate is written, and
	// False with CatalogueUnavailable, InvalidSelector or SyncFailed otherwise.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Min Age",type=string,JSONPath=`.spec.minAge`
// +kubebuilder:resource:scope=Cluster

// ClusterCooldownPolicy is the Schema for the clustercooldownpolicies API
type ClusterCooldownPolicy struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of ClusterCooldownPolicy
	// +required
	Spec ClusterCooldownPolicySpec `json:"spec"`

	// status defines the observed state of ClusterCooldownPolicy
	// +optional
	Status ClusterCooldownPolicyStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// ClusterCooldownPolicyList contains a list of ClusterCooldownPolicy
type ClusterCooldownPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []ClusterCooldownPolicy `json:"items"`
}

func init() {
	register(&ClusterCooldownPolicy{}, &ClusterCooldownPolicyList{})
}
