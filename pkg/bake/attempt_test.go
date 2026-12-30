package bake

import (
	"testing"
	"time"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

func entries(es ...rolloutv1alpha1.ObservedRollout) rolloutv1alpha1.HealthCheckStatus {
	v := "verdict"
	return rolloutv1alpha1.HealthCheckStatus{Status: rolloutv1alpha1.HealthStatusHealthy, Message: &v, ObservedRollouts: es}
}

func TestReaderFreshIsAnExactPairMatch(t *testing.T) {
	me := &Reader{Namespace: "n", Name: "r", DeploymentID: 41, Attempt: 1}
	e := func(id, a int64) rolloutv1alpha1.ObservedRollout {
		return rolloutv1alpha1.ObservedRollout{Namespace: "n", Name: "r", DeploymentID: id, Attempt: a}
	}
	if !me.Fresh(entries(e(41, 1))) {
		t.Fatal("the entry equals my pair")
	}
	if me.Fresh(entries(e(40, 3))) {
		t.Fatal("(40, 3) is an older try than (41, 1): not mine, although its attempt number is higher")
	}
	if me.Fresh(entries(e(41, 2))) || me.Fresh(entries(e(42, 1))) {
		t.Fatal("another try's pair, newer or not, is not mine (a stale view may have written it)")
	}
	if me.Fresh(entries()) || me.Fresh(entries(rolloutv1alpha1.ObservedRollout{Namespace: "n", Name: "other", DeploymentID: 41, Attempt: 1})) {
		t.Fatal("no entry of mine")
	}
	if (*Reader)(nil).Fresh(entries(e(41, 1))) {
		t.Fatal("no reader (the step gate): the cutoff rule decides")
	}
	msg := rolloutv1alpha1.ResetMessagePrefix + "n/r attempt 1"
	reset := rolloutv1alpha1.HealthCheckStatus{Status: rolloutv1alpha1.HealthStatusPending, Message: &msg, ObservedRollouts: []rolloutv1alpha1.ObservedRollout{e(41, 1)}}
	if me.Fresh(reset) {
		t.Fatal("the reset is not a provider's reading")
	}
}

func TestEvaluateForFreshByEntryAlone(t *testing.T) {
	cutoff := t0.Add(time.Minute)
	old := tp(30 * time.Second) // a reading from before the cutoff, same second or a skewed clock
	st := rolloutv1alpha1.HealthCheckStatus{Status: rolloutv1alpha1.HealthStatusHealthy, HealthySince: old, LastEvaluatedTime: old, LastChangeTime: old}
	spec := &rolloutv1alpha1.BakeSpec{}
	now := t0.Add(2 * time.Minute)
	me := &Reader{Namespace: "n", Name: "r", DeploymentID: 41, Attempt: 2}
	if EvaluateFor(st, spec, cutoff, me, nil, now).Baked {
		t.Fatal("stale without an entry")
	}
	st.ObservedRollouts = []rolloutv1alpha1.ObservedRollout{{Namespace: "n", Name: "r", DeploymentID: 41, Attempt: 2}}
	if !EvaluateFor(st, spec, cutoff, me, nil, now).Baked {
		t.Fatal("reset for exactly my try, then a provider's verdict: fresh without any clock")
	}
	st.ObservedRollouts[0].Attempt = 3
	if EvaluateFor(st, spec, cutoff, me, nil, now).Baked {
		t.Fatal("an entry of another try")
	}
	st.LastEvaluatedTime = tp(90 * time.Second)
	if !EvaluateFor(st, spec, cutoff, me, nil, now).Baked {
		t.Fatal("a real change after the cutoff is fresh whatever the entry says")
	}
}
