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

package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fluxcd/cli-utils/pkg/kstatus/status"
	"github.com/fluxcd/cli-utils/pkg/object"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
	"github.com/kuberik/rollout-controller/pkg/healthcheck/observation"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// KustomizationHealthReconciler reconciles a KustomizationHealth object
type KustomizationHealthReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Clock  Clock
}

// +kubebuilder:rbac:groups=kuberik.com,resources=kustomizationhealths,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kuberik.com,resources=kustomizationhealths/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kuberik.com,resources=kustomizationhealths/finalizers,verbs=update
// +kubebuilder:rbac:groups=kustomize.toolkit.fluxcd.io,resources=kustomizations,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=*,verbs=get;list;watch
// +kubebuilder:rbac:groups=*,resources=*,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *KustomizationHealthReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Get the HealthCheck
	healthCheck := &rolloutv1alpha1.HealthCheck{}
	if err := r.Get(ctx, req.NamespacedName, healthCheck); err != nil {
		if client.IgnoreNotFound(err) != nil {
			log.Error(err, "unable to fetch HealthCheck")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Check if this is a kustomization health check
	if healthCheck.Spec.Class == nil || *healthCheck.Spec.Class != healthCheckClassKustomization {
		return ctrl.Result{}, nil
	}

	// Get the referenced kustomization from annotations
	kustomizationRef, err := r.getKustomizationReference(healthCheck)
	if err != nil {
		// The check cannot run: that is not evidence the application is unhealthy.
		log.Error(err, "failed to get kustomization reference")
		return r.updateHealthCheckStatus(ctx, healthCheck, rolloutv1alpha1.HealthStatusPending, err.Error(), nil)
	}

	// Get the kustomization
	kustomization := &kustomizev1.Kustomization{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: kustomizationRef.Namespace, Name: kustomizationRef.Name}, kustomization); err != nil {
		log.Error(err, "unable to fetch Kustomization", "namespace", kustomizationRef.Namespace, "name", kustomizationRef.Name)
		return r.updateHealthCheckStatus(ctx, healthCheck, rolloutv1alpha1.HealthStatusPending, fmt.Sprintf("Kustomization not found: %v", err), nil)
	}

	// What this check observes: the revision the Kustomization has applied and the
	// generation Flux reconciled. A new one restarts the bake clock when the check turns
	// Healthy again (bake.Observe). The objects of the inventory are not part of it: a
	// Deployment's generation moves with every scale, which is no new release.
	// The early writes (a source hold) carry no identity: the walk below has not looked at
	// the workloads yet, and a partial identity would read as a leave and a join.

	// Flux reports Ready on the previous release until the new source revision is applied.
	if res, done, err := r.holdForSource(ctx, healthCheck, kustomization); done {
		return res, err
	}

	// wait: true is only usable with rollouts when kustomize-controller runs with the
	// CancelHealthCheckOnNewRevision feature gate (Flux 2.7+); without it a failing revision
	// blocks the next one until spec.timeout. So with wait: true we assume the gate is on and
	// treat the Kustomization's Ready condition as authoritative. Otherwise check every
	// managed resource.
	var healthStatus rolloutv1alpha1.HealthStatus
	var message string
	var errorTime *metav1.Time
	var observations []observation.Observation
	now := metav1.NewTime(r.Clock.Now())
	if kustomization.Spec.Wait {
		healthStatus, message, errorTime = checkKustomizationReadyHealth(kustomization)
		observations = readyObservations(kustomization, healthStatus, now)
		ctx = withObserved(ctx, kustomizationObserved(kustomization, nil))
	} else {
		col := &idCollector{}
		healthStatus, message, errorTime, observations = r.checkKustomizationHealth(withCollector(ctx, col), kustomization, now)
		if !col.incomplete {
			o := kustomizationObserved(kustomization, col.members)
			o.ReadySince, o.ReadyBy, o.Untimed = col.ready.latest, col.ready.by, col.ready.untimed
			o.NotReady = col.notReady
			ctx = withObserved(ctx, o)
		}
	}
	// An Unhealthy result always says what failed, even when there is no Ready condition to quote.
	if healthStatus == rolloutv1alpha1.HealthStatusUnhealthy && len(observations) == 0 {
		o := observation.State("Kustomization "+kustomization.Namespace+"/"+kustomization.Name, false, now)
		o.Message = observation.Message(message)
		observations = []observation.Observation{o}
	}
	// An Unhealthy result also records what failed and of what kind, so a Rollout
	// can decide whether the failure rolls it back.
	var failures []rolloutv1alpha1.HealthCheckFailure
	deferred := false
	if healthStatus == rolloutv1alpha1.HealthStatusUnhealthy {
		failures, deferred = classifyKustomizationFailures(ctx, r.Client, kustomization, now)
	}
	// The record of what failed stays a witness, but not of objects that are gone or of
	// failures older than the newest few: prune it with this write.
	orig := healthCheck.Status.DeepCopy()
	healthCheck.Status.Failures = pruneFailures(ctx, r.Client, kustomization, healthCheck.Status.Failures, healthStatus != rolloutv1alpha1.HealthStatusUnhealthy)
	// Update the health check status
	return r.writeHealthCheckStatusFrom(ctx, healthCheck, orig, healthStatus, message, errorTime, observations, failures, deferred)
}

// KustomizationReference represents a reference to a kustomization
type KustomizationReference struct {
	Namespace string
	Name      string
}

// getKustomizationReference extracts the kustomization reference from HealthCheck annotations
func (r *KustomizationHealthReconciler) getKustomizationReference(healthCheck *rolloutv1alpha1.HealthCheck) (*KustomizationReference, error) {
	// Look for kustomization reference in annotations
	// Format: healthcheck.kuberik.com/kustomization: "namespace/name" or "name" (same namespace)
	kustomizationAnnotation := "healthcheck.kuberik.com/kustomization"

	if healthCheck.Annotations == nil {
		return nil, fmt.Errorf("no annotations found on HealthCheck")
	}

	kustomizationValue, exists := healthCheck.Annotations[kustomizationAnnotation]
	if !exists {
		return nil, fmt.Errorf("annotation %s not found", kustomizationAnnotation)
	}

	// Parse the kustomization reference
	parts := strings.Split(kustomizationValue, "/")
	if len(parts) == 1 {
		// Only name provided, use same namespace as HealthCheck
		return &KustomizationReference{
			Namespace: healthCheck.Namespace,
			Name:      parts[0],
		}, nil
	} else if len(parts) == 2 {
		// Namespace and name provided
		return &KustomizationReference{
			Namespace: parts[0],
			Name:      parts[1],
		}, nil
	} else {
		return nil, fmt.Errorf("invalid kustomization reference format: %s", kustomizationValue)
	}
}

// checkKustomizationHealth checks the health of the kustomization itself and all resources it manages.
// Returns the health status, a human-readable message, the latest failure condition timestamp
// (used by the caller as LastErrorTime so the rollout controller can determine whether the failure
// is pre- or post-retry).
// The fourth result lists one observation per managed resource that is not
// Current, for the dashboard to show which resource is holding the check back.
func (r *KustomizationHealthReconciler) checkKustomizationHealth(ctx context.Context, kustomization *kustomizev1.Kustomization, now metav1.Time) (rolloutv1alpha1.HealthStatus, string, *metav1.Time, []observation.Observation) {
	// First, check the kustomization resource itself
	kustomizationHealth, kustomizationMessage, kustomizationErrorTime, err := r.checkKustomizationResourceHealth(kustomization)
	if err != nil {
		// The controller failed to evaluate; that says nothing about the application.
		return rolloutv1alpha1.HealthStatusPending, fmt.Sprintf("Kustomization health check failed: %v", err), nil, nil
	}

	// If kustomization itself is unhealthy, return that status
	ksUnhealthy := kustomizationHealth == rolloutv1alpha1.HealthStatusUnhealthy
	if ksUnhealthy && (kustomization.Status.Inventory == nil || len(kustomization.Status.Inventory.Entries) == 0) {
		return kustomizationHealth, fmt.Sprintf("Kustomization unhealthy: %s", kustomizationMessage), kustomizationErrorTime,
			readyObservations(kustomization, kustomizationHealth, now)
	}

	// Check if kustomization has inventory
	if kustomization.Status.Inventory == nil || len(kustomization.Status.Inventory.Entries) == 0 {
		// If kustomization is healthy but has no inventory, it might be pending
		if kustomizationHealth == rolloutv1alpha1.HealthStatusPending {
			return rolloutv1alpha1.HealthStatusPending, fmt.Sprintf("Kustomization pending: %s", kustomizationMessage), nil,
				readyObservations(kustomization, rolloutv1alpha1.HealthStatusPending, now)
		}
		return rolloutv1alpha1.HealthStatusPending, "Kustomization has no managed resources", nil,
			readyObservations(kustomization, rolloutv1alpha1.HealthStatusPending, now)
	}

	var errorResources []string
	var v resourceVerdicts

	// Check each managed resource
	for _, entry := range kustomization.Status.Inventory.Entries {
		// Parse the inventory entry
		objMetadata, err := object.ParseObjMetadata(entry.ID)
		if err != nil {
			errorResources = append(errorResources, fmt.Sprintf("%s (parse error: %v)", entry.ID, err))
			if c := collectorFrom(ctx); c != nil {
				c.incomplete = true
			}
			continue
		}

		// Get the resource
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{
			Group:   objMetadata.GroupKind.Group,
			Version: entry.Version,
			Kind:    objMetadata.GroupKind.Kind,
		})

		err = r.Get(ctx, client.ObjectKey{Namespace: objMetadata.Namespace, Name: objMetadata.Name}, obj)
		if err != nil {
			if client.IgnoreNotFound(err) == nil {
				// Resource deleted by kustomize (race between inventory snapshot and fetch) — skip
				if c := collectorFrom(ctx); c != nil {
					c.incomplete = true
				}
				continue
			}
			errorResources = append(errorResources, fmt.Sprintf("%s/%s (get error: %v)", objMetadata.Namespace, objMetadata.Name, err))
			if c := collectorFrom(ctx); c != nil {
				c.incomplete = true
			}
			continue
		}
		if c := collectorFrom(ctx); c != nil {
			if id, ok := workloadIdentity(obj); ok {
				c.members = append(c.members, id)
				c.ready.add(obj, true) // a workload without a time (StatefulSet) falls back to the observation rule
			} else {
				c.ready.add(obj, false) // anything else with a Ready or Available condition counts; the rest says nothing
			}
		}

		// Compute status using kstatus
		result, err := status.Compute(obj)
		if err != nil {
			errorResources = append(errorResources, fmt.Sprintf("%s/%s (status error: %v)", objMetadata.Namespace, objMetadata.Name, err))
			continue
		}
		v.add(obj, objMetadata, result, now)
	}
	unhealthyResources, pendingResources, latestErrorTime, observations := v.unhealthy, v.pending, v.latestErrorTime, v.observations

	// The Kustomization's own verdict stands (the apply failed); the rows of the
	// resources that are still rolling are shown next to it.
	if ksUnhealthy {
		return kustomizationHealth, fmt.Sprintf("Kustomization unhealthy: %s", kustomizationMessage), kustomizationErrorTime,
			withKustomizationRow(kustomization, rolloutv1alpha1.HealthStatusUnhealthy, observations, now)
	}

	// Determine overall health status based on both kustomization and managed resources
	// Real failures win. Errors of our own (unparsable inventory entry, failed GET) mean the
	// check could not run for that resource, so they are Pending, never a failure witness.
	if len(unhealthyResources) > 0 {
		return rolloutv1alpha1.HealthStatusUnhealthy, fmt.Sprintf("Unhealthy resources: %s", strings.Join(unhealthyResources, "; ")), latestErrorTime,
			withKustomizationRow(kustomization, rolloutv1alpha1.HealthStatusUnhealthy, observations, now)
	}

	if len(errorResources) > 0 {
		return rolloutv1alpha1.HealthStatusPending, fmt.Sprintf("Errors: %s", strings.Join(errorResources, "; ")), nil, nil
	}

	if len(pendingResources) > 0 {
		if c := collectorFrom(ctx); c != nil {
			c.notReady = true
		}
		return rolloutv1alpha1.HealthStatusPending, fmt.Sprintf("Pending resources: %s", strings.Join(pendingResources, "; ")), nil,
			withKustomizationRow(kustomization, rolloutv1alpha1.HealthStatusPending, observations, now)
	}

	// All resources are healthy, but check if kustomization itself has any pending status
	if kustomizationHealth == rolloutv1alpha1.HealthStatusPending {
		return rolloutv1alpha1.HealthStatusPending, fmt.Sprintf("Kustomization pending: %s", kustomizationMessage), nil,
			readyObservations(kustomization, rolloutv1alpha1.HealthStatusPending, now)
	}

	return rolloutv1alpha1.HealthStatusHealthy, "Kustomization and all managed resources are healthy", nil, nil
}

// resourceObservation describes one managed resource that is not Current. Failed resources
// are unhealthy; in-progress ones carry no verdict. Workloads draw as a ratio of replicas,
// everything else as a bare state.
func resourceObservation(obj *unstructured.Unstructured, id object.ObjMetadata, msg string, failed bool, now metav1.Time) observation.Observation {
	kind := id.GroupKind.Kind
	name := kind + " " + id.Name
	if id.Namespace != "" {
		name = kind + " " + id.Namespace + "/" + id.Name
	}
	var healthy *bool
	if failed {
		f := false
		healthy = &f
	}
	var o observation.Observation
	if value, total, unit, ok := workloadReplicas(obj, id.GroupKind, failed); ok {
		o = observation.Ratio(name, float64(value), float64(total), unit, healthy, now)
	} else {
		o = observation.State(name, false, now)
		o.Healthy = healthy
	}
	o.Message = observation.Message(msg)
	return o
}

// workloadReplicas reads replica counts from the built-in workload kinds. A progressing
// workload reports updated replicas; a failed one reports ready replicas.
func workloadReplicas(obj *unstructured.Unstructured, gk schema.GroupKind, failed bool) (value, total int64, unit string, ok bool) {
	if gk.Group != groupApps {
		return 0, 0, "", false
	}
	num := func(fields ...string) int64 {
		n, _, _ := unstructured.NestedInt64(obj.Object, fields...)
		return n
	}
	var ready, updated int64
	switch gk.Kind {
	case kindDeployment, "StatefulSet", "ReplicaSet":
		total = 1
		if n, found, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas"); found {
			total = n
		}
		ready, updated = num("status", "readyReplicas"), num("status", "updatedReplicas")
		if gk.Kind == "ReplicaSet" {
			updated = ready
		}
	case "DaemonSet":
		total = num("status", "desiredNumberScheduled")
		ready, updated = num("status", "numberReady"), num("status", "updatedNumberScheduled")
	default:
		return 0, 0, "", false
	}
	if failed {
		return ready, total, "ready", true
	}
	return updated, total, "updated", true
}

// withKustomizationRow sorts and caps the per-resource rows and puts the Kustomization's own
// row first when its Ready condition is not True, so an apply error is shown next to the
// resources that are still rolling. The total stays within observation.Max.
func withKustomizationRow(kustomization *kustomizev1.Kustomization, health rolloutv1alpha1.HealthStatus, rows []observation.Observation, now metav1.Time) []observation.Observation {
	ks := readyObservations(kustomization, health, now)
	rows = observation.Sort(rows)
	if len(ks) > 0 && len(rows) > observation.Max-len(ks) {
		rows = rows[:observation.Max-len(ks)]
	}
	return append(ks, rows...)
}

// readyObservations is the wait: true counterpart: the Kustomization's own Ready condition
// is all there is to show while it is not ready.
func readyObservations(kustomization *kustomizev1.Kustomization, health rolloutv1alpha1.HealthStatus, now metav1.Time) []observation.Observation {
	if health == rolloutv1alpha1.HealthStatusHealthy {
		return nil
	}
	ready := meta.FindStatusCondition(kustomization.Status.Conditions, fluxmeta.ReadyCondition)
	if ready == nil || ready.Status == metav1.ConditionTrue ||
		(ready.ObservedGeneration != 0 && ready.ObservedGeneration < kustomization.Generation) {
		return nil
	}
	o := observation.State("Kustomization "+kustomization.Namespace+"/"+kustomization.Name, false, now)
	if health != rolloutv1alpha1.HealthStatusUnhealthy {
		o.Healthy = nil
	}
	o.Message = observation.Message(ready.Message)
	return []observation.Observation{o}
}

// kustomizationReadyFalsePending are Ready=False reasons that mean "still working on
// it" (or waiting on inputs); any other Ready=False reason is a failure of the
// revision being applied (BuildFailed, ReconciliationFailed, HealthCheckFailed, ...).
func kustomizationReadyFalsePending(reason string) bool {
	switch reason {
	case fluxmeta.HealthCheckCanceledReason, fluxmeta.DependencyNotReadyReason, fluxmeta.ArtifactFailedReason,
		fluxmeta.ProgressingReason, fluxmeta.ProgressingWithRetryReason:
		return true
	}
	return false
}

// kustomizationFailedApply reports a Ready=False with a failure reason for the current
// generation, whatever Reconciling says: kustomize-controller keeps Reconciling=True
// (ProgressingWithRetry) while it retries a revision that fails to build or apply, so
// Ready=False is the verdict and the condition's transition time is the error time.
func kustomizationFailedApply(ks *kustomizev1.Kustomization) (string, *metav1.Time, bool) {
	ready := meta.FindStatusCondition(ks.Status.Conditions, fluxmeta.ReadyCondition)
	if ready == nil || ready.Status != metav1.ConditionFalse || kustomizationReadyFalsePending(ready.Reason) {
		return "", nil, false
	}
	if ready.ObservedGeneration != 0 && ready.ObservedGeneration < ks.Generation {
		return "", nil, false
	}
	t := ready.LastTransitionTime
	return fmt.Sprintf("Kustomization unhealthy (%s): %s", ready.Reason, ready.Message), &t, true
}

// kustomizationSteadyReconcile reports a reconcile of a revision that is already applied:
// Reconciling=True while lastAppliedRevision equals the attempted (target) revision, Ready
// not False, not stalled, and no newer generation under way. That is a periodic
// reconcile, not a change, so it does not make the check Pending.
func kustomizationSteadyReconcile(ks *kustomizev1.Kustomization) bool {
	rec := meta.FindStatusCondition(ks.Status.Conditions, fluxmeta.ReconcilingCondition)
	if rec == nil || rec.Status != metav1.ConditionTrue {
		return false
	}
	if ks.Status.LastAppliedRevision == "" || ks.Status.LastAppliedRevision != ks.Status.LastAttemptedRevision {
		return false
	}
	if ready := meta.FindStatusCondition(ks.Status.Conditions, fluxmeta.ReadyCondition); ready != nil && ready.Status == metav1.ConditionFalse {
		return false
	}
	if st := meta.FindStatusCondition(ks.Status.Conditions, fluxmeta.StalledCondition); st != nil && st.Status == metav1.ConditionTrue {
		return false
	}
	// A new generation (spec change) is being applied.
	if rec.ObservedGeneration > ks.Status.ObservedGeneration || ks.Generation > rec.ObservedGeneration && rec.ObservedGeneration != 0 {
		return false
	}
	return true
}

// checkKustomizationReadyHealth derives health from the Kustomization's Ready condition alone.
// It is only meaningful when kustomize-controller waits for the managed resources (wait: true).
// kstatus cannot be used here: after a failed health check kustomize-controller keeps
// Reconciling=True (ProgressingWithRetry), which kstatus reports as in progress forever.
func checkKustomizationReadyHealth(kustomization *kustomizev1.Kustomization) (rolloutv1alpha1.HealthStatus, string, *metav1.Time) {
	ready := meta.FindStatusCondition(kustomization.Status.Conditions, fluxmeta.ReadyCondition)
	if ready == nil {
		return rolloutv1alpha1.HealthStatusPending, "Kustomization pending: no Ready condition", nil
	}
	if ready.ObservedGeneration != 0 && ready.ObservedGeneration < kustomization.Generation {
		return rolloutv1alpha1.HealthStatusPending, fmt.Sprintf("Kustomization pending: generation %d not yet observed", kustomization.Generation), nil
	}

	if kustomizationSteadyReconcile(kustomization) && ready.Status != metav1.ConditionTrue {
		return rolloutv1alpha1.HealthStatusHealthy, "Kustomization is re-reconciling the applied revision", nil
	}
	switch ready.Status {
	case metav1.ConditionTrue:
		return rolloutv1alpha1.HealthStatusHealthy, fmt.Sprintf("Kustomization is ready: %s", ready.Message), nil
	case metav1.ConditionFalse:
		switch ready.Reason {
		case fluxmeta.HealthCheckCanceledReason, fluxmeta.DependencyNotReadyReason, fluxmeta.ArtifactFailedReason,
			fluxmeta.ProgressingReason, fluxmeta.ProgressingWithRetryReason:
			// A newer reconciliation is under way, or kustomize-controller is waiting on inputs.
			return rolloutv1alpha1.HealthStatusPending, fmt.Sprintf("Kustomization pending (%s): %s", ready.Reason, ready.Message), nil
		}
		t := ready.LastTransitionTime
		return rolloutv1alpha1.HealthStatusUnhealthy, fmt.Sprintf("Kustomization unhealthy (%s): %s", ready.Reason, ready.Message), &t
	default:
		return rolloutv1alpha1.HealthStatusPending, fmt.Sprintf("Kustomization pending (%s): %s", ready.Reason, ready.Message), nil
	}
}

// checkKustomizationResourceHealth checks the health of the kustomization resource itself using kstatus.
// Returns status, message, the failure condition timestamp (nil when not unhealthy), and any error.
func (r *KustomizationHealthReconciler) checkKustomizationResourceHealth(kustomization *kustomizev1.Kustomization) (rolloutv1alpha1.HealthStatus, string, *metav1.Time, error) {
	if msg, t, failed := kustomizationFailedApply(kustomization); failed {
		return rolloutv1alpha1.HealthStatusUnhealthy, msg, t, nil
	}
	if kustomizationSteadyReconcile(kustomization) {
		return rolloutv1alpha1.HealthStatusHealthy, "Kustomization is re-reconciling the applied revision", nil, nil
	}
	// Convert the kustomization to unstructured for kstatus
	obj := &unstructured.Unstructured{}
	err := r.Scheme.Convert(kustomization, obj, nil)
	if err != nil {
		return rolloutv1alpha1.HealthStatusUnhealthy, "", nil, fmt.Errorf("failed to convert kustomization to unstructured: %v", err)
	}

	// Compute status using kstatus
	result, err := status.Compute(obj)
	if err != nil {
		return rolloutv1alpha1.HealthStatusUnhealthy, "", nil, fmt.Errorf("failed to compute kustomization status: %v", err)
	}

	// Get the Ready condition message for additional context
	buildMessage := func(kstatusMsg string) string {
		if readyCondition := meta.FindStatusCondition(kustomization.GetConditions(), "Ready"); readyCondition != nil && readyCondition.Message != "" {
			return fmt.Sprintf("%s: %s", kstatusMsg, readyCondition.Message)
		}
		return kstatusMsg
	}

	switch result.Status {
	case status.CurrentStatus:
		return rolloutv1alpha1.HealthStatusHealthy, buildMessage(result.Message), nil, nil
	case status.InProgressStatus:
		return rolloutv1alpha1.HealthStatusPending, buildMessage(result.Message), nil, nil
	case status.FailedStatus:
		return rolloutv1alpha1.HealthStatusUnhealthy, buildMessage(result.Message), getFailureConditionTime(obj), nil
	case status.TerminatingStatus:
		return rolloutv1alpha1.HealthStatusPending, buildMessage(result.Message), nil, nil
	default:
		return rolloutv1alpha1.HealthStatusUnhealthy, fmt.Sprintf("Unknown status: %s - %s", result.Status, buildMessage(result.Message)), getFailureConditionTime(obj), nil
	}
}

// podContainerFailureTime is the newest time a container of the pod terminated
// (state or lastState), or nil.
func podContainerFailureTime(pod *unstructured.Unstructured) *metav1.Time {
	var newest *metav1.Time
	for _, field := range []string{fieldContainerStatuses, fieldInitContainerStatuses} {
		cs, _, _ := unstructured.NestedSlice(pod.Object, "status", field)
		for _, c := range cs {
			m, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			for _, st := range []string{"state", "lastState"} {
				ts, _, _ := unstructured.NestedString(m, st, "terminated", "finishedAt")
				if ts == "" {
					continue
				}
				t, err := time.Parse(time.RFC3339, ts)
				if err != nil {
					continue
				}
				if mt := metav1.NewTime(t); newest == nil || t.After(newest.Time) {
					newest = &mt
				}
			}
		}
	}
	return newest
}

// getFailureConditionTime returns a witness timestamp for the resource's failure
// state. Prefers Stalled=True (kstatus-standard authoritative failure signal); when
// absent, falls back to the newest lastTransitionTime across any condition so the
// caller still gets a stable witness instead of nil. Returns nil only when the
// object has no conditions with parseable timestamps; the writer then holds the
// check Pending instead of stamping the clock.
func getFailureConditionTime(obj *unstructured.Unstructured) *metav1.Time {
	if obj.GetKind() == kindPod && obj.GetAPIVersion() == "v1" {
		// The failure of a pod is when its container last terminated: that is in the
		// pod's own status, whatever the conditions say.
		if t := podContainerFailureTime(obj); t != nil {
			return t
		}
	}
	conditions, found, err := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if err != nil || !found {
		return nil
	}
	var stalled *metav1.Time
	var newest *metav1.Time
	for _, c := range conditions {
		condMap, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		tsStr, _, _ := unstructured.NestedString(condMap, "lastTransitionTime")
		if tsStr == "" {
			continue
		}
		ts, err := time.Parse(time.RFC3339, tsStr)
		if err != nil {
			continue
		}
		t := metav1.NewTime(ts)
		condType, _, _ := unstructured.NestedString(condMap, "type")
		condStatus, _, _ := unstructured.NestedString(condMap, "status")
		if condType == "Stalled" && condStatus == condTrue {
			if stalled == nil || ts.After(stalled.Time) {
				stalled = &t
			}
		}
		if newest == nil || ts.After(newest.Time) {
			newest = &t
		}
	}
	if stalled != nil {
		return stalled
	}
	return newest
}

// updateHealthCheckStatus updates the HealthCheck status with proper timestamp handling.
// errorTime is the actual failure condition timestamp from the object (nil for non-unhealthy
// statuses). Using the real condition time lets the rollout controller compare it against
// deployment/retry time without needing staleness logic here.
func (r *KustomizationHealthReconciler) updateHealthCheckStatus(ctx context.Context, healthCheck *rolloutv1alpha1.HealthCheck, newStatus rolloutv1alpha1.HealthStatus, newMessage string, errorTime *metav1.Time) (ctrl.Result, error) {
	return r.writeHealthCheckStatus(ctx, healthCheck, newStatus, newMessage, errorTime, nil)
}

// writeHealthCheckStatus is updateHealthCheckStatus plus status.observations, merged so a
// steady state keeps its observedTime and does not churn writes.
func (r *KustomizationHealthReconciler) writeHealthCheckStatus(ctx context.Context, healthCheck *rolloutv1alpha1.HealthCheck, newStatus rolloutv1alpha1.HealthStatus, newMessage string, errorTime *metav1.Time, observations []observation.Observation) (ctrl.Result, error) {
	return r.writeHealthCheckStatusWithFailures(ctx, healthCheck, newStatus, newMessage, errorTime, observations, nil, false)
}

// writeHealthCheckStatusWithFailures also merges the failures seen now into
// status.failures, which is a witness like lastErrorTime: it is only cleared by
// the reset at a new deploy or retry. deferred marks an Unhealthy result whose
// failures are reported by other sources (see classifyKustomizationFailures); it
// is a witness too and is never set back to false here.
func (r *KustomizationHealthReconciler) writeHealthCheckStatusWithFailures(ctx context.Context, healthCheck *rolloutv1alpha1.HealthCheck, newStatus rolloutv1alpha1.HealthStatus, newMessage string, errorTime *metav1.Time, observations []observation.Observation, failures []rolloutv1alpha1.HealthCheckFailure, deferred bool) (ctrl.Result, error) {
	return r.writeHealthCheckStatusFrom(ctx, healthCheck, healthCheck.Status.DeepCopy(), newStatus, newMessage, errorTime, observations, failures, deferred)
}

// writeHealthCheckStatusFrom is writeHealthCheckStatusWithFailures for callers
// that changed healthCheck.Status themselves before the write: before is the
// status as read, so a write that changes nothing but lastEvaluatedTime can be
// told apart and thinned.
func (r *KustomizationHealthReconciler) writeHealthCheckStatusFrom(ctx context.Context, healthCheck *rolloutv1alpha1.HealthCheck, before *rolloutv1alpha1.HealthCheckStatus, newStatus rolloutv1alpha1.HealthStatus, newMessage string, errorTime *metav1.Time, observations []observation.Observation, failures []rolloutv1alpha1.HealthCheckFailure, deferred bool) (ctrl.Result, error) {
	// The write carries the resourceVersion that was read. The object may have been written since (the
	// generic reconciler's reset, another provider pass): a conflict means the verdict computed here
	// was taken from a source reading older than that write, so it is NOT merged into the fresh status
	// (it could be counted as the answer to a reset it predates). The reconcile starts over: the
	// source is read again and evaluated again, on the fresh object, which is the base for every
	// history field (healthySince, observed, failures, lastErrorTime), so none is lost.
	res, err := r.writeHealthCheckStatusOnce(ctx, healthCheck, before, newStatus, newMessage, errorTime, observations, failures, deferred)
	if err != nil && apierrors.IsConflict(err) {
		return ctrl.Result{Requeue: true}, nil
	}
	return res, err
}

func (r *KustomizationHealthReconciler) writeHealthCheckStatusOnce(ctx context.Context, healthCheck *rolloutv1alpha1.HealthCheck, before *rolloutv1alpha1.HealthCheckStatus, newStatus rolloutv1alpha1.HealthStatus, newMessage string, errorTime *metav1.Time, observations []observation.Observation, failures []rolloutv1alpha1.HealthCheckFailure, deferred bool) (ctrl.Result, error) {
	now := metav1.NewTime(r.Clock.Now())

	// An error time comes from the inputs (a condition's transition time, an
	// alert's activeAt, a container's termination time), never from the clock: a
	// verdict of Unhealthy without one is held Pending, since an error stamped
	// "now" would fail whichever attempt happens to be running.
	verdict := newStatus // the provider's own: bake.Observe is told this one
	if newStatus == rolloutv1alpha1.HealthStatusUnhealthy && errorTime == nil {
		newStatus = rolloutv1alpha1.HealthStatusPending
		newMessage = "Unhealthy, but the inputs carry no failure time yet: " + newMessage
	}

	// Check if status has changed
	prevStatus := healthCheck.Status.Status
	statusChanged := prevStatus != newStatus

	// Update status fields
	healthCheck.Status.Status = newStatus
	healthCheck.Status.Message = &newMessage
	merged, _ := observation.Merge(healthCheck.Status.Observations, observations)
	if len(merged) == 0 {
		merged = nil
	}
	healthCheck.Status.Observations = merged
	if len(failures) > 0 {
		// Still present in this reading.
		for i := range failures {
			t := now
			failures[i].LastSeenTime = &t
		}
		if prevStatus == rolloutv1alpha1.HealthStatusUnhealthy {
			healthCheck.Status.Failures = mergeFailures(healthCheck.Status.Failures, failures)
		} else {
			// A new failure after a pause or recovery: merge into the record (it is a
			// witness, never replaced), but an entry seen again starts over at the new
			// firstSeenTime, so a consumer filtering by cutoff still sees it as new.
			healthCheck.Status.Failures = mergeNewFailures(healthCheck.Status.Failures, failures)
		}
	}
	if deferred && newStatus == rolloutv1alpha1.HealthStatusUnhealthy {
		healthCheck.Status.FailuresDeferred = true
	}

	// Update LastChangeTime only if status changed
	if statusChanged {
		healthCheck.Status.LastChangeTime = &now
	}
	// The health history a bake counts from.
	observed := observedFrom(ctx)
	floorOnRecovery(&healthCheck.Status, *before, verdict, now.Time, r.getRequeueInterval(healthCheck))
	bake.Observe(&healthCheck.Status, verdict, observed, now.Time, healthCheck.CreationTimestamp.Time)
	// A bake that keeps restarting explains itself: while the clock the last join restarted
	// is what the bake counts, the message says how many new members and since when.
	if o := healthCheck.Status.Observed; o != nil && o.Joined > 0 && observed != nil && verdict != rolloutv1alpha1.HealthStatusUnhealthy {
		noun := observed.Noun
		if noun == "" {
			noun = "members"
		}
		suffix := fmt.Sprintf(" (%d new %s since %s", o.Joined, noun, o.Since.UTC().Format(time.RFC3339))
		if hs := healthCheck.Status.HealthySince; hs != nil {
			suffix += "; healthy since " + hs.UTC().Format(time.RFC3339)
		}
		msg := *healthCheck.Status.Message + suffix + ")"
		healthCheck.Status.Message = &msg
	}

	// When the objects' own ready time is what the clock counts from, the message says whose.
	if observed != nil && observed.ReadySince != nil && observed.ReadyBy != "" && verdict == rolloutv1alpha1.HealthStatusHealthy {
		if hs := healthCheck.Status.HealthySince; hs != nil && hs.Time.Equal(observed.ReadySince.Truncate(time.Second)) {
			msg := *healthCheck.Status.Message + fmt.Sprintf(" (%s became ready at %s)", observed.ReadyBy, hs.UTC().Format(time.RFC3339))
			healthCheck.Status.Message = &msg
		}
	}

	// LastErrorTime is the time the failure began according to the inputs, so a
	// consumer can tell an error of this attempt from an earlier one without
	// involving this controller. It is a witness: it survives recovery.
	// It only moves forward: another failing object with an older error time must
	// not pull it back before a Rollout's cutoff and erase the witness.
	if newStatus == rolloutv1alpha1.HealthStatusUnhealthy && errorTime != nil &&
		(healthCheck.Status.LastErrorTime == nil || errorTime.After(healthCheck.Status.LastErrorTime.Time)) {
		healthCheck.Status.LastErrorTime = errorTime
	}

	// Set requeue interval - use configured value or default to 30 seconds
	requeueAfter := r.getRequeueInterval(healthCheck)

	// No periodic stamp. A steady check writes nothing; a real change is written with its time.
	if !changedForReal(before, &healthCheck.Status) {
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	healthCheck.Status.LastEvaluatedTime = &now

	// Update the status
	if err := r.Status().Update(ctx, healthCheck); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// getRequeueInterval extracts the requeue interval from HealthCheck annotations
func (r *KustomizationHealthReconciler) getRequeueInterval(healthCheck *rolloutv1alpha1.HealthCheck) time.Duration {
	// Default requeue interval
	defaultInterval := 30 * time.Second

	if healthCheck.Annotations == nil {
		return defaultInterval
	}

	// Look for requeue interval annotation
	// Format: healthcheck.kuberik.com/requeue-interval: "60s", "2m", "300s", etc.
	requeueIntervalAnnotation := "healthcheck.kuberik.com/requeue-interval"

	if intervalStr, exists := healthCheck.Annotations[requeueIntervalAnnotation]; exists {
		if interval, err := time.ParseDuration(intervalStr); err == nil {
			// Ensure minimum interval of 5 seconds to prevent excessive load
			if interval < 5*time.Second {
				return 5 * time.Second
			}
			return interval
		}
		// If parsing fails, use default interval
	}

	return defaultInterval
}

// findHealthChecksForKustomization maps Kustomization events to HealthCheck reconciliation requests
func (r *KustomizationHealthReconciler) findHealthChecksForKustomization(ctx context.Context, obj client.Object) []reconcile.Request {
	var requests []reconcile.Request

	kustomization, ok := obj.(*kustomizev1.Kustomization)
	if !ok {
		return requests
	}

	// List all HealthChecks to find ones that reference this Kustomization
	healthCheckList := &rolloutv1alpha1.HealthCheckList{}
	if err := r.List(ctx, healthCheckList); err != nil {
		logf.FromContext(ctx).Error(err, "failed to list HealthChecks")
		return requests
	}

	for _, healthCheck := range healthCheckList.Items {
		// Check if this is a kustomization health check
		if healthCheck.Spec.Class == nil || *healthCheck.Spec.Class != healthCheckClassKustomization {
			continue
		}

		// Check if this HealthCheck references the Kustomization
		if r.healthCheckReferencesKustomization(&healthCheck, kustomization) {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: healthCheck.Namespace,
					Name:      healthCheck.Name,
				},
			})
		}
	}

	return requests
}

// healthCheckReferencesKustomization checks if a HealthCheck references a specific Kustomization
func (r *KustomizationHealthReconciler) healthCheckReferencesKustomization(healthCheck *rolloutv1alpha1.HealthCheck, kustomization *kustomizev1.Kustomization) bool {
	if healthCheck.Annotations == nil {
		return false
	}

	kustomizationAnnotation := "healthcheck.kuberik.com/kustomization"
	kustomizationValue, exists := healthCheck.Annotations[kustomizationAnnotation]
	if !exists {
		return false
	}

	// Parse the kustomization reference
	parts := strings.Split(kustomizationValue, "/")
	var referencedNamespace, referencedName string

	if len(parts) == 1 {
		// Only name provided, use same namespace as HealthCheck
		referencedNamespace = healthCheck.Namespace
		referencedName = parts[0]
	} else if len(parts) == 2 {
		// Namespace and name provided
		referencedNamespace = parts[0]
		referencedName = parts[1]
	} else {
		// Invalid format
		return false
	}

	// Check if the referenced Kustomization matches the current one
	return referencedNamespace == kustomization.Namespace && referencedName == kustomization.Name
}

// SetupWithManager sets up the controller with the Manager.
func (r *KustomizationHealthReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&rolloutv1alpha1.HealthCheck{}, healthCheckChanges()).
		Watches(
			&kustomizev1.Kustomization{},
			handler.EnqueueRequestsFromMapFunc(r.findHealthChecksForKustomization),
		).
		Named("kustomizationhealth").
		Complete(r)
}

type observedCtxKey struct{}

// withObserved carries what the check observes (see bake.Observe) to the status write:
// the write is shared by the Kustomization, HelmRelease and kstatus classes, each of
// which has its own identity.
func withObserved(ctx context.Context, o *bake.Observed) context.Context {
	return context.WithValue(ctx, observedCtxKey{}, o)
}

func observedFrom(ctx context.Context) *bake.Observed {
	o, _ := ctx.Value(observedCtxKey{}).(*bake.Observed)
	return o
}

// kustomizationObserved is the identity of a Kustomization-class check: the applied
// revision, the generation Flux last reconciled (the Ready condition's, else
// status.observedGeneration) and the identities of the inventory workloads (UID and
// template hash, never replicas). A Deployment whose new template only shows up one
// reading after the revision changed is a second join, so the clock restarts when what
// runs really changed; a scale (HPA) is none.
func kustomizationObserved(ks *kustomizev1.Kustomization, workloads []string) *bake.Observed {
	gen := ks.Status.ObservedGeneration
	for _, c := range ks.Status.Conditions {
		if c.Type == approvalReadyCondition && c.ObservedGeneration != 0 {
			gen = c.ObservedGeneration
		}
	}
	members := make([]string, 0, 2+len(workloads))
	members = append(members,
		"revision="+ks.Status.LastAppliedRevision,
		"generation="+strconv.FormatInt(gen, 10),
	)
	for _, w := range workloads {
		members = append(members, "workload="+w)
	}
	return &bake.Observed{Members: members, Noun: "changes"}
}
