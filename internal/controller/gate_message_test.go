package controller

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

func TestGateMessageShownWhileBlocking(t *testing.T) {
	g := NewWithT(t)
	closed, open := false, true
	at := metav1.NewTime(time.Date(2026, 12, 18, 14, 0, 0, 0, time.UTC))
	cands := []rolloutv1alpha1.VersionInfo{{Tag: "v0.11.0"}}
	byName := func(s []rolloutv1alpha1.RolloutGateStatusSummary) map[string]rolloutv1alpha1.RolloutGateStatusSummary {
		m := map[string]rolloutv1alpha1.RolloutGateStatusSummary{}
		for _, x := range s {
			m[x.Name] = x
		}
		return m
	}
	deploy := func(name string, mut func(*rolloutv1alpha1.RolloutGate)) rolloutv1alpha1.RolloutGate {
		return rbGate(name, func(x *rolloutv1alpha1.RolloutGate) {
			x.Spec.AppliesTo = nil
			mut(x)
		})
	}

	gates := []rolloutv1alpha1.RolloutGate{
		deploy("freeze", func(x *rolloutv1alpha1.RolloutGate) {
			x.Spec.Passing = &closed
			x.Spec.Message = "Freeze for Black Friday"
		}),
		deploy("cooldown", func(x *rolloutv1alpha1.RolloutGate) {
			x.Spec.Passing = &open
			x.Spec.AllowedVersions = &[]string{"v0.10.0"}
			x.Spec.Message = "v0.11.0 is 2 days old; allowed from 2026-12-18 14:00 UTC"
			x.Spec.NextChangeAt = &at
		}),
		deploy("silent", func(x *rolloutv1alpha1.RolloutGate) { x.Spec.Passing = &closed }),
		deploy("open", func(x *rolloutv1alpha1.RolloutGate) {
			x.Spec.Passing = &open
			x.Spec.Message = "stale reason the writer left behind"
			x.Spec.NextChangeAt = &at
		}),
	}
	sums, _, passing := buildGateSummaries(gates, "app", cands, cands, nil)
	g.Expect(passing).To(BeFalse())
	got := byName(sums)

	g.Expect(got["freeze"].Message).To(Equal("Freeze for Black Friday"))
	g.Expect(got["cooldown"].Message).To(Equal("v0.11.0 is 2 days old; allowed from 2026-12-18 14:00 UTC"))
	g.Expect(got["cooldown"].NextChangeAt).To(Equal(&at))
	g.Expect(got["silent"].Message).To(Equal("Gate is not passing"), "generic text when the writer gave no reason")
	g.Expect(got["open"].Message).To(Equal("Gate is passing"), "a passing gate never shows its hold reason")
	g.Expect(got["open"].NextChangeAt).To(BeNil())

	// Nothing waiting: a leftover reason is not shown.
	idle, _, _ := buildGateSummaries(gates[1:2], "app", nil, nil, nil)
	g.Expect(idle[0].Message).To(Equal("Gate does not allow any release candidate"))
	g.Expect(idle[0].NextChangeAt).To(BeNil())
	idle, _, _ = buildGateSummaries(gates[:1], "app", nil, nil, nil)
	g.Expect(idle[0].Message).To(Equal("Gate is not passing"))

	// A bypassed gate says it was bypassed, not why it would hold.
	sums, _, passing = buildGateSummaries(gates[:1], "app", cands, cands, &gateBypass{version: "v0.11.0"})
	g.Expect(passing).To(BeTrue())
	g.Expect(sums[0].Message).To(Equal("Gate bypassed for version v0.11.0"))
}

func TestRollbackGateGuardNamesGateMessage(t *testing.T) {
	g := NewWithT(t)
	closed := false
	ok, why := gateGuard(context.Background(), rollbackGuardInput{
		target: &rolloutv1alpha1.DeploymentHistoryEntry{Version: rolloutv1alpha1.VersionInfo{Tag: "v1"}},
		gates: []rolloutv1alpha1.RolloutGate{rbGate("freeze", func(x *rolloutv1alpha1.RolloutGate) {
			x.Spec.Passing = &closed
			x.Spec.Message = "Database migration in progress"
		})},
	})
	g.Expect(ok).To(BeFalse())
	g.Expect(why).To(ContainSubstring("rollback gate freeze is not passing (Database migration in progress)"))
}
