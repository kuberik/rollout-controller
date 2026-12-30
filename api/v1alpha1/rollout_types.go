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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VersionInfo represents detailed information about a version.
type VersionInfo struct {
	// Tag is the image tag (e.g., "v1.2.3", "latest").
	// +kubebuilder:validation:Required
	// +required
	Tag string `json:"tag"`

	// Digest is the image digest if available from the ImagePolicy.
	// +optional
	Digest *string `json:"digest,omitempty"`

	// Version is the semantic version extracted from OCI annotations if available.
	// +optional
	Version *string `json:"version,omitempty"`

	// Revision is the revision information extracted from OCI annotations if available.
	// +optional
	Revision *string `json:"revision,omitempty"`

	// Created is the creation timestamp extracted from OCI annotations if available.
	// +optional
	Created *metav1.Time `json:"created,omitempty"`

	// Requires maps a contract name to what this release requires of that
	// contract, extracted from "com.kuberik.rollout.requires.<contract>" OCI
	// annotations. Values are version constraints as defined by
	// github.com/Masterminds/semver, applied verbatim — note that a bare version
	// is an exact match there, not a floor.
	// RolloutDependency uses these to gate this release on the deployed version of
	// the Rollout providing each contract.
	//
	// Bounded because it is populated from image annotations, which are outside
	// this controller's trust boundary, and is stored on every release and every
	// history entry.
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Requires map[string]string `json:"requires,omitempty"`

	// Patches is the tag of the release this one was built on. A release is marked as a
	// patch by the release source (it comes with patch releases); this controller does not
	// set it. Only its being non-empty is read here: spec.patches.bakePercent then applies
	// to the bake of a deployment of this release.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	Patches string `json:"patches,omitempty"`

	// MetadataUnresolved is true when this release's OCI manifest could not be
	// read, so Requires and the version fields say nothing about the image.
	// A RolloutDependency blocks such a release rather than reading the absent
	// annotations as "declares no requirement", which would open the gate
	// whenever the registry is unreachable.
	// +optional
	MetadataUnresolved bool `json:"metadataUnresolved,omitempty"`

	// RollbackBarrier is true when this release carries the OCI annotation
	// "com.kuberik.rollout.rollback-barrier: true" (release-controller publishes it
	// in the slice release's metadata). Automatic rollback never rolls back past a
	// barrier: a target is rejected when any release after it, up to and including
	// the failed one, is a barrier (for example a release that migrated a schema).
	// +optional
	RollbackBarrier bool `json:"rollbackBarrier,omitempty"`
}

// HealthCheckSelectorConfig defines how to select HealthChecks for a rollout.
type HealthCheckSelectorConfig struct {
	// Selector specifies the label selector for matching HealthChecks
	// +optional
	Selector *metav1.LabelSelector `json:"selector,omitempty"`

	// NamespaceSelector specifies the namespace selector for matching HealthChecks
	// If not specified, only HealthChecks in the same namespace as the Rollout will be considered
	// +optional
	NamespaceSelector *metav1.LabelSelector `json:"namespaceSelector,omitempty"`
}

// GetSelector returns the label selector for HealthChecks.
func (hcsc *HealthCheckSelectorConfig) GetSelector() *metav1.LabelSelector {
	if hcsc == nil {
		return nil
	}
	return hcsc.Selector
}

// GetNamespaceSelector returns the namespace selector.
func (hcsc *HealthCheckSelectorConfig) GetNamespaceSelector() *metav1.LabelSelector {
	if hcsc == nil {
		return nil
	}
	return hcsc.NamespaceSelector
}

// IsValid checks if the HealthCheckSelectorConfig is properly configured.
func (hcsc *HealthCheckSelectorConfig) IsValid() bool {
	if hcsc == nil {
		return true // nil is valid (no selector specified)
	}

	// metav1.LabelSelector has built-in validation, so we just need to check if it's not nil
	// The actual validation will be handled by the Kubernetes API server
	return true
}

// ReleaseSourceReference names a release source in the Rollout's namespace.
type ReleaseSourceReference struct {
	// Kind of the source. Defaults to OCIReleaseSource, only so that Rollouts
	// written before this field existed keep working; the default is removed
	// together with the deprecated ReleaseSource kind.
	// +kubebuilder:validation:Enum=OCIReleaseSource;HTTPReleaseSource
	// +kubebuilder:default=OCIReleaseSource
	// +optional
	Kind string `json:"kind,omitempty"`
	// Name of the source.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// PatchRollout is how a patch release rolls out (Rollout.spec.patches).
type PatchRollout struct {
	// BakePercent scales the bake length of a deployment whose release is a patch
	// (history[].version.patches is set), as a percentage of the normal length: spec.bakeTime
	// and every check's spec.bake.time. 25 bakes a patch for a quarter of the time. The scaled
	// length is floored at a check's spec.bake.minTime; the timeout is never scaled. A release
	// is marked as a patch by the release source, which comes with patch releases.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	BakePercent *int32 `json:"bakePercent,omitempty"`
}

// RolloutSpec defines the desired state of Rollout.
type RolloutSpec struct {
	// Patches sets how a release that is marked as a patch bakes (see PatchRollout).
	// +optional
	Patches *PatchRollout `json:"patches,omitempty"`

	// ReleaseSourceRef names a release source (OCIReleaseSource or
	// HTTPReleaseSource, kuberik.com, served by release-controller) in the same
	// namespace that provides this Rollout's releases. When set (and the
	// release-controller CRDs are installed) the Rollout reads its releases from the
	// source's ReleaseSlice catalogue. This is the only release path: a Rollout
	// without it gets no releases and reports ReleasesUpdated=False and Ready=False
	// with reason ReleaseSourceRequired.
	// +optional
	ReleaseSourceRef *ReleaseSourceReference `json:"releaseSourceRef,omitempty"`

	// Deprecated: ignored; removed in the next release. Releases come from
	// releaseSourceRef; to migrate an existing Flux ImagePolicy, create an
	// OCIReleaseSource with spec.imagePolicyRef. A Rollout that sets it reports
	// ReleasesImagePolicyIgnored=True.
	// A value type, so Go clients always send "releasesImagePolicy: {}".
	// +optional
	ReleasesImagePolicy corev1.LocalObjectReference `json:"releasesImagePolicy,omitempty"`

	// WantedVersion specifies a specific version to deploy, overriding the automatic version selection
	// +optional
	WantedVersion *string `json:"wantedVersion,omitempty"`

	// VersionHistoryLimit defines the maximum number of entries to keep in the deployment history
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=10
	// +optional
	VersionHistoryLimit *int32 `json:"versionHistoryLimit,omitempty"`

	// Deprecated: ignored; retention is spec.retention of the release source. Removed in the next release.
	// AvailableReleasesRetentionDays defines how many days of available releases to keep based on creation timestamp
	// When history is full, releases older than this retention period may be removed.
	// Defaults to 7 days if not specified.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=7
	// +optional
	AvailableReleasesRetentionDays *int32 `json:"availableReleasesRetentionDays,omitempty"`

	// Deprecated: ignored; retention is spec.retention of the release source. Removed in the next release.
	// AvailableReleasesMinCount defines the minimum number of available releases to always keep
	// When history is full, at least this many releases will be retained regardless of other criteria.
	// Defaults to 30 if not specified.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=30
	// +optional
	AvailableReleasesMinCount *int32 `json:"availableReleasesMinCount,omitempty"`

	// Deprecated: use bake: {time, timeout} on the health check. It keeps working as the
	// default bake time of every health check that has no spec.bake of its own.
	//
	// BakeTime specifies how long to wait after bake starts before marking as successful
	// If no errors happen within the bake time, the rollout is baked successfully.
	// If not specified, no bake time is enforced.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ms|s|m|h))+$"
	// +optional
	BakeTime *metav1.Duration `json:"bakeTime,omitempty"`

	// Deprecated: use bake: {time, timeout} on the health check. It keeps working as the
	// default timeout of every health check that has no spec.bake of its own.
	//
	// DeployTimeout specifies the maximum time to wait for bake to start before marking as failed
	// If bake doesn't start within deployTimeout (i.e., health checks don't become healthy),
	// the rollout should be marked as failed.
	// If not specified, the rollout will wait indefinitely for bake to start.
	// For a check without its own spec.bake this is judged as the check's absolute timeout
	// (the deadline for the whole bake, from the attempt's start) of bakeTime + deployTimeout,
	// so a bake that takes bakeTime after a deployTimeout wait is still in time.
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:Pattern="^([0-9]+(\\.[0-9]+)?(ms|s|m|h))+$"
	// +optional
	DeployTimeout *metav1.Duration `json:"deployTimeout,omitempty"`

	// HealthCheckSelector specifies how to select HealthChecks for this rollout
	// +optional
	HealthCheckSelector *HealthCheckSelectorConfig `json:"healthCheckSelector,omitempty"`

	// AutoRollback turns on rolling back to the last good build when a build
	// fails its bake with a failure at or above autoRollback.minSeverity.
	// Present means on (`autoRollback: {}` rolls back on Critical failures);
	// absent means off.
	// +optional
	AutoRollback *AutoRollbackSpec `json:"autoRollback,omitempty"`
}

// RollbackSeverity is the lowest failure severity that rolls a Rollout back.
// It takes the same values as a failure's severity.
// +kubebuilder:validation:Enum=Critical;Warning
type RollbackSeverity string

const (
	// RollbackSeverityCritical rolls back on a Critical failure.
	RollbackSeverityCritical RollbackSeverity = "Critical"
	// RollbackSeverityWarning rolls back on a Warning or Critical failure.
	RollbackSeverityWarning RollbackSeverity = "Warning"
)

// AutoRollbackSpec configures automatic rollback.
type AutoRollbackSpec struct {
	// MinSeverity is the lowest failure severity that rolls this Rollout back
	// to the last good build: Critical rolls back on Critical failures, Warning
	// on Warning and Critical ones. Failures carry their severity from the
	// kuberik.com/severity annotation or the provider (see
	// HealthCheckFailure.severity); unmarked is Critical.
	// +kubebuilder:default=Critical
	// +optional
	MinSeverity RollbackSeverity `json:"minSeverity,omitempty"`
}

// DependencyBreak is one dependency a rollback target would break.
type DependencyBreak struct {
	// Kind is ConsumerRequires (the target does not serve what a running consumer
	// needs) or TargetRequires (the target needs a contract version its provider
	// does not serve now).
	// +kubebuilder:validation:Enum=ConsumerRequires;TargetRequires
	Kind string `json:"kind"`

	// Rollout and Namespace name the other side: the consumer (ConsumerRequires)
	// or the provider (TargetRequires).
	Rollout   string `json:"rollout"`
	Namespace string `json:"namespace"`

	// Dependency is the RolloutDependency; it lives in the consumer's namespace.
	Dependency string `json:"dependency"`

	// Contract is the contract name the dependency gates on.
	Contract string `json:"contract"`

	// Requires is the constraint, verbatim. Empty when it could not be read.
	// +optional
	Requires string `json:"requires,omitempty"`

	// Version is, for ConsumerRequires, the consumer's running build (its OCI
	// version, else its tag); for TargetRequires, the contract version the
	// provider serves now (empty when unknown).
	// +optional
	Version string `json:"version,omitempty"`

	// Reason is ConstraintNotSatisfied, RequirementUnreadable, InvalidVersion or
	// ProviderVersionUnknown.
	Reason string `json:"reason"`

	// DeployKind is how the consumer's running build was deployed (ConsumerRequires
	// only), so a build deployed by hand can be said so.
	// +optional
	DeployKind DeployKind `json:"deployKind,omitempty"`

	// Allowed is true when the edge allows rolling back under this consumer
	// (providerRollback is Allow or unset), so this break does not stop the rollback.
	// Only an unreadable requirement of a target is ever Allowed for TargetRequires.
	// +optional
	Allowed bool `json:"allowed,omitempty"`
}

// SkippedRollbackTarget is an earlier good build an automatic rollback passed over.
type SkippedRollbackTarget struct {
	// Tag is the image tag of the skipped build.
	Tag string `json:"tag"`

	// Version is its OCI version, when it has one.
	// +optional
	Version string `json:"version,omitempty"`

	// Breaks are the dependencies that stopped it (Allowed=false only).
	// +kubebuilder:validation:MaxItems=8
	Breaks []DependencyBreak `json:"breaks"`
}

// RollbackSelection is how an automatic rollback target was chosen against the
// dependencies.
type RollbackSelection struct {
	// UsualTarget is the newest earlier good build before dependency checks (tag).
	// Empty when there is none.
	// +optional
	UsualTarget string `json:"usualTarget,omitempty"`

	// Target is the build chosen (tag): the newest earlier good build that breaks no
	// blocking dependency. Empty when there is none.
	// +optional
	Target string `json:"target,omitempty"`

	// Skipped lists the earlier good builds passed over, newest first.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	Skipped []SkippedRollbackTarget `json:"skipped,omitempty"`

	// BlockedBy is, when Target is empty, what the usual target would break.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	BlockedBy []DependencyBreak `json:"blockedBy,omitempty"`

	// Allowed lists running consumers that Target breaks but whose edge allows it.
	// +kubebuilder:validation:MaxItems=8
	// +optional
	Allowed []DependencyBreak `json:"allowed,omitempty"`
}

// AutoRollbackStatus is where an automatic rollback would go for the newest deploy.
type AutoRollbackStatus struct {
	// For is the tag of history[0], the build this evaluation is for.
	For string `json:"for"`

	RollbackSelection `json:",inline"`

	// EvaluatedTime is when the evaluation last changed.
	EvaluatedTime metav1.Time `json:"evaluatedTime"`
}

// DeployKind says what caused a deploy, so automation can tell its own deploys
// from a person's.
// +kubebuilder:validation:Enum=Automatic;GateBypass;Unblock;Pin;ForceDeploy;AutoRollback
type DeployKind string

const (
	DeployKindAutomatic    DeployKind = "Automatic"
	DeployKindGateBypass   DeployKind = "GateBypass"
	DeployKindUnblock      DeployKind = "Unblock"
	DeployKindPin          DeployKind = "Pin"
	DeployKindForceDeploy  DeployKind = "ForceDeploy"
	DeployKindAutoRollback DeployKind = "AutoRollback"
)

// ValidateHealthCheckSelector validates the health check selector configuration.
// Returns an error if the configuration is invalid.
func (rs *RolloutSpec) ValidateHealthCheckSelector() error {
	if rs.HealthCheckSelector != nil && !rs.HealthCheckSelector.IsValid() {
		return fmt.Errorf("invalid health check selector configuration")
	}
	return nil
}

type Repository struct {
	// The URL of the repository
	// +kubebuilder:validation:Required
	// +required
	URL string `json:"url,omitempty"`

	// The secret name containing the authentication credentials
	// +optional
	Auth *corev1.LocalObjectReference `json:"secretRef,omitempty"`
}

// RolloutGateStatusSummary summarizes the status of a gate relevant to this rollout.
type RolloutGateStatusSummary struct {
	// Name is the name of the gate.
	// +kubebuilder:validation:Required
	// +required
	Name string `json:"name"`

	// Passing is true if the gate is passing, false if it is blocking.
	// +optional
	Passing *bool `json:"passing,omitempty"`

	// AllowedVersions is a list of versions that are allowed by the gate.
	// +optional
	AllowedVersions []string `json:"allowedVersions"`

	// Message is a message describing the status of the gate.
	// +optional
	Message string `json:"message,omitempty"`

	// BypassGates indicates whether this gate was bypassed for the current deployment.
	// With the rollout.kuberik.com/bypass-gates-only annotation, only the listed
	// gates are marked.
	// +kubebuilder:validation:Optional
	// +optional
	BypassGates bool `json:"bypassGates,omitempty"`
}

// ReleaseSourceStatusRef is a Rollout's view of its release source.
type ReleaseSourceStatusRef struct {
	// Kind of the source the releases were read from: the kind actually
	// resolved. It is ReleaseSource while a Rollout naming an OCIReleaseSource
	// still reads the deprecated kind of the same name.
	// +optional
	Kind string `json:"kind,omitempty"`
	// Name of the source.
	Name string `json:"name"`
	// Ready mirrors the source's Ready condition.
	Ready bool `json:"ready"`
	// Count is the number of releases in the catalogue.
	// +optional
	Count int32 `json:"count,omitempty"`
	// Newest is the tag of the newest release in the catalogue.
	// +optional
	Newest string `json:"newest,omitempty"`
	// ObservedAt is when name, ready, count or newest last changed.
	// +optional
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
}

// ReleaseCandidate is a release the Rollout could deploy next. It is
// deliberately lean: full release metadata (digest, revision, version,
// requires) lives in the ReleaseSlice catalogue and in history entries.
type ReleaseCandidate struct {
	// Tag is the release tag.
	// +kubebuilder:validation:MaxLength=128
	// +required
	Tag string `json:"tag"`

	// Created is the release creation time.
	// +optional
	Created *metav1.Time `json:"created,omitempty"`

	// FirstSeen is when the catalogue first admitted this release.
	// +optional
	FirstSeen *metav1.Time `json:"firstSeen,omitempty"`

	// Gated is true when the release passes every gate.
	Gated bool `json:"gated"`

	// BlockedBy lists the gates that do not let this release through.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	BlockedBy []string `json:"blockedBy,omitempty"`

	// FailedBake is true when this Rollout's newest deploy of the release failed
	// its bake. Automatic selection skips it until someone names the build
	// (spec.wantedVersion, force-deploy or bypass-gates).
	// +optional
	FailedBake bool `json:"failedBake,omitempty"`
}

// RolloutStatus defines the observed state of Rollout.
type RolloutStatus struct {
	// Conditions represents the current state of the rollout process.
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// History tracks the deployment history of this Rollout.
	// Each entry contains the version deployed and the timestamp of the deployment.
	// +optional
	History []DeploymentHistoryEntry `json:"history,omitempty"`

	// AutoRollback is where an automatic rollback would go for the newest deploy,
	// written while it bakes (and after a failed bake that a dependency stopped from
	// rolling back). Cleared when automatic rollback is off or the build baked.
	// +optional
	AutoRollback *AutoRollbackStatus `json:"autoRollback,omitempty"`

	// Deprecated: ignored; no longer written (cleared on reconcile). Read
	// status.candidates and the ReleaseSlice catalogue instead. Removed in the next release.
	// AvailableReleases is a list of all releases available in the releases repository.
	// +optional
	AvailableReleases []VersionInfo `json:"availableReleases,omitempty"`

	// Deprecated: ignored; no longer written (cleared on reconcile). Read status.candidates instead.
	// Removed in the next release.
	// ReleaseCandidates is a list of releases that are candidates for the next deployment.
	// These are filtered from AvailableReleases based on deployment history and version ordering.
	// +optional
	ReleaseCandidates []VersionInfo `json:"releaseCandidates,omitempty"`

	// Deprecated: ignored; no longer written (cleared on reconcile). Read status.candidates
	// (gated field) instead. Removed in the next release.
	// GatedReleaseCandidates is a list of release candidates that have passed through all gates.
	// This shows which versions are actually available for deployment after gate evaluation.
	// +optional
	GatedReleaseCandidates []VersionInfo `json:"gatedReleaseCandidates,omitempty"`

	// ReleaseSource summarises the ReleaseSource this Rollout reads (slices mode only).
	// +optional
	ReleaseSource *ReleaseSourceStatusRef `json:"releaseSource,omitempty"`

	// Candidates is the working set in slices mode: the K newest releases newer
	// than the deployed one, plus any release newer than the deployed one that a
	// gate's allowedVersions, the force-deploy or bypass-gates annotation, or
	// spec.wantedVersion names. Newest first.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Candidates []ReleaseCandidate `json:"candidates,omitempty"`

	// Gates summarizes the status of each gate relevant to this rollout.
	// +optional
	Gates []RolloutGateStatusSummary `json:"gates,omitempty"`

	// ArtifactType is the media/artifact type of the image extracted from the manifest.
	// This includes OCI artifact types, container image types, and other media types.
	// This field is set once for the entire rollout based on the latest available release.
	// +optional
	ArtifactType *string `json:"artifactType,omitempty"`

	// Source is the source information extracted from OCI annotations.
	// This typically contains the repository URL or source code location.
	// This field is set once for the entire rollout based on the latest available release.
	// +optional
	Source *string `json:"source,omitempty"`

	// Title is the title of the image extracted from OCI annotations.
	// This field is set once for the entire rollout based on the latest available release.
	// +optional
	Title *string `json:"title,omitempty"`

	// Description is the description of the image extracted from OCI annotations.
	// This field is set once for the entire rollout based on the latest available release.
	// +optional
	Description *string `json:"description,omitempty"`
}

// FailedHealthCheck represents a health check that failed during bake.
type FailedHealthCheck struct {
	// Name is the name of the health check.
	// +kubebuilder:validation:Required
	// +required
	Name string `json:"name"`

	// Namespace is the namespace of the health check.
	// +kubebuilder:validation:Required
	// +required
	Namespace string `json:"namespace"`

	// Message is the error message from the health check.
	// +optional
	Message *string `json:"message,omitempty"`

	// Observations is a snapshot of the health check's status.observations taken
	// when the failure was recorded. It is not updated afterwards, so the figure
	// survives the health check recovering.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	Observations []HealthCheckObservation `json:"observations,omitempty"`

	// Class is the health check's spec.class.
	// +optional
	Class string `json:"class,omitempty"`

	// Failures lists what failed in this check, each with the decision it led to.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	Failures []FailureVerdict `json:"failures,omitempty"`
}

// FailureVerdict is one failure of a health check and whether it rolls back.
type FailureVerdict struct {
	// Source names what failed.
	Source string `json:"source"`
	// Kind classifies the failure. Display only.
	// +optional
	Kind FailureKind `json:"kind,omitempty"`
	// Severity is the failure's resolved severity: the source object's
	// kuberik.com/severity annotation, else the HealthCheck's, else Critical.
	// +optional
	Severity FailureSeverity `json:"severity,omitempty"`
	// Reason is the machine reason.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Message is one line of detail.
	// +optional
	Message string `json:"message,omitempty"`
	// RollsBack is true when this failure triggers an automatic rollback.
	RollsBack bool `json:"rollsBack"`
	// Why is the rule that decided: AtOrAboveThreshold (severity reaches the
	// Rollout's autoRollback.severity), BelowThreshold, CheckErrorNever (a check
	// that fails to run never rolls back) or PredatesDeploy (first seen before this
	// deploy started, so not attributed to it).
	// +kubebuilder:validation:Enum=AtOrAboveThreshold;BelowThreshold;CheckErrorNever;PredatesDeploy
	Why string `json:"why"`
}

// TriggeredByInfo indicates what triggered a deployment.
type TriggeredByInfo struct {
	// Kind indicates the type of trigger: "User" for manual deployments triggered by a user,
	// or "System" for automatic deployments triggered by the rollout controller.
	// +kubebuilder:validation:Enum=User;System
	// +kubebuilder:validation:Required
	// +required
	Kind string `json:"kind"`

	// Name contains the name of the user or system that triggered the deployment.
	// For user-triggered deployments, this is extracted from the "rollout.kuberik.com/deploy-user" annotation.
	// For system-triggered deployments, this is typically "rollout-controller".
	// +kubebuilder:validation:Required
	// +required
	Name string `json:"name"`
}

// DeploymentHistoryEntry represents a single entry in the deployment history.
type DeploymentHistoryEntry struct {
	// ID is a unique auto-incrementing identifier for this history entry.
	// +optional
	ID *int64 `json:"id,omitempty"`

	// Version is the version information that was deployed.
	// +kubebuilder:validation:Required
	// +required
	Version VersionInfo `json:"version"`

	// Timestamp is the time when the deployment occurred.
	// +kubebuilder:validation:Required
	// +required
	Timestamp metav1.Time `json:"timestamp"`

	// Message provides a descriptive message about this deployment entry
	// This field contains human-readable information about the deployment context.
	// For automatic deployments, it includes information about gate bypass and failed bake unblock.
	// For manual deployments (when wantedVersion is specified), it can contain a custom message
	// provided via the "rollout.kuberik.com/deploy-message" annotation, or defaults to "Manual deployment".
	// +optional
	Message *string `json:"message,omitempty"`

	// TriggeredBy indicates what triggered this deployment.
	// Kind can be "User" for manual deployments triggered by a user, or "System" for automatic deployments.
	// Name contains the name of the user or system that triggered the deployment.
	// For user-triggered deployments, this is extracted from the "rollout.kuberik.com/deploy-user" annotation.
	// For system-triggered deployments, this is typically "rollout-controller".
	// +optional
	TriggeredBy *TriggeredByInfo `json:"triggeredBy,omitempty"`

	// BakeStatus tracks the bake state for this deployment (e.g., None, InProgress, Succeeded, Failed, Cancelled)
	// The bake process ensures that the deployment is stable and healthy before marking as successful.
	// +optional
	BakeStatus *string `json:"bakeStatus,omitempty"`

	// BakeStatusMessage provides details about the bake state for this deployment
	// This field contains human-readable information about why the bake status is what it is.
	// +optional
	BakeStatusMessage *string `json:"bakeStatusMessage,omitempty"`

	// BakeStartTime is the time when the bake period started for this deployment
	// This is when the rollout controller began monitoring the deployment for stability.
	// +optional
	BakeStartTime *metav1.Time `json:"bakeStartTime,omitempty"`

	// BakeHoldStartTime is kept for API compatibility and is never written: the bake
	// rule no longer pauses the clock (see HealthCheck status.healthySince).
	// Deprecated: unused.
	// +optional
	BakeHoldStartTime *metav1.Time `json:"bakeHoldStartTime,omitempty"`

	// BakeHeldDuration is kept for API compatibility and is never written: the bake
	// rule no longer pauses the clock. Deprecated: unused.
	// +optional
	BakeHeldDuration *metav1.Duration `json:"bakeHeldDuration,omitempty"`

	// BakeEndTime is the time when the bake period ended for this deployment
	// This is when the bake process completed (either successfully or with failure).
	// +optional
	BakeEndTime *metav1.Time `json:"bakeEndTime,omitempty"`

	// FailedHealthChecks contains all health checks that failed during bake.
	// This field is populated when bake fails due to health check errors.
	// +optional
	FailedHealthChecks []FailedHealthCheck `json:"failedHealthChecks,omitempty"`

	// Attempt counts the tries of THIS deployment: 1 when the entry is created (a deploy, an
	// AutoRollback deploy, a force deploy, ...), raised by one on each retry of the entry. A try is
	// identified by the pair (id, attempt) and tries are ordered lexicographically on it: a new
	// deployment starts again at attempt 1 and is later than every try of the deployments before it.
	// It is written in the same update as the deploy or retry.
	// +optional
	Attempt int64 `json:"attempt,omitempty"`

	// LastRetryTimestamp is the time when a retry was most recently requested for this deployment.
	// When set, downstream controllers (health checks, kruise rollout step gates) use this as a
	// cutoff: stale failure conditions with LastTransitionTime older than LastRetryTimestamp are
	// ignored as they reflect the pre-retry state.
	// +optional
	LastRetryTimestamp *metav1.Time `json:"lastRetryTimestamp,omitempty"`

	// Approval names the RolloutApproval that let this build through an
	// approval gate. Nil when no approval gate applied, or when gates were bypassed.
	// +optional
	Approval *ApprovalRecord `json:"approval,omitempty"`

	// DeployKind is what caused this deploy. Entries written before it existed
	// have none and are never rolled back to or from automatically.
	// +optional
	DeployKind DeployKind `json:"deployKind,omitempty"`

	// RollbackOf is the ID of the history entry this deploy rolled back.
	// +optional
	RollbackOf *int64 `json:"rollbackOf,omitempty"`

	// AutoRollback records how the target of an automatic rollback was chosen
	// against the dependencies (on the rollback entry), or what stopped a rollback
	// (on the failed entry).
	// +optional
	AutoRollback *RollbackSelection `json:"autoRollback,omitempty"`
}

// ApprovalRecord is a copy of the RolloutApproval that allowed a deployment,
// taken when the history entry was written.
type ApprovalRecord struct {
	// Name of the RolloutApproval, in the Rollout's namespace.
	// +required
	Name string `json:"name"`
	// By is the approval.kuberik.com/by annotation at deploy time, if set.
	// +optional
	By string `json:"by,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.status.history[0].version.tag`
// +kubebuilder:printcolumn:name="Message",type=string,JSONPath=`.status.history[0].message`
// +kubebuilder:printcolumn:name="BakeStatus",type=string,JSONPath=`.status.history[0].bakeStatus`
// +kubebuilder:printcolumn:name="BakeTime",type=string,JSONPath=`.status.history[0].bakeStartTime`
// +kubebuilder:printcolumn:name="Gates",type=string,JSONPath=`.status.conditions[?(@.type=="GatesPassing")].status`
// +kubebuilder:printcolumn:name="Available",type=integer,JSONPath=`.status.availableReleases`
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description=""
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status",description=""
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].message",description=""

// Rollout is the Schema for the rollouts API.
type Rollout struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RolloutSpec   `json:"spec,omitempty"`
	Status RolloutStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RolloutList contains a list of Rollout.
type RolloutList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Rollout `json:"items"`
}

const (
	// RolloutReady means the rollout is ready to serve requests.
	RolloutReady = "Ready"
	// RolloutReleasesUpdated means the available releases were updated.
	RolloutReleasesUpdated = "ReleasesUpdated"

	// RolloutReleasesImagePolicyIgnored is True when spec.releasesImagePolicy is
	// set: it is deprecated and ignored.
	RolloutReleasesImagePolicyIgnored = "ReleasesImagePolicyIgnored"

	// RolloutReleaseSourceReady is False in slices mode when the Rollout has no
	// usable ReleaseSource. Reasons: ReleaseSourceNotSet, ReleaseSourceNotFound,
	// ReleaseSourceNotReady.
	RolloutReleaseSourceReady = "ReleaseSourceReady"
	// RolloutGatesPassing means all gates are passing.
	RolloutGatesPassing = "GatesPassing"
	// RolloutBakeTimeRetrying means the bake time is being retried after a failure.
	RolloutBakeTimeRetrying = "BakeTimeRetrying"
	// RolloutInvalidBakeTimeConfiguration means the bake time configuration is invalid.
	RolloutInvalidBakeTimeConfiguration = "InvalidBakeTimeConfiguration"
	// RolloutDeploymentBlocked means deployment is blocked because health checks are unhealthy.
	RolloutDeploymentBlocked = "DeploymentBlocked"
	// RolloutAutoRollback records the outcome of the last automatic rollback
	// decision. Present only when spec.autoRollback.severity is Critical or
	// Warning. True/RolledBack: the newest deploy is an automatic rollback. False:
	// a failed bake did not roll back (NotATrigger, ManualDeploy, ManualIntent,
	// NoTarget, Blocked, ConsumerRequires, TargetRequires, DeployError).
	RolloutAutoRollback = "AutoRollback"

	// RolloutBakeFailureDisabled means health check failures will not fail the current deployment.
	// This occurs when the previous deployment also failed, allowing recovery without cascading failures.
	RolloutBakeFailureDisabled = "BakeFailureDisabled"
)

const (
	BakeStatusDeploying  = "Deploying"
	BakeStatusInProgress = "InProgress"
	BakeStatusSucceeded  = "Succeeded"
	BakeStatusFailed     = "Failed"
	BakeStatusCancelled  = "Cancelled"
)

const (
	// RetryAnnotation, when set on a Rollout whose latest history entry has BakeStatus=Failed,
	// triggers a retry: the rollout controller resets BakeStatus to Deploying, records
	// LastRetryTimestamp on the history entry, and removes the annotation. The annotation
	// value is opaque to this controller — domain-specific retry modes (e.g. how failed
	// RolloutTests should be handled) live as separate annotations owned by their respective
	// controllers, keyed off LastRetryTimestamp as the cross-controller signal.
	RetryAnnotation = "rollout.kuberik.com/retry"
)

func init() {
	register(&Rollout{}, &RolloutList{})
}
