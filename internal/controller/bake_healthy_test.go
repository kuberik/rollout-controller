/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sptr "k8s.io/utils/ptr"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

// The bake succeeds only when every selected health check is Healthy at the end.
// Bake time does not elapse while a check is not Healthy; deployTimeout bounds the hold.
var _ = Describe("Bake completion requires Healthy health checks", func() {
	ctx := context.Background()

	var (
		namespace   string
		rollout     *rolloutv1alpha1.Rollout
		healthCheck *rolloutv1alpha1.HealthCheck
		fakeClock   *FakeClock
		reconciler  *RolloutReconciler
		key         types.NamespacedName
		bakeStart   time.Time
	)

	bakeTime := 5 * time.Minute

	setHealth := func(status rolloutv1alpha1.HealthStatus) {
		Expect(k8sClient.Get(ctx, healthCheckKey(healthCheck), healthCheck)).To(Succeed())
		// What a provider writes: the health history a bake counts from.
		bake.Observe(&healthCheck.Status, status, nil, fakeClock.Now(), time.Time{})
		healthCheck.Status.Status = status
		healthCheck.Status.LastChangeTime = &metav1.Time{Time: fakeClock.Now()}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())
	}

	// seed creates the rollout with an in-progress bake that started `bakeStart`.
	seed := func(bt *metav1.Duration, deployTimeout *metav1.Duration, recovery bool) {
		rollout = &rolloutv1alpha1.Rollout{
			ObjectMeta: metav1.ObjectMeta{Name: "bh-rollout", Namespace: namespace},
			Spec: rolloutv1alpha1.RolloutSpec{
				ReleaseSourceRef: &rolloutv1alpha1.ReleaseSourceReference{Name: "bh-ip"},
				BakeTime:         bt,
				DeployTimeout:    deployTimeout,
				HealthCheckSelector: &rolloutv1alpha1.HealthCheckSelectorConfig{
					Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "bh-app"}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, rollout)).To(Succeed())
		bakeStart = fakeClock.Now()
		inProgress := rolloutv1alpha1.BakeStatusInProgress
		rollout.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{{
			ID:            k8sptr.To[int64](1),
			Version:       rolloutv1alpha1.VersionInfo{Tag: "1.0.0"},
			Timestamp:     metav1.NewTime(bakeStart.Add(-time.Minute)),
			BakeStatus:    &inProgress,
			BakeStartTime: &metav1.Time{Time: bakeStart},
		}}
		if recovery {
			meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
				Type: rolloutv1alpha1.RolloutBakeFailureDisabled, Status: metav1.ConditionTrue, Reason: "Recovery",
			})
		}
		Expect(k8sClient.Status().Update(ctx, rollout)).To(Succeed())
		setHealth(rolloutv1alpha1.HealthStatusHealthy)
	}

	step := func() *rolloutv1alpha1.DeploymentHistoryEntry {
		Expect(k8sClient.Get(ctx, key, rollout)).To(Succeed())
		_, err := reconciler.handleBakeTime(ctx, namespace, rollout)
		Expect(err).NotTo(HaveOccurred())
		fetched := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, key, fetched)).To(Succeed())
		return &fetched.Status.History[0]
	}

	BeforeEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bh-ns-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		namespace = ns.Name
		healthCheck = &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "bh-hc", Namespace: namespace, Labels: map[string]string{"app": "bh-app"}},
		}
		Expect(k8sClient.Create(ctx, healthCheck)).To(Succeed())
		fakeClock = NewFakeClock()
		reconciler = &RolloutReconciler{CatalogueAvailable: true, Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: fakeClock}
		key = types.NamespacedName{Name: "bh-rollout", Namespace: namespace}
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	})

	It("does not stop the bake clock for a Pending check: it waits for it, and completes at once on recovery", func() {
		seed(&metav1.Duration{Duration: bakeTime}, nil, false)

		fakeClock.Add(2 * time.Minute)
		setHealth(rolloutv1alpha1.HealthStatusPending)
		e := step()
		Expect(*e.BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
		Expect(*e.BakeStatusMessage).To(Equal("Waiting for health check " + namespace + "/bh-hc to be Healthy (Pending)."))

		By("passing the original bake end while Pending does not complete")
		fakeClock.Add(10 * time.Minute)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))

		By("recovering: the clock never stopped, so the bake is over")
		setHealth(rolloutv1alpha1.HealthStatusHealthy)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
	})

	It("a Pending stretch in the middle delays nothing: completes exactly at healthySince + bakeTime", func() {
		seed(&metav1.Duration{Duration: bakeTime}, nil, false)

		fakeClock.Add(1 * time.Minute)
		setHealth(rolloutv1alpha1.HealthStatusPending)
		step()
		fakeClock.Add(4*time.Minute - time.Second)
		setHealth(rolloutv1alpha1.HealthStatusHealthy)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
		fakeClock.Add(time.Second)
		e := step()
		Expect(*e.BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
		Expect(e.BakeEndTime.Time).To(Equal(bakeStart.Add(bakeTime)))
	})

	It("fails when the hold outlasts deployTimeout and lists the Pending check", func() {
		seed(&metav1.Duration{Duration: bakeTime}, &metav1.Duration{Duration: 7 * time.Minute}, false)

		fakeClock.Add(time.Minute)
		setHealth(rolloutv1alpha1.HealthStatusPending)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
		fakeClock.Add(10 * time.Minute) // exactly the deadline: deploy (bakeStart-1m) + bakeTime 5m + timeout 7m = bakeStart+11m; not past it
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
		fakeClock.Add(time.Second)
		e := step()
		Expect(*e.BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusFailed))
		// The check was Healthy (its clock set at the seed) and did not finish its bake before the deadline
		Expect(*e.BakeStatusMessage).To(MatchRegexp(`^HealthCheck .*/bh-hc did not finish its 5m bake before the 12m timeout\. Its clock restarted, last at \d\d:\d\d:\d\d UTC( \(.*\))?\.$`))
		Expect(e.BakeEndTime).NotTo(BeNil())
		Expect(e.FailedHealthChecks).To(HaveLen(1))
		Expect(e.FailedHealthChecks[0].Name).To(Equal("bh-hc"))
		Expect(k8sClient.Get(ctx, key, rollout)).To(Succeed())
		ready := meta.FindStatusCondition(rollout.Status.Conditions, rolloutv1alpha1.RolloutReady)
		Expect(ready.Status).To(Equal(metav1.ConditionFalse))
		Expect(ready.Reason).To(Equal("BakeTimeFailed"))
	})

	It("does not fail on the timeout in recovery mode", func() {
		seed(&metav1.Duration{Duration: bakeTime}, &metav1.Duration{Duration: 7 * time.Minute}, true)

		setHealth(rolloutv1alpha1.HealthStatusPending)
		step()
		fakeClock.Add(20 * time.Minute)
		e := step()
		Expect(*e.BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
	})

	// a rollback (recovery mode) whose check kept failing after the cutoff
	// and was repaired later must still complete. The error is a witness (it stays
	// on the check), so in recovery mode it restarts the bake instead of failing or
	// blocking it: the check bakes from the error on.
	It("completes a recovery attempt once the check recovered from an error after the cutoff", func() {
		seed(&metav1.Duration{Duration: bakeTime}, nil, true)

		By("the check keeps failing after the cutoff (failed apply still broken)")
		fakeClock.Add(time.Minute)
		setHealth(rolloutv1alpha1.HealthStatusUnhealthy)
		Expect(k8sClient.Get(ctx, healthCheckKey(healthCheck), healthCheck)).To(Succeed())
		errAt := fakeClock.Now()
		healthCheck.Status.LastErrorTime = &metav1.Time{Time: errAt}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())
		fakeClock.Add(time.Minute)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress), "recovery: no failure")

		By("repaired: Healthy again, lastErrorTime stays")
		fakeClock.Add(time.Minute)
		setHealth(rolloutv1alpha1.HealthStatusHealthy)
		Expect(k8sClient.Get(ctx, healthCheckKey(healthCheck), healthCheck)).To(Succeed())
		healthCheck.Status.LastEvaluatedTime = &metav1.Time{Time: fakeClock.Now()}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress), "still baking")

		By("a full bake time after the repair it succeeds")
		fakeClock.Add(bakeTime + time.Second)
		healthCheck.Status.LastEvaluatedTime = &metav1.Time{Time: fakeClock.Now()}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
		Expect(k8sClient.Get(ctx, healthCheckKey(healthCheck), healthCheck)).To(Succeed())
		Expect(healthCheck.Status.LastErrorTime.Time).To(Equal(errAt), "the witness is untouched")
	})

	It("still fails a normal attempt on an error after the cutoff even after the check recovered", func() {
		seed(&metav1.Duration{Duration: bakeTime}, nil, false)
		fakeClock.Add(time.Minute)
		Expect(k8sClient.Get(ctx, healthCheckKey(healthCheck), healthCheck)).To(Succeed())
		healthCheck.Status.LastErrorTime = &metav1.Time{Time: fakeClock.Now()}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())
		fakeClock.Add(time.Minute)
		setHealth(rolloutv1alpha1.HealthStatusHealthy)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusFailed))
	})

	It("with no bakeTime holds while a check is Pending and completes once Healthy", func() {
		seed(nil, nil, false)

		setHealth(rolloutv1alpha1.HealthStatusPending)
		fakeClock.Add(time.Minute)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
		setHealth(rolloutv1alpha1.HealthStatusHealthy)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
	})

	It("still fails immediately on a lastErrorTime after the cutoff", func() {
		seed(&metav1.Duration{Duration: bakeTime}, nil, false)

		Expect(k8sClient.Get(ctx, healthCheckKey(healthCheck), healthCheck)).To(Succeed())
		healthCheck.Status.LastErrorTime = &metav1.Time{Time: fakeClock.Now()}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())
		fakeClock.Add(time.Second)
		e := step()
		Expect(*e.BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusFailed))
		Expect(*e.BakeStatusMessage).To(Equal("A HealthCheck reported an error after bake started."))
	})

	It("completes as before when no checks are selected", func() {
		seed(&metav1.Duration{Duration: bakeTime}, nil, false)
		Expect(k8sClient.Delete(ctx, healthCheck)).To(Succeed())

		// With no checks the bake time runs from the start of the attempt (the deploy,
		// one minute before the seeded bake start).
		fakeClock.Add(bakeTime - time.Minute - time.Second)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
		fakeClock.Add(time.Second)
		Expect(*step().BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
	})

	patchEntry := func(f func(e *rolloutv1alpha1.DeploymentHistoryEntry)) {
		Expect(k8sClient.Get(ctx, key, rollout)).To(Succeed())
		f(&rollout.Status.History[0])
		Expect(k8sClient.Status().Update(ctx, rollout)).To(Succeed())
	}

	It("starts and completes the bake in one call when there is no bakeTime and all checks are Healthy", func() {
		seed(nil, nil, false)
		patchEntry(func(e *rolloutv1alpha1.DeploymentHistoryEntry) {
			e.BakeStartTime = nil
			e.BakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusDeploying)
		})
		e := step()
		Expect(e.BakeStartTime).NotTo(BeNil())
		Expect(*e.BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
		Expect(e.BakeEndTime).NotTo(BeNil())
	})
})

func healthCheckKey(hc *rolloutv1alpha1.HealthCheck) types.NamespacedName {
	return types.NamespacedName{Name: hc.Name, Namespace: hc.Namespace}
}
