package controller

// Resetting a check for a Rollout's attempt, in one place, for every HealthCheck whatever its
// class: providers implement nothing.
//
// status.observedRollouts holds, for each Rollout that selects the check, the pair (deploymentId,
// attempt) of the Rollout's current history entry the check was last reset for. Whenever a selecting
// Rollout's current pair differs from its entry (or it has none), this reconciler writes, in ONE status
// write, status.status = Pending (message "Re-check for <rollout> attempt <n>") and the new entry. Nothing
// else in status is touched but failuresDeferred (which belongs to the try the reset ends) and
// observed.filledAt of an empty set (its next fill is the first of the new attempt): the history (lastErrorTime,
// failures, healthySince, observed...) is kept.
// The check's provider rewrites any status that differs from its verdict, so the Pending is overwritten
// by a fresh verdict; a reader (bake.Reader) trusts a reading only when the entry equals its own pair and
// the status is not that Pending. Entries of Rollouts that are gone, or no longer select the check, are
// removed (no reset: nothing is judged any more). An entry is only ever written together with a reset:
// a Rollout that is not baking (Succeeded, Failed, Cancelled, or not started) keeps the entry it has and
// gets no new one, no reset and no write; its next deploy or retry changes the pair while it bakes and
// is reset then. So "entry == pair" always means a provider answered after a reset for that pair.

import (
	"context"
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	k8sptr "k8s.io/utils/ptr"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// pairOf is the Rollout's current (deploymentId, attempt) as an entry.
func pairOf(ro *rolloutv1alpha1.Rollout) (rolloutv1alpha1.ObservedRollout, bool) {
	if len(ro.Status.History) == 0 {
		return rolloutv1alpha1.ObservedRollout{}, false
	}
	h := ro.Status.History[0]
	return rolloutv1alpha1.ObservedRollout{Namespace: ro.Namespace, Name: ro.Name, DeploymentID: k8sptr.Deref(h.ID, 0), Attempt: h.Attempt}, true
}

// isBaking says whether the Rollout's current attempt is open (its checks are being judged).
func isBaking(ro *rolloutv1alpha1.Rollout) bool {
	if len(ro.Status.History) == 0 || ro.Status.History[0].BakeStatus == nil {
		return false
	}
	s := *ro.Status.History[0].BakeStatus
	return s == rolloutv1alpha1.BakeStatusDeploying || s == rolloutv1alpha1.BakeStatusInProgress
}

// recordAttempts brings hc.Status.ObservedRollouts in line with the Rollouts that select it, resetting
// the check for each Rollout whose current pair is new. A conflict re-reads the check and redoes it.
func (r *HealthCheckReconciler) recordAttempts(ctx context.Context, hc *rolloutv1alpha1.HealthCheck) error {
	var rollouts rolloutv1alpha1.RolloutList
	if err := r.List(ctx, &rollouts); err != nil {
		return err
	}
	for try := 0; ; try++ {
		err := r.recordAttemptsOnce(ctx, hc, rollouts.Items)
		if err == nil || !apierrors.IsConflict(err) || try >= 4 {
			return err
		}
		if gerr := r.Get(ctx, client.ObjectKeyFromObject(hc), hc); gerr != nil {
			return client.IgnoreNotFound(gerr)
		}
	}
}

func (r *HealthCheckReconciler) recordAttemptsOnce(ctx context.Context, hc *rolloutv1alpha1.HealthCheck, rollouts []rolloutv1alpha1.Rollout) error {
	var next []rolloutv1alpha1.ObservedRollout
	var resets []rolloutv1alpha1.ObservedRollout
	for i := range rollouts {
		ro := &rollouts[i]
		pair, ok := pairOf(ro)
		if !ok || !ro.DeletionTimestamp.IsZero() {
			continue
		}
		selected, err := healthCheckMatchesRollout(ctx, r.Client, hc, ro)
		if err != nil {
			return err
		}
		if !selected {
			continue
		}
		have, has := bake_entryOf(hc, ro)
		switch {
		case has && have == pair:
			next = append(next, have)
		default:
			// An entry is only ever written together with a reset: "entry == pair" must mean a provider
			// wrote this status after being reset for that pair. A Rollout that is not baking (finished,
			// or not started) is not read for its pair now: keep what it has, write nothing new. Its next
			// deploy or retry changes the pair while it bakes and gets the reset.
			if !isBaking(ro) {
				if has {
					next = append(next, have)
				}
				continue
			}
			next = append(next, pair)
			resets = append(resets, pair)
		}
	}
	sort.Slice(next, func(a, b int) bool {
		if next[a].Namespace != next[b].Namespace {
			return next[a].Namespace < next[b].Namespace
		}
		return next[a].Name < next[b].Name
	})
	if sameEntries(next, hc.Status.ObservedRollouts) {
		return nil
	}
	hc.Status.ObservedRollouts = next
	if len(resets) > 0 {
		msg := fmt.Sprintf("%s%s/%s attempt %d", rolloutv1alpha1.ResetMessagePrefix, resets[0].Namespace, resets[0].Name, resets[0].Attempt)
		if len(resets) > 1 {
			msg += fmt.Sprintf(" and %d more", len(resets)-1)
		}
		hc.Status.Status = rolloutv1alpha1.HealthStatusPending
		hc.Status.Message = &msg
		// What the previous try waited for from other sources does not carry over to this one.
		hc.Status.FailuresDeferred = false
		// An empty set has not been filled yet in the new attempt: the next fill is its first. A
		// filled set keeps whatever first fill it has: it is not later than now, so it cannot
		// move the deadline of the new attempt (the later of its start and the first fill), and
		// another Rollout that selects the check still needs it.
		if o := hc.Status.Observed; o != nil && o.Count == 0 {
			o.FilledAt = nil
		}
	}
	// The write is checked against the resourceVersion read: a stale view of the check conflicts, and the caller
	// reads it again before deciding anything.
	return r.Status().Update(ctx, hc)
}

func bake_entryOf(hc *rolloutv1alpha1.HealthCheck, ro *rolloutv1alpha1.Rollout) (rolloutv1alpha1.ObservedRollout, bool) {
	for _, e := range hc.Status.ObservedRollouts {
		if e.Namespace == ro.Namespace && e.Name == ro.Name {
			return e, true
		}
	}
	return rolloutv1alpha1.ObservedRollout{}, false
}

func sameEntries(a, b []rolloutv1alpha1.ObservedRollout) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// findHealthChecksForRollout maps a Rollout to the checks it selects (and, when it is gone, to the ones
// that still carry an entry of it, for the clean-up).
func (r *HealthCheckReconciler) findHealthChecksForRollout(ctx context.Context, o client.Object) []reconcile.Request {
	ro, ok := o.(*rolloutv1alpha1.Rollout)
	if !ok {
		return nil
	}
	var list rolloutv1alpha1.HealthCheckList
	if err := r.List(ctx, &list); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range list.Items {
		hc := &list.Items[i]
		_, carries := bake_entryOf(hc, ro)
		selected, err := healthCheckMatchesRollout(ctx, r.Client, hc, ro)
		if carries || selected || err != nil {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(hc)})
		}
	}
	return out
}

// findHealthChecksInNamespace maps a Namespace to the checks in it: its labels decide which of them a
// Rollout with a namespaceSelector selects.
func (r *HealthCheckReconciler) findHealthChecksInNamespace(ctx context.Context, o client.Object) []reconcile.Request {
	var list rolloutv1alpha1.HealthCheckList
	if err := r.List(ctx, &list, client.InNamespace(o.GetName())); err != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	return out
}

// namespaceLabelChanges lets through a Namespace that appears or whose labels change.
var namespaceLabelChanges = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		return !equality.Semantic.DeepEqual(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels())
	},
	DeleteFunc: func(event.DeleteEvent) bool { return false },
}

// attemptChanges lets through what changes which attempt a Rollout is in or which checks it selects:
// it appears or goes, its current (id, attempt) moves, it starts or stops baking, or its
// healthCheckSelector changes.
var attemptChanges = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		o, ok1 := e.ObjectOld.(*rolloutv1alpha1.Rollout)
		n, ok2 := e.ObjectNew.(*rolloutv1alpha1.Rollout)
		if !ok1 || !ok2 {
			return true
		}
		po, _ := pairOf(o)
		pn, _ := pairOf(n)
		return po != pn || isBaking(o) != isBaking(n) || !o.DeletionTimestamp.Equal(n.DeletionTimestamp) ||
			!equality.Semantic.DeepEqual(o.Spec.HealthCheckSelector, n.Spec.HealthCheckSelector)
	},
}
