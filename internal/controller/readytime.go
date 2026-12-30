package controller

// When an object became ready, from the object itself ("Ready time"). A bake
// counts from healthySince, and healthySince comes from these times rather than from when
// a provider happened to look: a failure that came and went between two readings still
// moved the objects' time, and an object ready long before the first reading counts from
// then. Observed on a live cluster:
//
//   - Pod: the Ready condition's lastTransitionTime while it is True. It moves on a real
//     readiness flap and on nothing else.
//   - Deployment: the later of Available's lastTransitionTime (True) and Progressing's
//     lastUpdateTime while its reason is NewReplicaSetAvailable. Available drops and
//     returns with a Kruise step or a scale that outruns maxUnavailable (a restart, honest:
//     capacity was missing); Progressing's NewReplicaSetAvailable time is when a rollout
//     completed, which is also when a Kruise canary finalises.
//   - Any other object with a Ready or Available condition that is True: the later of the
//     two transition times, except Flux's own objects (group *.toolkit.fluxcd.io): Flux
//     moves a Kustomization's or HelmRelease's Ready transition time at every periodic
//     reconcile (observed: every ~32s at interval 30s), which would restart a release
//     bake each interval.
//   - Anything else (StatefulSet, DaemonSet, ConfigMap): no usable time.

import (
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// condition returns a status condition of u by type.
func condition(u *unstructured.Unstructured, typ string) (status, reason string, transition, update time.Time, ok bool) {
	conds, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]interface{})
		if t, _, _ := unstructured.NestedString(m, "type"); t != typ {
			continue
		}
		status, _, _ = unstructured.NestedString(m, "status")
		reason, _, _ = unstructured.NestedString(m, "reason")
		if s, _, _ := unstructured.NestedString(m, "lastTransitionTime"); s != "" {
			transition, _ = time.Parse(time.RFC3339, s)
		}
		if s, _, _ := unstructured.NestedString(m, "lastUpdateTime"); s != "" {
			update, _ = time.Parse(time.RFC3339, s)
		}
		return status, reason, transition, update, true
	}
	return "", "", time.Time{}, time.Time{}, false
}

// readyTimeOf is when u became ready, ok false when it is not ready or has no usable time.
func readyTimeOf(u *unstructured.Unstructured) (time.Time, bool) {
	gk := u.GroupVersionKind().GroupKind()
	switch {
	case gk.Group == "" && gk.Kind == "Pod":
		st, _, tr, _, ok := condition(u, "Ready")
		return tr, ok && st == condTrue && !tr.IsZero()
	case gk.Group == groupApps && gk.Kind == kindDeployment:
		st, _, tr, _, ok := condition(u, "Available")
		if !ok || st != condTrue || tr.IsZero() {
			return time.Time{}, false
		}
		if ps, reason, _, up, ok := condition(u, "Progressing"); ok && ps == "True" && reason == "NewReplicaSetAvailable" && up.After(tr) {
			tr = up
		}
		return tr, true
	case strings.HasSuffix(gk.Group, ".toolkit.fluxcd.io"):
		return time.Time{}, false
	}
	var best time.Time
	for _, typ := range []string{approvalReadyCondition, "Available"} {
		if st, _, tr, _, ok := condition(u, typ); ok && st == "True" && tr.After(best) {
			best = tr
		}
	}
	return best, !best.IsZero()
}

// readyTimes folds the ready times of a set of objects the check counts: the latest one,
// the object it belongs to, and whether any object had none.
type readyTimes struct {
	latest  *time.Time
	by      string
	untimed bool
}

// add takes one counted object. needsTime is false for an object that cannot be a
// workload or a pod (a ConfigMap in an inventory): having no time then says nothing.
func (r *readyTimes) add(u *unstructured.Unstructured, needsTime bool) {
	t, ok := readyTimeOf(u)
	if !ok {
		if needsTime {
			r.untimed = true
		}
		return
	}
	if r.latest == nil || t.After(*r.latest) {
		tt := t
		r.latest = &tt
		kind := strings.ToLower(u.GetKind())
		r.by = kind + " " + u.GetName()
	}
}
