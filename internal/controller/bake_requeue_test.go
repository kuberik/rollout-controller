package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// A Rollout that bakes by per-check spec.bake alone
// must end the bake when the last check's bake ends, with no HealthCheck event in
// between. Events that only move lastEvaluatedTime are ignored by design, so the
// requeue is the only thing that moves the Rollout.
var _ = Describe("The bake requeue of per-check spec.bake", func() {
	ctx := context.Background()

	// perCheckBake: no bakeTime, no deployTimeout; the check has bake 2m, timeout 15m,
	// Healthy since long before the deploy but last read before it (not fresh yet).
	setup := func(o arOpts) *arEnv {
		e := newArEnv(ctx, o)
		ro := e.get(ctx)
		ro.Spec.BakeTime, ro.Spec.DeployTimeout = nil, nil
		Expect(k8sClient.Update(ctx, ro)).To(Succeed())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Spec.Bake = &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 2 * time.Minute}, Timeout: &metav1.Duration{Duration: 15 * time.Minute}}
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		old := metav1.NewTime(e.clock.Now().Add(-time.Hour))
		hc.Status.Status = rolloutv1alpha1.HealthStatusHealthy
		hc.Status.HealthySince, hc.Status.LastChangeTime, hc.Status.LastEvaluatedTime = &old, &old, &old
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		return e
	}
	// read is the provider's next reading: Healthy, still no change, so no event.
	read := func(e *arEnv) {
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		now := metav1.NewTime(e.clock.Now())
		hc.Status.LastEvaluatedTime = &now
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
	}
	reconcileResult := func(e *arEnv) reconcile.Result {
		res, err := e.r.Reconcile(ctx, reconcile.Request{NamespacedName: e.key})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	It("looks again soon while a check has not been read since the deploy, then ends the bake on time", func() {
		e := setup(arOpts{})
		defer e.cleanup(ctx)
		e.deployV2(ctx)

		res := reconcileResult(e)
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", 10*time.Second),
			"the first reading after the deploy is a lastEvaluatedTime-only write: no event, so the requeue must not wait for the 15m timeout")

		e.clock.Add(res.RequeueAfter)
		read(e)
		res = reconcileResult(e)
		Expect(*e.get(ctx).Status.History[0].BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
		Expect(res.RequeueAfter).To(BeNumerically(">", 30*time.Second))
		Expect(res.RequeueAfter).To(BeNumerically("<=", 2*time.Minute))

		e.clock.Add(res.RequeueAfter + time.Second)
		read(e)
		reconcileResult(e)
		Expect(*e.get(ctx).Status.History[0].BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded),
			"the bake ends at the check's bake end, no event in between")
	})

	It("requeues at the check's bake end when the deploy is a manual one", func() {
		e := setup(arOpts{})
		defer e.cleanup(ctx)
		ro := e.get(ctx)
		ro.Spec.WantedVersion = k8sptr.To("v2")
		Expect(k8sClient.Update(ctx, ro)).To(Succeed())
		e.deployV2(ctx)
		e.clock.Add(time.Second)
		read(e)

		res := reconcileResult(e)
		Expect(*e.get(ctx).Status.History[0].BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
		Expect(res.RequeueAfter).To(BeNumerically(">", 90*time.Second),
			"a manual deploy waits for the check's own bake end, not the 10s default of the legacy bakeTime")
		Expect(res.RequeueAfter).To(BeNumerically("<=", 2*time.Minute))
	})
})

// Every selected check that failed the attempt is in
// the failure record, also when the second one is written a moment after the
// Rollout has already decided on the first.
var _ = Describe("The failure record when two checks fail in the same second", func() {
	ctx := context.Background()

	It("names the check that is written after the Rollout failed on the first", func() {
		e := newArEnv(ctx, arOpts{disabled: true})
		defer e.cleanup(ctx)
		second := &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "hc2", Namespace: e.ns, Labels: map[string]string{"app": "test-app"}},
			Spec:       rolloutv1alpha1.HealthCheckSpec{Class: k8sptr.To(healthCheckClassKustomization)},
		}
		Expect(k8sClient.Create(ctx, second)).To(Succeed())
		e.deployV2(ctx)

		e.failHC(ctx, fail("Alert A", rolloutv1alpha1.FailureKindAlert, crit))
		e.reconcile(ctx)
		h := e.get(ctx).Status.History[0]
		Expect(*h.BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusFailed))
		Expect(h.FailedHealthChecks).To(HaveLen(1), "only hc had failed when the Rollout looked")

		// hc2 fails in the same second, written a moment later.
		now := metav1.NewTime(e.clock.Now().Add(time.Second))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: e.ns, Name: "hc2"}, second)).To(Succeed())
		second.Status.Status = rolloutv1alpha1.HealthStatusUnhealthy
		second.Status.LastErrorTime, second.Status.LastChangeTime = &now, &now
		second.Status.Failures = []rolloutv1alpha1.HealthCheckFailure{{
			Source: "Alert B", Kind: rolloutv1alpha1.FailureKindAlert, Reason: "Test", Severity: crit, FirstSeenTime: now}}
		Expect(k8sClient.Status().Update(ctx, second)).To(Succeed())
		e.clock.Add(2 * time.Second)
		e.reconcile(ctx)

		h = e.get(ctx).Status.History[0]
		names := make([]string, 0, len(h.FailedHealthChecks))
		for _, f := range h.FailedHealthChecks {
			names = append(names, f.Name)
		}
		Expect(names).To(ConsistOf("hc", "hc2"))
		Expect(*h.BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusFailed))
	})

	It("does not add a check that fails long after the Rollout failed", func() {
		e := newArEnv(ctx, arOpts{disabled: true})
		defer e.cleanup(ctx)
		second := &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "hc2", Namespace: e.ns, Labels: map[string]string{"app": "test-app"}},
			Spec:       rolloutv1alpha1.HealthCheckSpec{Class: k8sptr.To(healthCheckClassKustomization)},
		}
		Expect(k8sClient.Create(ctx, second)).To(Succeed())
		e.deployV2(ctx)
		e.failHC(ctx, fail("Alert A", rolloutv1alpha1.FailureKindAlert, crit))
		e.reconcile(ctx)

		e.clock.Add(time.Hour)
		now := metav1.NewTime(e.clock.Now())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: e.ns, Name: "hc2"}, second)).To(Succeed())
		second.Status.Status = rolloutv1alpha1.HealthStatusUnhealthy
		second.Status.LastErrorTime, second.Status.LastChangeTime = &now, &now
		Expect(k8sClient.Status().Update(ctx, second)).To(Succeed())
		e.reconcile(ctx)
		Expect(e.get(ctx).Status.History[0].FailedHealthChecks).To(HaveLen(1))
	})
})
