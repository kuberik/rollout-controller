package controller

// What the check writers share. A reset for a Rollout's attempt is written by the generic
// HealthCheckReconciler, not by a provider: a provider only rewrites a status that differs from its
// verdict. There is no periodic stamp-only write: a check writes status only when something
// really changed.

import (
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

// changedForReal says whether cur differs from before by something worth a status write.
// Bookkeeping that moves with every reading does not count: lastEvaluatedTime, lastNotHealthyTime
// and the lastSeenTime of failures. They are written with a real change.
func changedForReal(before, cur *rolloutv1alpha1.HealthCheckStatus) bool {
	c := cur.DeepCopy()
	c.LastEvaluatedTime = before.LastEvaluatedTime
	c.LastNotHealthyTime = before.LastNotHealthyTime
	for i := range c.Failures {
		for _, old := range before.Failures {
			if old.Source == c.Failures[i].Source && old.Kind == c.Failures[i].Kind {
				c.Failures[i].LastSeenTime = old.LastSeenTime
			}
		}
	}
	return !equality.Semantic.DeepEqual(before, c)
}

// floorOnRecovery keeps the skew floor (lastNotHealthyTime) a lower bound of our own evidence
// even though it is no longer written at every reading. The reading that sees a check Healthy
// after a persisted non-Healthy state follows, within one reconcile interval, a reading that was
// not Healthy (had it been Healthy, that reading would have been written as the transition).
// So the floor is at least now - interval, and a clock that reads early matters for at most one
// interval, as before.
func floorOnRecovery(st *rolloutv1alpha1.HealthCheckStatus, prev rolloutv1alpha1.HealthCheckStatus, verdict rolloutv1alpha1.HealthStatus, now time.Time, interval time.Duration) {
	// A reset (the generic reconciler's Pending) says nothing about the source.
	if verdict != rolloutv1alpha1.HealthStatusHealthy || prev.Status == rolloutv1alpha1.HealthStatusHealthy || prev.Status == "" || bake.IsReset(prev) {
		return
	}
	lower := metav1.NewTime(now.Add(-interval))
	if st.LastNotHealthyTime == nil || lower.After(st.LastNotHealthyTime.Time) {
		st.LastNotHealthyTime = &lower
	}
}
