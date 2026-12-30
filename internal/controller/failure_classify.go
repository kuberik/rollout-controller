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
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/fluxcd/cli-utils/pkg/kstatus/status"
	"github.com/fluxcd/cli-utils/pkg/object"
	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/healthcheck/observation"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// maxFailures mirrors the MaxItems on HealthCheckStatus.Failures.
const maxFailures = 16

const (
	groupKuberikRollout = "rollout.kuberik.com"
	groupKruiseRollout  = "rollouts.kruise.io"

	reasonRolloutTestFailed         = "RolloutTestFailed"
	reasonBakeCheckFailed           = "BakeCheckFailed" // the Kruise step gate: a step check failed
	reasonRolloutFailed             = "RolloutFailed"   // the Kruise step gate: the kuberik Rollout itself failed
	reasonJobFailed                 = "JobFailed"
	reasonStepReadyTimeoutExceeded  = "StepReadyTimeoutExceeded"
	reasonProgressDeadlineExceeded  = "ProgressDeadlineExceeded"
	reasonHealthCheckFailed         = "HealthCheckFailed"
	maxUnclassifiedReason           = 64
	failureSourceKustomizationLabel = "Kustomization"
)

// applyFailedReasons are the Kustomization Ready=False reasons that mean the
// manifests could not be built or applied.
var applyFailedReasons = map[string]bool{
	"BuildFailed":          true,
	"ReconciliationFailed": true,
	"PruneFailed":          true,
	"InvalidCELExpression": true,
	"InvalidPath":          true,
	"InvalidURL":           true,
}

// failureSource names an object the way the dashboard shows it: "Kind ns/name".
func failureSource(kind, namespace, name string) string {
	if namespace == "" {
		return kind + " " + name
	}
	return kind + " " + namespace + "/" + name
}

// severityFrom reads kuberik.com/severity from annotations. An absent annotation
// gives "" (unmarked). A value other than Critical or Warning is treated as
// Critical, and note says so for the failure's message.
func severityFrom(annotations map[string]string) (sev rolloutv1alpha1.FailureSeverity, note string) {
	v, ok := annotations[rolloutv1alpha1.SeverityAnnotation]
	if !ok {
		return "", ""
	}
	switch rolloutv1alpha1.FailureSeverity(v) {
	case rolloutv1alpha1.FailureSeverityCritical, rolloutv1alpha1.FailureSeverityWarning:
		return rolloutv1alpha1.FailureSeverity(v), ""
	}
	return rolloutv1alpha1.FailureSeverityCritical, fmt.Sprintf("unknown %s %q, treated as Critical", rolloutv1alpha1.SeverityAnnotation, short(v))
}

// withNote puts a note in front of a failure message, where truncation spares it.
func withNote(msg, note string) string {
	if note == "" {
		return msg
	}
	if msg == "" {
		return note
	}
	return note + ": " + msg
}

// conditionReason returns the reason of the named condition, empty when absent.
func conditionReason(obj *unstructured.Unstructured, condType string) string {
	conds, ok, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !ok {
		return ""
	}
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _, _ := unstructured.NestedString(m, "type"); t == condType {
			reason, _, _ := unstructured.NestedString(m, "reason")
			return reason
		}
	}
	return ""
}

// conditionMessage is conditionReason for the message.
func conditionMessage(obj *unstructured.Unstructured, condType string) string {
	conds, ok, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	if !ok {
		return ""
	}
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		if t, _, _ := unstructured.NestedString(m, "type"); t == condType {
			msg, _, _ := unstructured.NestedString(m, "message")
			return msg
		}
	}
	return ""
}

// stepCheckRE reads the failing step check out of the gate's Stalled message:
// "Health check <namespace>/<name> failed for canary ...".
var stepCheckRE = regexp.MustCompile(`^Health check (\S+) failed`)

func short(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxUnclassifiedReason {
		return s[:maxUnclassifiedReason]
	}
	return s
}

// classifyFailedObject turns one inventory object whose kstatus is Failed into a
// failure entry. derived is true for a Kruise Rollout stalled on a failed test:
// the test is the failure, the Rollout only shows it.
func classifyFailedObject(obj *unstructured.Unstructured, gk schema.GroupKind, msg string, now metav1.Time) (f rolloutv1alpha1.HealthCheckFailure, derived bool) {
	sev, note := severityFrom(obj.GetAnnotations())
	f = rolloutv1alpha1.HealthCheckFailure{
		Source:        failureSource(gk.Kind, obj.GetNamespace(), obj.GetName()),
		Severity:      sev,
		Message:       observation.Message(withNote(msg, note)),
		FirstSeenTime: now,
	}
	switch {
	case gk.Group == groupKuberikRollout && gk.Kind == "RolloutTest":
		f.Kind, f.Reason = rolloutv1alpha1.FailureKindTestFailed, reasonRolloutTestFailed
	case gk.Group == "batch" && gk.Kind == "Job":
		f.Kind, f.Reason = rolloutv1alpha1.FailureKindTestFailed, reasonJobFailed
	case gk.Group == groupKruiseRollout && gk.Kind == kindRollout:
		reason := conditionReason(obj, "Stalled")
		switch reason {
		case reasonRolloutTestFailed:
			f.Kind, f.Reason = rolloutv1alpha1.FailureKindTestFailed, reason
			derived = true
		case reasonStepReadyTimeoutExceeded:
			f.Kind, f.Reason = rolloutv1alpha1.FailureKindNotReady, reason
		case reasonBakeCheckFailed:
			// A step check failed and stalled the Kruise Rollout: the step check is the
			// failure (named, with the gate's own sentence), the Kruise Rollout only shows it.
			stalled := conditionMessage(obj, "Stalled")
			if m := stepCheckRE.FindStringSubmatch(stalled); m != nil {
				if ns, name, ok := strings.Cut(m[1], "/"); ok {
					f.Source = failureSource("HealthCheck", ns, name)
				}
			}
			f.Kind, f.Reason = rolloutv1alpha1.FailureKindNotReady, reason
			f.Message = observation.Message(withNote(stalled, note))
			f.FirstSeenTime = stalledSince(obj, f.FirstSeenTime)
		case reasonRolloutFailed:
			// The gate reacting to the kuberik Rollout's own failure. It is not a failure of
			// its own, and it must never count against a later attempt: it carries the time
			// the gate set it, not the time it was noticed.
			f.Kind, f.Reason = rolloutv1alpha1.FailureKindUnclassified, reason
			f.FirstSeenTime = stalledSince(obj, f.FirstSeenTime)
		default:
			f.Kind, f.Reason = rolloutv1alpha1.FailureKindUnclassified, short(msg)
		}
	case gk.Group == "apps" && gk.Kind == kindDeployment:
		if reason := conditionReason(obj, "Progressing"); reason == reasonProgressDeadlineExceeded {
			f.Kind, f.Reason = rolloutv1alpha1.FailureKindNotReady, reason
		} else {
			f.Kind, f.Reason = rolloutv1alpha1.FailureKindUnclassified, short(msg)
		}
	default:
		f.Kind, f.Reason = rolloutv1alpha1.FailureKindUnclassified, short(msg)
	}
	return f, derived
}

// stalledSince is when the object's Stalled condition last became True, else def.
func stalledSince(obj *unstructured.Unstructured, def metav1.Time) metav1.Time {
	if t := getFailureConditionTime(obj); t != nil {
		return *t
	}
	return def
}

// dropDerived removes the Kruise Rollout entries whose RolloutTests are in the
// inventory, whatever phase those tests are in: the tests decide, each by its own
// severity. derivedIdx maps an entry to its Kruise Rollout key (namespace/name);
// testedRollouts holds namespace/spec.rolloutName of every RolloutTest walked.
// dropped reports whether any entry was removed.
func dropDerived(entries []rolloutv1alpha1.HealthCheckFailure, derivedIdx map[int]string, testedRollouts map[string]bool) (out []rolloutv1alpha1.HealthCheckFailure, dropped bool) {
	out = make([]rolloutv1alpha1.HealthCheckFailure, 0, len(entries))
	for i, e := range entries {
		if key, ok := derivedIdx[i]; ok && testedRollouts[key] {
			dropped = true
			continue
		}
		out = append(out, e)
	}
	return out, dropped
}

// inventoryFailures walks the Kustomization's inventory and classifies every
// object kstatus reports as Failed. explained reports that a failing Kruise
// Rollout was left to its RolloutTests: the failure is accounted for even when
// no test is Failed in this pass (the test's own entry is in the witness from an
// earlier pass, or comes with a later one).
func inventoryFailures(ctx context.Context, c client.Reader, ks *kustomizev1.Kustomization, now metav1.Time) (found []rolloutv1alpha1.HealthCheckFailure, explained bool) {
	if ks.Status.Inventory == nil {
		return nil, false
	}
	entries := make([]rolloutv1alpha1.HealthCheckFailure, 0, len(ks.Status.Inventory.Entries))
	derivedIdx := map[int]string{}
	testedRollouts := map[string]bool{}
	for _, entry := range ks.Status.Inventory.Entries {
		id, err := object.ParseObjMetadata(entry.ID)
		if err != nil {
			continue
		}
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{Group: id.GroupKind.Group, Version: entry.Version, Kind: id.GroupKind.Kind})
		if err := c.Get(ctx, client.ObjectKey{Namespace: id.Namespace, Name: id.Name}, obj); err != nil {
			continue
		}
		if id.GroupKind.Group == groupKuberikRollout && id.GroupKind.Kind == "RolloutTest" {
			if name, _, _ := unstructured.NestedString(obj.Object, "spec", "rolloutName"); name != "" {
				testedRollouts[obj.GetNamespace()+"/"+name] = true
			}
		}
		res, err := status.Compute(obj)
		if err != nil || res.Status != status.FailedStatus {
			continue
		}
		if id.GroupKind.Group == groupKruiseRollout && id.GroupKind.Kind == "Rollout" && conditionReason(obj, "Stalled") == reasonRolloutFailed {
			continue // explained by the kuberik Rollout's own failure: never a failure source
		}
		f, derived := classifyFailedObject(obj, id.GroupKind, res.Message, now)
		if f.Reason == reasonBakeCheckFailed {
			// The step check's own severity decides, not the Kruise Rollout's.
			if ns, name, ok := strings.Cut(strings.TrimPrefix(f.Source, "HealthCheck "), "/"); ok && strings.HasPrefix(f.Source, "HealthCheck ") {
				var step rolloutv1alpha1.HealthCheck
				if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &step); err == nil {
					sev, note := severityFrom(step.Annotations)
					f.Severity = sev
					f.Message = observation.Message(withNote(f.Message, note))
				}
			}
		}
		if derived {
			derivedIdx[len(entries)] = obj.GetNamespace() + "/" + obj.GetName()
		}
		entries = append(entries, f)
	}
	return dropDerived(entries, derivedIdx, testedRollouts)
}

// classifyKustomizationFailures says what is failing for an Unhealthy
// kustomization check. It returns an empty list only when the failing objects
// are Kruise Rollouts left to their RolloutTests (see inventoryFailures); then
// deferred is true, so the check can say the failure is accounted for elsewhere.
func classifyKustomizationFailures(ctx context.Context, c client.Reader, ks *kustomizev1.Kustomization, now metav1.Time) (failures []rolloutv1alpha1.HealthCheckFailure, deferred bool) {
	src := failureSource(failureSourceKustomizationLabel, ks.Namespace, ks.Name)
	own := func(kind rolloutv1alpha1.FailureKind, reason, msg string) ([]rolloutv1alpha1.HealthCheckFailure, bool) {
		sev, note := severityFrom(ks.GetAnnotations())
		return []rolloutv1alpha1.HealthCheckFailure{{
			Source: src, Kind: kind, Reason: reason, Message: observation.Message(withNote(msg, note)),
			Severity: sev, FirstSeenTime: now,
		}}, false
	}
	ready := meta.FindStatusCondition(ks.Status.Conditions, fluxmeta.ReadyCondition)
	readyReason, readyMsg := "", ""
	if ready != nil && ready.Status == metav1.ConditionFalse {
		readyReason, readyMsg = ready.Reason, ready.Message
		if applyFailedReasons[readyReason] {
			return own(rolloutv1alpha1.FailureKindApplyFailed, readyReason, readyMsg)
		}
	}
	// A Kruise Rollout stalled on its tests is explained by those tests, whatever
	// phase they are in right now. Falling back to the Kustomization's own entry
	// here would add a failure of its own and override the test's severity.
	if found, explained := inventoryFailures(ctx, c, ks, now); len(found) > 0 || explained {
		return found, len(found) == 0
	}
	if readyReason == reasonHealthCheckFailed {
		return own(rolloutv1alpha1.FailureKindNotReady, reasonHealthCheckFailed, readyMsg)
	}
	reason := readyReason
	if reason == "" {
		reason = "Unhealthy"
	}
	return own(rolloutv1alpha1.FailureKindUnclassified, short(reason), readyMsg)
}

// mergeFailures folds the failures seen now into the recorded ones. Entries are
// keyed by source and kind and keep their first-seen time; entries no longer
// failing stay (the witness), so the list only shrinks by reset. At most
// maxFailures are kept, the newest ones, oldest first.
func mergeFailures(recorded, current []rolloutv1alpha1.HealthCheckFailure) []rolloutv1alpha1.HealthCheckFailure {
	return mergeFailuresKeep(recorded, current, true)
}

// mergeNewFailures is mergeFailures for failures that began after the check was
// last not Unhealthy: nothing recorded is dropped, but an entry seen again takes
// the new firstSeenTime instead of keeping the old one.
func mergeNewFailures(recorded, current []rolloutv1alpha1.HealthCheckFailure) []rolloutv1alpha1.HealthCheckFailure {
	return mergeFailuresKeep(recorded, current, false)
}

func mergeFailuresKeep(recorded, current []rolloutv1alpha1.HealthCheckFailure, keepFirstSeen bool) []rolloutv1alpha1.HealthCheckFailure {
	out := make([]rolloutv1alpha1.HealthCheckFailure, len(recorded))
	copy(out, recorded)
	for _, f := range current {
		idx := -1
		for i := range out {
			if out[i].Source == f.Source && out[i].Kind == f.Kind {
				idx = i
				break
			}
		}
		if idx >= 0 {
			if keepFirstSeen {
				f.FirstSeenTime = out[idx].FirstSeenTime
			}
			out[idx] = f
			continue
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].FirstSeenTime.Before(&out[j].FirstSeenTime) })
	if len(out) > maxFailures {
		out = out[len(out)-maxFailures:] // the oldest go: the record is never cleared, so new failures must fit
	}
	return out
}

// keepFailures is how many recorded failures a provider keeps: the newest ones.
const keepFailures = 10

// pruneFailures drops from the recorded failures of a Kustomization check those
// whose object no longer exists (gone from the inventory, or deleted), and keeps
// only the newest keepFailures of the rest. The record is a witness of what failed,
// but it must not carry a first-apply error or an old test into every later release.
//
// Entries of objects that are gone are dropped only when dropGone is set, which the
// caller does once the check is no longer Unhealthy: while it is, the object that
// failed may be the one a Rollout has yet to read (a Job removed by its TTL, an
// object a later release pruned).
func pruneFailures(ctx context.Context, c client.Reader, ks *kustomizev1.Kustomization, recorded []rolloutv1alpha1.HealthCheckFailure, dropGone bool) []rolloutv1alpha1.HealthCheckFailure {
	if len(recorded) == 0 {
		return recorded
	}
	if !dropGone {
		return newestFailures(recorded, keepFailures)
	}
	inv := map[string]schema.GroupVersionKind{}
	if ks.Status.Inventory != nil {
		for _, entry := range ks.Status.Inventory.Entries {
			id, err := object.ParseObjMetadata(entry.ID)
			if err != nil {
				continue
			}
			inv[failureSource(id.GroupKind.Kind, id.Namespace, id.Name)] = schema.GroupVersionKind{Group: id.GroupKind.Group, Version: entry.Version, Kind: id.GroupKind.Kind}
		}
	}
	self := failureSource(failureSourceKustomizationLabel, ks.Namespace, ks.Name)
	out := make([]rolloutv1alpha1.HealthCheckFailure, 0, len(recorded))
	for _, f := range recorded {
		keep := true
		switch {
		case f.Source == self:
		case strings.HasPrefix(f.Source, "HealthCheck "):
			ns, name, ok := strings.Cut(strings.TrimPrefix(f.Source, "HealthCheck "), "/")
			if ok {
				var hc rolloutv1alpha1.HealthCheck
				keep = c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &hc) == nil
			}
		default:
			if gvk, ok := inv[f.Source]; !ok {
				keep = false
			} else if _, rest, _ := strings.Cut(f.Source, " "); rest != "" {
				ns, name, hasNS := strings.Cut(rest, "/")
				if !hasNS {
					ns, name = "", rest
				}
				obj := &unstructured.Unstructured{}
				obj.SetGroupVersionKind(gvk)
				keep = c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, obj) == nil
			}
		}
		if keep {
			out = append(out, f)
		}
	}
	return newestFailures(out, keepFailures)
}

// newestFailures keeps the n failures first seen last, oldest first; nil when none.
func newestFailures(in []rolloutv1alpha1.HealthCheckFailure, n int) []rolloutv1alpha1.HealthCheckFailure {
	out := slices.Clone(in)
	sort.SliceStable(out, func(i, j int) bool { return out[i].FirstSeenTime.Before(&out[j].FirstSeenTime) })
	if len(out) > n {
		out = out[len(out)-n:]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
