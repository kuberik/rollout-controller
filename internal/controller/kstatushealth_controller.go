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
	"strings"
	"time"

	"github.com/fluxcd/cli-utils/pkg/kstatus/status"
	"github.com/fluxcd/cli-utils/pkg/object"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
	"github.com/kuberik/rollout-controller/pkg/healthcheck/observation"
)

// podCrashLoopRestarts is how many restarts a CrashLoopBackOff container needs
// before the check counts it as a failure. Below it the pod is still starting.
const podCrashLoopRestarts = 3

// KStatusHealthReconciler evaluates HealthChecks of class kstatus: it resolves
// the target of the ResourceHealthCheck named by spec.sourceRef and runs kstatus
// on every object the target selects.
type KStatusHealthReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Clock  Clock
}

// Reconcile evaluates one kstatus-class HealthCheck.
func (r *KStatusHealthReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	healthCheck := &rolloutv1alpha1.HealthCheck{}
	if err := r.Get(ctx, req.NamespacedName, healthCheck); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if healthCheck.Spec.Class == nil || *healthCheck.Spec.Class != healthCheckClassKStatus {
		return ctrl.Result{}, nil
	}
	w := &KustomizationHealthReconciler{Client: r.Client, Scheme: r.Scheme, Clock: r.Clock}
	// A check that cannot run says nothing about the application: Pending, never a failure witness.
	pending := func(msg string) (ctrl.Result, error) {
		return w.updateHealthCheckStatus(ctx, healthCheck, rolloutv1alpha1.HealthStatusPending, msg, nil)
	}

	ref := healthCheck.Spec.SourceRef
	if ref == nil || ref.Kind != "ResourceHealthCheck" {
		return pending("HealthCheck of class kstatus needs spec.sourceRef to a ResourceHealthCheck")
	}
	rhc := &rolloutv1alpha1.ResourceHealthCheck{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: healthCheck.Namespace, Name: ref.Name}, rhc); err != nil {
		return pending(fmt.Sprintf("Cannot read ResourceHealthCheck %s: %v", ref.Name, err))
	}
	if rhc.Spec.Target.AppliedBy != nil {
		return pending("target.appliedBy is evaluated by the kustomization and helmrelease classes, not kstatus")
	}

	now := metav1.NewTime(r.Clock.Now())
	objs, err := r.selectTargets(ctx, rhc)
	if err != nil {
		return pending(fmt.Sprintf("Cannot resolve target: %v", err))
	}
	before := healthCheck.Status.DeepCopy()
	// What this check observes: the objects it selects (identity.go). One joining, a pod
	// restarting or a template moving restarts the bake clock when the check is Healthy;
	// one leaving does not.
	ctx = withObserved(ctx, targetsObserved(objs, rhc.Spec.Target.Name))
	book := newSuspectBook(healthCheck.Status.FailureSuspects, w.getRequeueInterval(healthCheck))
	out := r.evaluate(objs, now, book)
	if o := observedFrom(ctx); o != nil {
		o.NotReady = out.notReady
	}
	healthCheck.Status.FailureSuspects = capSuspects(book.next)
	return w.writeHealthCheckStatusFrom(ctx, healthCheck, before, out.health, out.message, out.errorTime, out.observations, out.failures, false)
}

// selectTargets lists the objects the target names: group/kind in the target
// namespace (default: the ResourceHealthCheck's), narrowed by exact name and by
// label selector.
func (r *KStatusHealthReconciler) selectTargets(ctx context.Context, rhc *rolloutv1alpha1.ResourceHealthCheck) ([]*unstructured.Unstructured, error) {
	t := rhc.Spec.Target
	gk := schema.GroupKind{Group: t.Group, Kind: t.Kind}
	mapping, err := r.RESTMapper().RESTMapping(gk)
	if err != nil {
		return nil, fmt.Errorf("kind %s is not served: %w", gk, err)
	}
	ns := t.Namespace
	if ns == "" {
		ns = rhc.Namespace
	}
	if mapping.Scope.Name() != meta.RESTScopeNameNamespace {
		ns = ""
	}
	var sel labels.Selector = labels.Everything()
	if t.Selector != nil {
		if sel, err = metav1.LabelSelectorAsSelector(t.Selector); err != nil {
			return nil, fmt.Errorf("invalid selector: %w", err)
		}
	}
	if t.Name != "" {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(mapping.GroupVersionKind)
		if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: t.Name}, obj); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
		if !sel.Matches(labels.Set(obj.GetLabels())) {
			return nil, nil
		}
		return []*unstructured.Unstructured{obj}, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(mapping.GroupVersionKind.GroupVersion().WithKind(mapping.GroupVersionKind.Kind + "List"))
	opts := []client.ListOption{client.MatchingLabelsSelector{Selector: sel}}
	if ns != "" {
		opts = append(opts, client.InNamespace(ns))
	}
	if err := r.List(ctx, list, opts...); err != nil {
		return nil, err
	}
	out := make([]*unstructured.Unstructured, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, &list.Items[i])
	}
	return out, nil
}

// kstatusOutcome is the verdict over a set of objects.
type kstatusOutcome struct {
	health       rolloutv1alpha1.HealthStatus
	message      string
	errorTime    *metav1.Time
	observations []observation.Observation
	failures     []rolloutv1alpha1.HealthCheckFailure
	// notReady: the objects were read and one of them is not ready (an observed-not-ready
	// Pending). False for a Pending that is blind or that selects nothing.
	notReady bool
}

// suspectBook is the pods suspected in the previous evaluation, and the ones
// suspected in this one. A pod failure is reported only when the pod has been a
// suspect for at least minGap (the check's requeue interval): one reading never
// fails a check, and neither do two readings taken back to back, which is what
// the write of a first suspect triggers.
type suspectBook struct {
	prev   map[string]metav1.Time
	next   []rolloutv1alpha1.HealthCheckSuspect
	minGap time.Duration
}

func newSuspectBook(prev []rolloutv1alpha1.HealthCheckSuspect, minGap time.Duration) *suspectBook {
	b := &suspectBook{prev: map[string]metav1.Time{}, minGap: minGap}
	for _, s := range prev {
		b.prev[s.Source] = s.FirstSeenTime
	}
	return b
}

// confirm reports whether a failing source has been suspected for at least
// minGap, and records it as a suspect for the next evaluation.
func (b *suspectBook) confirm(source string, now metav1.Time) bool {
	first, was := b.prev[source]
	if !was {
		first = now
	}
	b.next = append(b.next, rolloutv1alpha1.HealthCheckSuspect{Source: source, FirstSeenTime: first})
	return was && now.Sub(first.Time) >= b.minGap
}

// objectVerdict is one object's result. counted is false for objects that must
// not weigh on the check (an evicted pod). failure overrides the classification
// of a Failed result.
type objectVerdict struct {
	result  *status.Result
	counted bool
	failure *rolloutv1alpha1.HealthCheckFailure
}

// evaluate runs kstatus on each object, with the pod rule on top, and folds the results the way the kustomization check does: a real
// failure wins, an error of our own is Pending, an empty selection is Pending.
func (r *KStatusHealthReconciler) evaluate(objs []*unstructured.Unstructured, now metav1.Time, book *suspectBook) kstatusOutcome {
	var v resourceVerdicts
	var errs []string
	var failures []rolloutv1alpha1.HealthCheckFailure
	counted := 0
	for _, obj := range objs {
		id := object.UnstructuredToObjMetadata(obj)
		verdict, err := r.verdict(obj, now, book)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s/%s (%v)", obj.GetNamespace(), obj.GetName(), err))
			continue
		}
		if !verdict.counted {
			continue
		}
		counted++
		v.add(obj, id, verdict.result, now)
		if verdict.result.Status == status.FailedStatus {
			if verdict.failure != nil {
				failures = append(failures, *verdict.failure)
			} else {
				f, _ := classifyFailedObject(obj, id.GroupKind, verdict.result.Message, now)
				failures = append(failures, f)
			}
		}
	}
	switch {
	case len(v.unhealthy) > 0:
		return kstatusOutcome{rolloutv1alpha1.HealthStatusUnhealthy, "Unhealthy resources: " + strings.Join(v.unhealthy, "; "),
			v.latestErrorTime, observation.Sort(v.observations), failures, false}
	case len(errs) > 0:
		return kstatusOutcome{health: rolloutv1alpha1.HealthStatusPending, message: "Errors: " + strings.Join(errs, "; ")}
	case counted == 0:
		return kstatusOutcome{health: rolloutv1alpha1.HealthStatusPending, message: "ResourceHealthCheck selects no objects: no resources match its target"}
	case len(v.pending) > 0:
		return kstatusOutcome{health: rolloutv1alpha1.HealthStatusPending, message: "Pending resources: " + strings.Join(v.pending, "; "),
			observations: observation.Sort(v.observations), notReady: true}
	}
	return kstatusOutcome{health: rolloutv1alpha1.HealthStatusHealthy, message: fmt.Sprintf("%d resource(s) healthy", counted)}
}

func capSuspects(s []rolloutv1alpha1.HealthCheckSuspect) []rolloutv1alpha1.HealthCheckSuspect {
	if len(s) > maxFailures {
		s = s[:maxFailures]
	}
	return s
}

// verdict applies the kind-specific rules, then falls back to plain kstatus.
func (r *KStatusHealthReconciler) verdict(obj *unstructured.Unstructured, now metav1.Time, book *suspectBook) (objectVerdict, error) {
	gk := obj.GroupVersionKind().GroupKind()
	switch {
	case gk.Group == "" && gk.Kind == kindPod:
		res, counted := confirmedPodResult(obj, now, book)
		v := objectVerdict{result: res, counted: counted}
		if counted && res.Status == status.FailedStatus {
			v.failure = podFailure(obj, obj, res, now)
		}
		return v, nil
	}
	res, err := status.Compute(obj)
	if err != nil {
		return objectVerdict{}, fmt.Errorf("status error: %w", err)
	}
	return objectVerdict{result: res, counted: true}, nil
}

func newResult(s status.Status, msg string) *status.Result {
	return &status.Result{Status: s, Message: msg, Conditions: []status.Condition{}}
}

// podResult is kstatus plus the pod rules: a crash loop counts only as
// CrashLoopBackOff with at least podCrashLoopRestarts restarts (fewer is still
// starting); an unschedulable pod stays in progress; a pod in phase Failed
// (evicted) is not counted at all.
func podResult(pod *unstructured.Unstructured) (res *status.Result, counted bool) {
	phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase")
	if phase == "Failed" {
		return nil, false
	}
	var looping, starting []string
	for _, field := range []string{fieldContainerStatuses, fieldInitContainerStatuses} {
		css, _, _ := unstructured.NestedSlice(pod.Object, "status", field)
		for _, c := range css {
			cs, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			reason, _, _ := unstructured.NestedString(cs, "state", "waiting", "reason")
			if reason != "CrashLoopBackOff" {
				continue
			}
			name, _, _ := unstructured.NestedString(cs, "name")
			restarts, _, _ := unstructured.NestedInt64(cs, "restartCount")
			if restarts >= podCrashLoopRestarts {
				looping = append(looping, name)
			} else {
				starting = append(starting, name)
			}
		}
	}
	if len(looping) > 0 {
		return newResult(status.FailedStatus, "Containers in CrashLoopBackOff: "+strings.Join(looping, ",")), true
	}
	if len(starting) > 0 {
		return newResult(status.InProgressStatus, "Containers restarting: "+strings.Join(starting, ",")), true
	}
	if conds, _, _ := unstructured.NestedSlice(pod.Object, "status", "conditions"); phase == phasePending {
		for _, c := range conds {
			cm, _ := c.(map[string]interface{})
			t, _, _ := unstructured.NestedString(cm, "type")
			st, _, _ := unstructured.NestedString(cm, "status")
			rs, _, _ := unstructured.NestedString(cm, "reason")
			if t == "PodScheduled" && st == "False" && rs == "Unschedulable" {
				return newResult(status.InProgressStatus, "Pod could not be scheduled"), true
			}
		}
	}
	r, err := status.Compute(pod)
	if err != nil {
		return newResult(status.InProgressStatus, "Pod status unknown: "+err.Error()), true
	}
	return r, true
}

// confirmedPodResult is podResult with the confirmation rule: a failing pod is a
// suspect and stays in progress until it has been failing for the book's minGap.
func confirmedPodResult(pod *unstructured.Unstructured, now metav1.Time, book *suspectBook) (*status.Result, bool) {
	res, counted := podResult(pod)
	if !counted || res.Status != status.FailedStatus {
		return res, counted
	}
	if !book.confirm(failureSource("Pod", pod.GetNamespace(), pod.GetName()), now) {
		return newResult(status.InProgressStatus, "Failure seen, waiting to confirm: "+res.Message), true
	}
	return res, true
}

// podFailure is the failure entry for a crash-looping pod; owner supplies the
// severity annotation (the pod itself, or the object it belongs to).
func podFailure(pod, owner *unstructured.Unstructured, res *status.Result, now metav1.Time) *rolloutv1alpha1.HealthCheckFailure {
	sev, note := severityFrom(owner.GetAnnotations())
	return &rolloutv1alpha1.HealthCheckFailure{
		Source:        failureSource("Pod", pod.GetNamespace(), pod.GetName()),
		Kind:          rolloutv1alpha1.FailureKindNotReady,
		Severity:      sev,
		Reason:        "ContainerCrashLooping",
		Message:       observation.Message(withNote(res.Message, note)),
		FirstSeenTime: now,
	}
}

// findHealthChecksForResourceHealthCheck maps a ResourceHealthCheck to its HealthCheck.
func findHealthChecksForResourceHealthCheck(_ context.Context, obj client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}}}
}

// SetupWithManager sets up the controller with the Manager. Targets are
// re-read on every requeue (30s by default); the check does not watch them,
// because the kinds a target can name are open-ended.
func (r *KStatusHealthReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&rolloutv1alpha1.HealthCheck{}, healthCheckChanges()).
		Watches(&rolloutv1alpha1.ResourceHealthCheck{}, handler.EnqueueRequestsFromMapFunc(findHealthChecksForResourceHealthCheck)).
		Named("kstatushealth").
		Complete(r)
}

// targetsObserved is the identity of a kstatus-class check over the selected objects
// (identity.go). Pods that are not what runs (evicted, finished Job pods) are not in it.
func targetsObserved(objs []*unstructured.Unstructured, name string) *bake.Observed {
	o := &bake.Observed{Members: make([]string, 0, len(objs)), Noun: "pods"}
	var ready readyTimes
	for _, u := range objs {
		if u.GetKind() == "Pod" {
			// Not what runs: an evicted pod (not counted by the pod rules) and a finished one
			// (a Job or CronJob pod that matches the selector).
			if phase, _, _ := unstructured.NestedString(u.Object, "status", "phase"); phase == "Succeeded" {
				continue
			}
			if _, counted := podResult(u); !counted {
				continue
			}
		} else {
			o.Noun = "objects"
		}
		o.Members = append(o.Members, objectIdentity(u))
		ready.add(u, true)
	}
	o.ReadySince, o.ReadyBy, o.Untimed = ready.latest, ready.by, ready.untimed
	if len(o.Members) == 0 && name != "" {
		// A target that names an object expects it: it missing is Pending, not "nothing to
		// check". A member that is not an object keeps the count above zero (bake.Evaluate's
		// NotApplicable is for label selectors); the object appearing is a join.
		o.Members = []string{"missing=" + name}
	}
	return o
}
