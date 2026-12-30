package controller

// A check that selects no object is not applicable: the Rollout does not wait for it and it
// cannot fail the attempt: there is no reason to block when there is nothing deployed.
// A step check labelled like the Rollout's selector is meant to be selected.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

var _ = Describe("A check that selects nothing", func() {
	ctx := context.Background()
	var e *arEnv

	setup := func(o arOpts) {
		GinkgoHelper()
		e = newArEnv(ctx, o)
		ro := e.get(ctx)
		ro.Spec.BakeTime, ro.Spec.DeployTimeout = nil, nil
		Expect(k8sClient.Update(ctx, ro)).To(Succeed())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Spec.Bake = &rolloutv1alpha1.BakeSpec{}
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		// the step check: labelled like the Rollout's selector (app: test-app), selected on purpose
		step := &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "step", Namespace: e.ns, Labels: map[string]string{"app": "test-app"}},
			Spec:       rolloutv1alpha1.HealthCheckSpec{Class: ptrTo(healthCheckClassKStatus), Bake: &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 2 * time.Minute}}},
		}
		Expect(k8sClient.Create(ctx, step)).To(Succeed())
	}
	write := func(name string, mut func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time)) {
		GinkgoHelper()
		key := types.NamespacedName{Namespace: e.ns, Name: name}
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			hc := &rolloutv1alpha1.HealthCheck{}
			if err := k8sClient.Get(ctx, key, hc); err != nil {
				return err
			}
			mut(&hc.Status, metav1.NewTime(e.clock.Now()))
			return k8sClient.Status().Update(ctx, hc)
		})).To(Succeed())
	}
	empty := func(name string) {
		GinkgoHelper()
		write(name, func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusPending, &now, &now
			st.Observed = &rolloutv1alpha1.HealthCheckObserved{Hash: "empty", Count: 0, Since: now}
			m := "ResourceHealthCheck selects no objects: no resources match its target"
			st.Message = &m
		})
	}
	healthy := func(name string, count int32) {
		GinkgoHelper()
		write(name, func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusHealthy, &now, &now, &now
			st.Observed = &rolloutv1alpha1.HealthCheckObserved{Hash: "h", Count: count, Since: now}
		})
	}
	AfterEach(func() { e.cleanup(ctx) })

	It("a first deploy completes: the selected step check has no pods and is skipped", func() {
		setup(arOpts{disabled: true})
		e.deployV2(ctx)
		e.clock.Add(time.Second)
		healthy("hc", 1)
		empty("step")
		e.clock.Add(time.Second)
		e.reconcile(ctx)
		Expect(*e.get(ctx).Status.History[0].BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded), "nothing to wait for on the empty check")
	})

	It("after a canary (its pods gone, the selection empty again) the Rollout does not block on the step check", func() {
		setup(arOpts{disabled: true})
		e.deployV2(ctx)
		e.clock.Add(time.Second)
		healthy("hc", 1)
		write("step", func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) { // during the canary: one pod, not yet healthy
			st.Status, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusPending, &now, &now
			st.Observed = &rolloutv1alpha1.HealthCheckObserved{Hash: "p", Count: 1, Since: now}
		})
		e.clock.Add(time.Second)
		e.reconcile(ctx)
		Expect(*e.get(ctx).Status.History[0].BakeStatus).NotTo(Equal(rolloutv1alpha1.BakeStatusSucceeded), "a selected pod that is not healthy is waited for")
		e.clock.Add(time.Second)
		empty("step") // the batch labels were removed
		e.clock.Add(time.Second)
		e.reconcile(ctx)
		Expect(*e.get(ctx).Status.History[0].BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
	})

	It("a rollback completes without waiting for the empty step check", func() {
		setup(arOpts{})
		e.deployV2(ctx)
		e.clock.Add(time.Second)
		empty("step")
		e.failHC(ctx, fail("Alert A", rolloutv1alpha1.FailureKindAlert, crit))
		e.clock.Add(2 * time.Second)
		e.reconcile(ctx)
		h := e.get(ctx).Status.History
		Expect(h).To(HaveLen(3), "v1 deployed again as the rollback")
		// the rollback: the check is healthy again, the step check selects nothing
		e.clock.Add(time.Second)
		healthy("hc", 1)
		empty("step")
		e.clock.Add(time.Second)
		e.reconcile(ctx)
		Expect(*e.get(ctx).Status.History[0].BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
	})

	It("a failing step check during the canary fails the Rollout directly (its error is after the cutoff)", func() {
		setup(arOpts{disabled: true})
		e.deployV2(ctx)
		e.clock.Add(time.Second)
		healthy("hc", 1)
		e.clock.Add(time.Second)
		write("step", func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.LastErrorTime, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusUnhealthy, &now, &now, &now
			st.Observed = &rolloutv1alpha1.HealthCheckObserved{Hash: "p", Count: 1, Since: now}
		})
		e.clock.Add(time.Second)
		e.reconcile(ctx)
		Expect(*e.get(ctx).Status.History[0].BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusFailed))
	})
})
