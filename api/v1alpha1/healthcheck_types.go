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

// HealthCheckSpec defines the desired state of HealthCheck.
type HealthCheckSpec struct {
	// Class specifies the type of health check (e.g., 'kustomization',
	// 'helmrelease', 'kstatus')
	// +optional
	Class *string `json:"class,omitempty"`

	// SourceRef names the producer that generated this HealthCheck, for example
	// a ResourceHealthCheck. Unset for hand-written checks.
	// +optional
	SourceRef *HealthCheckSourceRef `json:"sourceRef,omitempty"`

	// Bake says how long this check must stay healthy after a release is
	// exposed to it. Producers copy it from their spec.bake.
	// +optional
	Bake *BakeSpec `json:"bake,omitempty"`
}

// HealthCheckSourceRef identifies the object that generated a HealthCheck.
type HealthCheckSourceRef struct {
	// APIVersion of the producer, e.g. kuberik.com/v1alpha1.
	// +kubebuilder:validation:MinLength=1
	APIVersion string `json:"apiVersion"`
	// Kind of the producer, e.g. ResourceHealthCheck.
	// +kubebuilder:validation:MinLength=1
	Kind string `json:"kind"`
	// Name of the producer, in the HealthCheck's namespace.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// ObservedRollout is one entry of HealthCheckStatus.ObservedRollouts: the pair (deploymentId,
// attempt) of the Rollout's current history entry the check was last reset for.
type ObservedRollout struct {
	// Namespace and Name identify the Rollout.
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
	// DeploymentID is the id of the Rollout's current history entry (history[0].id). A Rollout deleted
	// and created again under the same name restarts its ids and attempts at 1, so the pair alone
	// cannot tell the two apart only in the corner where the old one was deleted right after its first
	// attempt and the entry was not cleaned up before the new one began.
	DeploymentID int64 `json:"deploymentId"`
	// Attempt is the number of the try of that deployment (history[0].attempt): 1 at the deploy,
	// raised by each retry of the entry.
	Attempt int64 `json:"attempt"`
}

// ResetMessagePrefix starts the message of the Pending the generic reconciler writes when it resets
// a check for a Rollout's attempt. A reading with this message is the reset, not a provider's verdict.
const ResetMessagePrefix = "Re-check for "

// BakeSpec is how long a check must stay healthy, and the limits around that.
// +kubebuilder:validation:XValidation:rule="!has(self.time) || !has(self.minTime) || duration(self.minTime) <= duration(self.time)",message="minTime must not exceed time"
// +kubebuilder:validation:XValidation:rule="!has(self.time) || duration(self.time) > duration('0s')",message="time must be greater than zero"
// +kubebuilder:validation:XValidation:rule="!has(self.timeout) || !has(self.time) || duration(self.timeout) > duration(self.time)",message="timeout must be greater than time: it is the deadline for the whole bake, counted from the attempt's start, not extra time on top of it"
// +kubebuilder:validation:XValidation:rule="!has(self.timeout) || !has(self.minTime) || duration(self.timeout) > duration(self.minTime)",message="timeout must be greater than minTime: it is the deadline for the whole bake, counted from the attempt's start"
type BakeSpec struct {
	// Time is how long the check must have been healthy about what it observes
	// (status.healthySince; a Pending reading does not stop the clock, a real change
	// in what is observed restarts it) before it counts as baked. Must be greater
	// than zero.
	// +optional
	Time *metav1.Duration `json:"time,omitempty"`

	// MinTime is the floor for Time when a Rollout shortens the bake of a patch release with
	// spec.patches.bakePercent (a release is marked as a patch by the release source, which
	// comes with patch releases). It has no effect otherwise. It must not exceed Time.
	// +optional
	MinTime *metav1.Duration `json:"minTime,omitempty"`

	// Timeout is the deadline for the whole bake, counted from the attempt's start (the
	// deploy, or the retry that followed it) or, when that is later, from the moment the
	// objects the check watches first went from none to some (status.observed.filledAt: a Kruise
	// step check has no pods before its step). The first fill of the attempt counts: a set that
	// empties and fills again does not move the deadline. The check must be Baked by the deadline, or the bake fails
	// with reason TimedOut. It is
	// absolute, not extra time on top of Time, and must be greater than Time (and
	// MinTime). A bake that can only end after the deadline fails at the deadline. Patch
	// scaling (spec.patches.bakePercent) shortens the bake length, never the timeout.
	// Without a timeout the check waits, except that a check with a fresh Unhealthy
	// reading and no error after the attempt's start (an alert still firing from
	// before it, or one that turned Unhealthy with an older error time) gets a
	// default of 10 minutes from the attempt's start.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// FailureKind classifies why a health check failed. It is a display hint only:
// it never decides whether a Rollout rolls back (severity does).
// +kubebuilder:validation:Enum=Alert;Incident;ApplyFailed;NotReady;TestFailed;CheckError;Unclassified
type FailureKind string

const (
	// FailureKindAlert is a monitoring alert firing.
	FailureKindAlert FailureKind = "Alert"
	// FailureKindIncident is an open incident.
	FailureKindIncident FailureKind = "Incident"
	// FailureKindApplyFailed is a manifest that could not be built or applied.
	FailureKindApplyFailed FailureKind = "ApplyFailed"
	// FailureKindNotReady is a workload that did not become ready.
	FailureKindNotReady FailureKind = "NotReady"
	// FailureKindTestFailed is a test (RolloutTest, Job) that failed.
	FailureKindTestFailed FailureKind = "TestFailed"
	// FailureKindCheckError is the check itself failing to run. It never rolls back.
	FailureKindCheckError FailureKind = "CheckError"
	// FailureKindUnclassified is a failure the provider could not classify.
	FailureKindUnclassified FailureKind = "Unclassified"
)

// SeverityAnnotation sets how severe a failure is. On an object a check walks
// (a RolloutTest, a Job, a Deployment, any kind in a Kustomization's inventory) it
// is the severity of that object's failure. On a HealthCheck it is the default for
// that check's failures. The object's annotation wins over the HealthCheck's;
// unmarked is Critical. Values are Critical and Warning; anything else is
// treated as Critical.
const SeverityAnnotation = "kuberik.com/severity"

// ResourceTargetKindLabel is stamped by the ResourceHealthCheck generator on the
// HealthCheck it makes: the Kind of the resource the check targets (for example
// Pod). The Kruise step gate and the dashboard select "pod checks" by it, falling
// back to spec.sourceRef for HealthChecks made before the label existed.
const ResourceTargetKindLabel = "resource.healthcheck.kuberik.com/target-kind"

// ResourceTargetBatchLabel is stamped next to ResourceTargetKindLabel when the
// target's selector names a Kruise batch (the label rollouts.kruise.io/rollout-batch-id):
// the batch id. The step gate and the dashboard scope a pod check to its step by it.
const ResourceTargetBatchLabel = "resource.healthcheck.kuberik.com/batch-id"

// KruiseBatchIDLabel is the pod label Kruise puts on the pods of a canary batch.
const KruiseBatchIDLabel = "rollouts.kruise.io/rollout-batch-id"

// FailureSeverity is how severe a failure is. A Rollout's
// spec.autoRollback.severity is the lowest severity that rolls it back.
// +kubebuilder:validation:Enum=Critical;Warning
type FailureSeverity string

const (
	// FailureSeverityCritical is a failure that always warrants a rollback when
	// automatic rollback is on.
	FailureSeverityCritical FailureSeverity = "Critical"
	// FailureSeverityWarning is a failure that rolls back only when the Rollout
	// asks for Warning.
	FailureSeverityWarning FailureSeverity = "Warning"
)

// HealthCheckFailure is one thing that failed, with its kind. Like
// lastErrorTime it is a witness: it stays after the source recovers and is
// cleared only by the reset at the next deploy or retry.
type HealthCheckFailure struct {
	// Source names what failed, e.g. "RolloutTest ns/name" or "Kustomization ns/name".
	// +kubebuilder:validation:MaxLength=256
	Source string `json:"source"`

	// Kind classifies the failure. Display only; it does not decide rollbacks.
	// +optional
	Kind FailureKind `json:"kind,omitempty"`

	// Severity is how severe this failure is: Critical or Warning. Providers that
	// are not the kustomization check fill it from their own signal: the
	// Prometheus alert's "severity" label (warning = Warning; critical, missing
	// or anything else = Critical), Datadog monitor priority and incident
	// severity (P1/P2 and SEV-1/SEV-2 = Critical, P3-P5 and SEV-3-SEV-5 =
	// Warning, unset = Critical). A kuberik.com/severity annotation on the
	// HealthCheck overrides the provider's value. Empty means unmarked: the
	// HealthCheck's annotation applies, else Critical.
	// +optional
	Severity FailureSeverity `json:"severity,omitempty"`

	// Reason is the machine reason (RolloutTestFailed, JobFailed,
	// ProgressDeadlineExceeded, BuildFailed, ...).
	// +optional
	// +kubebuilder:validation:MaxLength=128
	Reason string `json:"reason,omitempty"`

	// Message is one line of detail.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`

	// FirstSeenTime is when this source and kind were first recorded as failing.
	FirstSeenTime metav1.Time `json:"firstSeenTime"`

	// LastSeenTime is the last written reading in which this failure was still present: a
	// status is written only when it really changes, so a steady failure keeps the time of the
	// last write.
	// A consumer keeps a failure for an attempt when it was seen after the
	// attempt's cutoff (lastSeenTime, else firstSeenTime): a failure first seen
	// before a retry that is still happening is the cause of the retry's failure.
	// +optional
	LastSeenTime *metav1.Time `json:"lastSeenTime,omitempty"`
}

// HealthCheckSuspect is a source seen failing but not yet confirmed.
type HealthCheckSuspect struct {
	// Source names what is failing, e.g. "Pod ns/name".
	// +kubebuilder:validation:MaxLength=256
	Source string `json:"source"`
	// FirstSeenTime is when the source was first seen failing in an unbroken run of evaluations.
	FirstSeenTime metav1.Time `json:"firstSeenTime"`
}

type HealthStatus string

const (
	HealthStatusHealthy   HealthStatus = "Healthy"
	HealthStatusUnhealthy HealthStatus = "Unhealthy"
	HealthStatusPending   HealthStatus = "Pending"
)

// HealthCheckStatus defines the observed state of HealthCheck.
type HealthCheckStatus struct {
	// Status indicates the health state of the check (e.g., 'Healthy', 'Unhealthy', 'Pending')
	// +optional
	Status HealthStatus `json:"status,omitempty"`

	// LastErrorTime is the timestamp of the most recent error state
	// +optional
	LastErrorTime *metav1.Time `json:"lastErrorTime,omitempty"`

	// Message provides additional details about the health status
	// +optional
	Message *string `json:"message,omitempty"`

	// LastChangeTime is the timestamp when the health status last changed
	// +optional
	LastChangeTime *metav1.Time `json:"lastChangeTime,omitempty"`

	// LastEvaluatedTime is when the provider last wrote the status because something changed
	// (the status, its message, its history or its failures). A provider does not write while
	// nothing changes, so a steady check keeps the time of its last write; it is not a
	// heartbeat. Freshness for an attempt is decided by observedRollouts, then by this time.
	// +optional
	LastEvaluatedTime *metav1.Time `json:"lastEvaluatedTime,omitempty"`

	// HealthySince is since when what this check watches has been healthy: set at
	// the first Healthy reading when unset, cleared by Unhealthy, and cleared when
	// what the check observes changes (see Observed) and set again at the next
	// Healthy reading. A plain Pending leaves it alone: a bake does not stop for it.
	// pkg/bake.Observe keeps it.
	// +optional
	HealthySince *metav1.Time `json:"healthySince,omitempty"`

	// ObservedRollouts records, for each Rollout that selects this check, the (deploymentId, attempt)
	// pair for which the check was reset: the generic HealthCheckReconciler sets status.status
	// to Pending and writes the entry in ONE status write whenever a selecting Rollout's current pair
	// differs from the entry (a deploy or a retry). The provider, which rewrites any status that differs from its
	// verdict, then overwrites the Pending with a fresh verdict. A Rollout holds a reading taken after
	// its attempt began when the entry for it equals its own current pair and the status is a
	// provider's verdict, not that Pending. A provider writes status with the resourceVersion it read:
	// on a conflict it evaluates its source again instead of merging the verdict it already had into
	// the newer object (that verdict may predate a reset).
	// +optional
	// +listType=map
	// +listMapKey=namespace
	// +listMapKey=name
	ObservedRollouts []ObservedRollout `json:"observedRollouts,omitempty"`

	// LastNotHealthyTime is the time of the last reading that was not Healthy (Pending or
	// Unhealthy), on our own clock. A healthySince taken from the objects' own ready time
	// (written by other clocks) is never earlier than it, nor than the time a member joined,
	// so a clock that reads early can only matter inside one reading interval.
	// pkg/bake.Observe keeps it; nothing else reads it.
	// +optional
	LastNotHealthyTime *metav1.Time `json:"lastNotHealthyTime,omitempty"`

	// Observed identifies what the check last observed, so that a change in it
	// (a new object in the selection, a new generation or applied revision) restarts
	// HealthySince. Providers whose subject cannot change leave it unset.
	// +optional
	Observed *HealthCheckObserved `json:"observed,omitempty"`

	// Observations are the facts the check last evaluated, most important first.
	// Consumers (the dashboard) draw the first one as the headline figure; Message
	// stays the human sentence. Providers may leave this empty.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	Observations []HealthCheckObservation `json:"observations,omitempty"`

	// Failures is the witness of what failed, by source and kind. Entries are
	// added when a source fails and kept after it recovers, and kept by the reset at a
	// new deploy or retry: a consumer tells the failures of an attempt by when they were last seen.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	Failures []HealthCheckFailure `json:"failures,omitempty"`

	// FailureSuspects are the pods the kstatus provider saw failing in its last
	// evaluation. A pod failure makes the check Unhealthy only when the pod was
	// already a suspect in the evaluation before, so one reading of a lagging
	// cache never fails a check. A change of the set is written with the status; a
	// steady set is not rewritten. The reset at a new deploy or retry leaves it alone.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	FailureSuspects []HealthCheckSuspect `json:"failureSuspects,omitempty"`

	// FailuresDeferred says the check is Unhealthy for a reason other sources
	// report (for example a Kruise Rollout left to its RolloutTests), so an empty
	// failures list does not yet mean the failure is unclassified. A Rollout with
	// automatic rollback enabled waits up to 2 minutes, from when it starts
	// waiting, for those sources to report before it treats the failure as
	// unclassified. Like failures it is a witness: set by the check, cleared only
	// by the reset at a new deploy or retry.
	// +optional
	FailuresDeferred bool `json:"failuresDeferred,omitempty"`
}

// HealthCheckObservationKind selects how an observation is drawn.
// +kubebuilder:validation:Enum=Threshold;Ratio;Count;State
type HealthCheckObservationKind string

const (
	// ObservationKindThreshold is a value measured against a limit (Value, Limit, Direction).
	ObservationKindThreshold HealthCheckObservationKind = "Threshold"
	// ObservationKindRatio is a value out of a total (Value, Total), e.g. 5 of 6.
	ObservationKindRatio HealthCheckObservationKind = "Ratio"
	// ObservationKindCount is a plain number (Value), e.g. open incidents.
	ObservationKindCount HealthCheckObservationKind = "Count"
	// ObservationKindState carries no number; only Name (and Healthy) are meaningful.
	ObservationKindState HealthCheckObservationKind = "State"
)

// HealthCheckObservationDirection says which side of a Threshold limit is bad.
// +kubebuilder:validation:Enum=Above;Below
type HealthCheckObservationDirection string

const (
	// ObservationDirectionAbove means the observation is bad when Value > Limit.
	ObservationDirectionAbove HealthCheckObservationDirection = "Above"
	// ObservationDirectionBelow means the observation is bad when Value < Limit.
	ObservationDirectionBelow HealthCheckObservationDirection = "Below"
)

// HealthCheckObservation is one typed fact a health check evaluated.
// Numeric fields are decimal strings (e.g. "8.2", "0.082") so no precision is lost
// and the CRD stays float-free.
type HealthCheckObservation struct {
	// Name of the observed quantity, shown as the label ("error rate", "p99 latency").
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Kind picks the drawing: Threshold (value vs limit), Ratio (value of total),
	// Count (value), State (no number; label only).
	Kind HealthCheckObservationKind `json:"kind"`

	// Value is the observed number, as a decimal string.
	// +optional
	// +kubebuilder:validation:Pattern=`^-?[0-9]+(\.[0-9]+)?$`
	Value string `json:"value,omitempty"`

	// Limit is the boundary for a Threshold observation, as a decimal string.
	// +optional
	// +kubebuilder:validation:Pattern=`^-?[0-9]+(\.[0-9]+)?$`
	Limit string `json:"limit,omitempty"`

	// Total is the denominator for a Ratio observation, as a decimal string.
	// +optional
	// +kubebuilder:validation:Pattern=`^-?[0-9]+(\.[0-9]+)?$`
	Total string `json:"total,omitempty"`

	// Direction, for Threshold: Above is bad when value > limit; Below is bad when value < limit.
	// +optional
	Direction HealthCheckObservationDirection `json:"direction,omitempty"`

	// Unit of the numbers: Percent (a ratio 0..1), Milliseconds, Seconds, Count, or free text.
	// +optional
	Unit string `json:"unit,omitempty"`

	// Window the observation covers, e.g. "5m".
	// +optional
	Window string `json:"window,omitempty"`

	// Message says what this observation is about when Name alone does not: the
	// failing resource's status message, the alert's identifying labels, the
	// monitor's alerting groups. One line of plain text. Consumers show it
	// verbatim and never parse it.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Message string `json:"message,omitempty"`

	// Healthy says whether this observation alone is within bounds, so a consumer
	// can mark the offending one when several are listed.
	// +optional
	Healthy *bool `json:"healthy,omitempty"`

	// ObservedTime is when the provider last evaluated this observation.
	// +optional
	ObservedTime *metav1.Time `json:"observedTime,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// HealthCheck is the Schema for the healthchecks API.
type HealthCheck struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   HealthCheckSpec   `json:"spec,omitempty"`
	Status HealthCheckStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// HealthCheckList contains a list of HealthCheck.
type HealthCheckList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []HealthCheck `json:"items"`
}

func init() {
	register(&HealthCheck{}, &HealthCheckList{})
}

// HealthCheckObserved is the identity of what a check observes.
type HealthCheckObserved struct {
	// Hash is a hash of the identity (the sorted members).
	Hash string `json:"hash"`
	// Since is when Hash last changed.
	Since metav1.Time `json:"since"`
	// Count is how many members there are.
	Count int32 `json:"count"`
	// FilledAt is when the set first went from observing nothing to observing something (an
	// earlier reading saw no member, a later one saw some). A check's timeout does not run
	// while it has nothing to look at: its deadline counts from the later of the attempt's
	// start and this time. It does not move once recorded: a set that empties and fills again
	// keeps the first fill. A set that was already filled when the check was first read holds
	// the check's own metadata.creationTimestamp (its objects were there at least since the
	// check existed), or the time of that first reading when that is earlier (the two clocks
	// can differ). A check created before an attempt starts so leaves the deadline at the
	// attempt's start; a check created during an attempt (added while the objects were already
	// running) counts its deadline from its creation, which is intended. The reset for a new
	// attempt clears it when the set is empty (the next fill is the first of the new attempt)
	// and leaves it alone when the set is filled. One value serves every Rollout that selects
	// the check: when the set is empty at the reset of one of them, another one's deadline
	// counts from the first fill after that reset.
	// +optional
	FilledAt *metav1.Time `json:"filledAt,omitempty"`
	// Joined is how many members the last change added (0 when it only removed);
	// the check's message says so while the clock it restarted is running.
	// +optional
	Joined int32 `json:"joined,omitempty"`
	// Members are short hashes of the members, kept only while there are at most 64
	// of them: a change that only removes members is then not a change worth restarting
	// for. Over 64 members no list is kept and ANY change of the set, a member leaving
	// included, restarts the clock (never earlier than the truth): a check over more than
	// 64 objects under steady scale-in restarts at every step.
	// +optional
	// +kubebuilder:validation:MaxItems=64
	Members []string `json:"members,omitempty"`
}
