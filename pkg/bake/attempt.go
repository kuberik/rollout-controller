package bake

// A check is reset for each attempt of a Rollout that selects it. What the reset is, what
// writes it, and when a reading answers it live here and in the generic HealthCheckReconciler
// (rollout-controller internal/controller/healthcheck_attempts.go); providers know nothing of it.
//
//	Rollout starts attempt n      history[0].attempt rises (every deploy and retry), a deploy also gives a new history[0].id
//	generic reconciler            ONE status write: status = Pending "Re-check for <rollout> attempt <n>",
//	                              observedRollouts[<rollout>] = n; nothing else in status is touched
//	provider (nothing to do)      rewrites a status that differs from its verdict, as always
//	reader (Evaluate)             fresh iff its entry equals its own (deploymentId, attempt) pair and the status is not
//	                              the reset (an integer comparison, no clock), or lastEvaluatedTime > the
//	                              attempt's start

import (
	"strings"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// Reader is who judges a check: a Rollout, with its identity and its current attempt.
type Reader struct {
	Namespace, Name string
	// DeploymentID and Attempt are its current history entry's id and attempt counter.
	DeploymentID, Attempt int64
}

// IsReset says whether a status is the generic reconciler's reset (the Pending it writes for an
// attempt), not a provider's verdict.
func IsReset(st rolloutv1alpha1.HealthCheckStatus) bool {
	return st.Status == rolloutv1alpha1.HealthStatusPending && st.Message != nil && strings.HasPrefix(*st.Message, rolloutv1alpha1.ResetMessagePrefix)
}

// EntryOf returns the entry of st for the Rollout.
func EntryOf(st rolloutv1alpha1.HealthCheckStatus, namespace, name string) (rolloutv1alpha1.ObservedRollout, bool) {
	for _, e := range st.ObservedRollouts {
		if e.Namespace == namespace && e.Name == name {
			return e, true
		}
	}
	return rolloutv1alpha1.ObservedRollout{}, false
}

// Fresh says whether the reading st was taken after the reader's attempt began: the check was reset
// for exactly the reader's current (deploymentId, attempt) and the status is a provider's verdict.
// A stale view may have written an older pair once: then the reader is simply not fresh yet.
func (r *Reader) Fresh(st rolloutv1alpha1.HealthCheckStatus) bool {
	if r == nil || r.Attempt <= 0 || IsReset(st) {
		return false
	}
	e, ok := EntryOf(st, r.Namespace, r.Name)
	return ok && e.DeploymentID == r.DeploymentID && e.Attempt == r.Attempt
}
