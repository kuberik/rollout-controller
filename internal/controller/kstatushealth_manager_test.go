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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// Real manager, real clock, real watches: the write of a first suspect wakes the
// provider again at once, and that second reading must not confirm the failure.
var _ = Describe("kstatus provider in a running manager", func() {
	ctx := context.Background()

	It("does not confirm a pod failure before the requeue interval has passed", func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "kstatus-mgr-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns := n.Name

		mgr, err := ctrl.NewManager(cfg, ctrl.Options{
			Scheme: k8sClient.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
			Cache:      cacheOptionsFor(ns),
			Controller: ctrlconfig.Controller{SkipNameValidation: ptrTo(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect((&KStatusHealthReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Clock: RealClock{}}).SetupWithManager(mgr)).To(Succeed())
		mctx, mcancel := context.WithCancel(ctx)
		DeferCleanup(mcancel)
		go func() { defer GinkgoRecover(); _ = mgr.Start(mctx) }()
		Expect(mgr.GetCache().WaitForCacheSync(mctx)).To(BeTrue())

		lbl := map[string]string{"app": "crash"}
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: ns, Labels: lbl},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		p.Status.Phase = corev1.PodRunning
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "c", RestartCount: 5,
			State:                corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.Now()}}}}
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())

		Expect(k8sClient.Create(ctx, &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns},
			Spec: rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{
				Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: lbl}}},
		})).To(Succeed())
		class := healthCheckClassKStatus
		const gap = 5 * time.Second // the smallest requeue interval a check may ask for
		hc := &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns,
				Annotations: map[string]string{"healthcheck.kuberik.com/requeue-interval": gap.String()}},
			Spec: rolloutv1alpha1.HealthCheckSpec{Class: &class, SourceRef: &rolloutv1alpha1.HealthCheckSourceRef{
				APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: "chk"}},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		key := client.ObjectKeyFromObject(hc)
		get := func() *rolloutv1alpha1.HealthCheck {
			out := &rolloutv1alpha1.HealthCheck{}
			ExpectWithOffset(1, k8sClient.Get(ctx, key, out)).To(Succeed())
			return out
		}

		// First reading: a suspect, Pending.
		Eventually(func() int { return len(get().Status.FailureSuspects) }, 10*time.Second, 100*time.Millisecond).Should(Equal(1))
		seen := get().Status.FailureSuspects[0].FirstSeenTime.Time
		// The suspect write woke the provider at once. Until the gap has passed, the
		// verdict stays Pending.
		Consistently(func() rolloutv1alpha1.HealthStatus {
			Expect(time.Since(seen)).To(BeNumerically("<", gap+time.Second))
			return get().Status.Status
		}, gap-time.Second, 200*time.Millisecond).Should(Equal(rolloutv1alpha1.HealthStatusPending))
		// After the gap the next requeue confirms it.
		Eventually(func() rolloutv1alpha1.HealthStatus { return get().Status.Status }, 4*gap, 250*time.Millisecond).
			Should(Equal(rolloutv1alpha1.HealthStatusUnhealthy))
		Expect(get().Status.Failures).To(HaveLen(1))
		Expect(time.Since(seen)).To(BeNumerically(">=", gap))
	})
})
