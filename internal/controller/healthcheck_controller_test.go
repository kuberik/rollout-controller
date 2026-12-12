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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

var _ = Describe("HealthCheck Controller", func() {
	Context("When reconciling a HealthCheck resource", func() {
		const resourceName = "test-healthcheck"

		ctx := context.Background()
		var namespace string
		var typeNamespacedName types.NamespacedName
		var healthCheck *rolloutv1alpha1.HealthCheck

		JustBeforeEach(func() {
			By("creating a unique namespace for the test")
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "test-ns-",
				},
			}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			namespace = ns.Name

			By("setting up the test environment")
			typeNamespacedName = types.NamespacedName{
				Name:      resourceName,
				Namespace: namespace,
			}

			By("creating the HealthCheck")
			healthCheck = &rolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name:      resourceName,
					Namespace: namespace,
				},
				Spec: rolloutv1alpha1.HealthCheckSpec{
					Class: stringPtr("kustomization"),
				},
			}
			Expect(k8sClient.Create(ctx, healthCheck)).To(Succeed())
		})

		It("should delegate to specialized controllers based on class", func() {
			By("reconciling the resource")
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
		})

		It("should handle unknown health check class", func() {
			By("updating the health check with unknown class")
			healthCheck.Spec.Class = stringPtr("unknown")
			Expect(k8sClient.Update(ctx, healthCheck)).To(Succeed())

			By("reconciling the resource")
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
		})

		It("should handle health check with no class specified", func() {
			By("updating the health check with no class")
			healthCheck.Spec.Class = nil
			Expect(k8sClient.Update(ctx, healthCheck)).To(Succeed())

			By("reconciling the resource")
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))
		})
	})

	Context("When reconciling a HealthCheck with rollout deployments", func() {
		const healthCheckName = "test-healthcheck"
		const rolloutName = "test-rollout"

		ctx := context.Background()
		var namespace string
		var healthCheckNamespacedName types.NamespacedName
		var rollout *rolloutv1alpha1.Rollout
		var healthCheck *rolloutv1alpha1.HealthCheck

		JustBeforeEach(func() {
			By("creating a unique namespace for the test")
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "test-ns-",
				},
			}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			namespace = ns.Name

			By("setting up the test environment")
			healthCheckNamespacedName = types.NamespacedName{
				Name:      healthCheckName,
				Namespace: namespace,
			}

			By("creating the HealthCheck")
			healthCheck = &rolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name:      healthCheckName,
					Namespace: namespace,
				},
				Spec: rolloutv1alpha1.HealthCheckSpec{
					Class: stringPtr("kustomization"),
				},
			}
			Expect(k8sClient.Create(ctx, healthCheck)).To(Succeed())

			By("creating the Rollout")
			rollout = &rolloutv1alpha1.Rollout{
				ObjectMeta: metav1.ObjectMeta{
					Name:      rolloutName,
					Namespace: namespace,
				},
				Spec: rolloutv1alpha1.RolloutSpec{
					// Minimal spec for testing
				},
				Status: rolloutv1alpha1.RolloutStatus{
					// Initialize with empty history
					History: []rolloutv1alpha1.DeploymentHistoryEntry{},
				},
			}
			Expect(k8sClient.Create(ctx, rollout)).To(Succeed())
		})

		It("should not reset health checks when no deployment history exists", func() {
			By("setting the HealthCheck status")
			healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
				Status:  rolloutv1alpha1.HealthStatusHealthy,
				Message: stringPtr("All resources are healthy"),
			}
			Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())

			By("reconciling the health check")
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: healthCheckNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))

			By("verifying that the HealthCheck status was not changed")
			updatedHealthCheck := &rolloutv1alpha1.HealthCheck{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      healthCheck.Name,
				Namespace: healthCheck.Namespace,
			}, updatedHealthCheck)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedHealthCheck.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		})

		It("should reset health checks when last change time is older than deployment", func() {
			By("setting old HealthCheck status")
			oldTime := metav1.NewTime(time.Now().Add(-2 * time.Hour))
			healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
				Status:         rolloutv1alpha1.HealthStatusHealthy,
				Message:        stringPtr("All resources are healthy"),
				LastChangeTime: &oldTime,
			}
			Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())

			By("adding recent deployment history to the rollout")
			recentTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			rollout.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{
				{
					Version: rolloutv1alpha1.VersionInfo{
						Tag: "v1.0.0",
					},
					Timestamp: recentTime,
				},
			}
			Expect(k8sClient.Status().Update(ctx, rollout)).To(Succeed())

			By("reconciling the health check")
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: healthCheckNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))

			By("verifying that the HealthCheck status was reset")
			updatedHealthCheck := &rolloutv1alpha1.HealthCheck{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      healthCheck.Name,
				Namespace: healthCheck.Namespace,
			}, updatedHealthCheck)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedHealthCheck.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(updatedHealthCheck.Status.Message).NotTo(BeNil())
			Expect(*updatedHealthCheck.Status.Message).To(ContainSubstring("reset due to new deployment"))
			Expect(updatedHealthCheck.Status.LastChangeTime).NotTo(BeNil())
		})

		It("should reset health checks when LastChangeTime is nil (no prior evaluation)", func() {
			By("setting HealthCheck status with only LastErrorTime — no LastChangeTime")
			oldErrorTime := metav1.NewTime(time.Now().Add(-2 * time.Hour))
			healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
				Status:        rolloutv1alpha1.HealthStatusUnhealthy,
				Message:       stringPtr("Something is wrong"),
				LastErrorTime: &oldErrorTime,
				// LastChangeTime intentionally nil
			}
			Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())

			By("adding recent deployment history to the rollout")
			recentTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			rollout.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{
				{
					Version:   rolloutv1alpha1.VersionInfo{Tag: "v1.0.0"},
					Timestamp: recentTime,
				},
			}
			Expect(k8sClient.Status().Update(ctx, rollout)).To(Succeed())

			By("reconciling the health check")
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: healthCheckNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))

			By("verifying that the HealthCheck status was reset")
			updatedHealthCheck := &rolloutv1alpha1.HealthCheck{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      healthCheck.Name,
				Namespace: healthCheck.Namespace,
			}, updatedHealthCheck)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedHealthCheck.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(*updatedHealthCheck.Status.Message).To(ContainSubstring("reset due to new deployment"))
			Expect(updatedHealthCheck.Status.LastChangeTime).NotTo(BeNil())
		})

		It("should NOT reset when only LastErrorTime is old but LastChangeTime is recent", func() {
			// LastErrorTime now carries actual condition timestamps — it can be old while the
			// health check already reconciled successfully after the deployment. Only
			// LastChangeTime drives the reset trigger.
			By("setting HealthCheck with recent LastChangeTime and old LastErrorTime")
			recentChangeTime := metav1.NewTime(time.Now().Add(-30 * time.Minute))
			oldErrorTime := metav1.NewTime(time.Now().Add(-3 * time.Hour))
			healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
				Status:         rolloutv1alpha1.HealthStatusHealthy,
				Message:        stringPtr("Recovered"),
				LastChangeTime: &recentChangeTime,
				LastErrorTime:  &oldErrorTime,
			}
			Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())

			By("adding deployment history older than LastChangeTime")
			deployTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			rollout.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{
				{
					Version:   rolloutv1alpha1.VersionInfo{Tag: "v1.0.0"},
					Timestamp: deployTime,
				},
			}
			Expect(k8sClient.Status().Update(ctx, rollout)).To(Succeed())

			By("reconciling the health check")
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}
			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: healthCheckNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			By("verifying the health check was NOT reset")
			updatedHealthCheck := &rolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      healthCheck.Name,
				Namespace: healthCheck.Namespace,
			}, updatedHealthCheck)).To(Succeed())
			Expect(updatedHealthCheck.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		})

		It("should not reset health checks when timestamps are newer than deployment", func() {
			By("setting recent HealthCheck status")
			recentTime := metav1.NewTime(time.Now().Add(-30 * time.Minute))
			healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
				Status:         rolloutv1alpha1.HealthStatusHealthy,
				Message:        stringPtr("All resources are healthy"),
				LastChangeTime: &recentTime,
			}
			Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())

			By("adding old deployment history to the rollout")
			oldTime := metav1.NewTime(time.Now().Add(-2 * time.Hour))
			rollout.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{
				{
					Version: rolloutv1alpha1.VersionInfo{
						Tag: "v1.0.0",
					},
					Timestamp: oldTime,
				},
			}
			Expect(k8sClient.Status().Update(ctx, rollout)).To(Succeed())

			By("reconciling the health check")
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: healthCheckNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))

			By("verifying that the HealthCheck status was not changed")
			updatedHealthCheck := &rolloutv1alpha1.HealthCheck{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      healthCheck.Name,
				Namespace: healthCheck.Namespace,
			}, updatedHealthCheck)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedHealthCheck.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		})

		It("should reset health checks when no timestamps exist", func() {
			By("setting HealthCheck status without timestamps")
			healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
				Status:  rolloutv1alpha1.HealthStatusHealthy,
				Message: stringPtr("All resources are healthy"),
				// No LastChangeTime or LastErrorTime
			}
			Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())

			By("adding deployment history to the rollout")
			deploymentTime := metav1.NewTime(time.Now().Add(-1 * time.Hour))
			rollout.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{
				{
					Version: rolloutv1alpha1.VersionInfo{
						Tag: "v1.0.0",
					},
					Timestamp: deploymentTime,
				},
			}
			Expect(k8sClient.Status().Update(ctx, rollout)).To(Succeed())

			By("reconciling the health check")
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}
			result, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: healthCheckNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(time.Duration(0)))

			By("verifying that the HealthCheck status was reset")
			updatedHealthCheck := &rolloutv1alpha1.HealthCheck{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      healthCheck.Name,
				Namespace: healthCheck.Namespace,
			}, updatedHealthCheck)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedHealthCheck.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(updatedHealthCheck.Status.Message).NotTo(BeNil())
			Expect(*updatedHealthCheck.Status.Message).To(ContainSubstring("reset due to new deployment"))
			Expect(updatedHealthCheck.Status.LastChangeTime).NotTo(BeNil())
		})
	})

	Context("When testing helper functions", func() {
		ctx := context.Background()
		var namespace string
		var healthCheck *rolloutv1alpha1.HealthCheck
		var rollout *rolloutv1alpha1.Rollout

		JustBeforeEach(func() {
			By("creating a unique namespace for the test")
			ns := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName: "test-ns-",
				},
			}
			Expect(k8sClient.Create(ctx, ns)).To(Succeed())
			namespace = ns.Name

			By("creating the HealthCheck")
			healthCheck = &rolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-healthcheck",
					Namespace: namespace,
				},
				Spec: rolloutv1alpha1.HealthCheckSpec{
					Class: stringPtr("kustomization"),
				},
			}
			Expect(k8sClient.Create(ctx, healthCheck)).To(Succeed())

			By("setting initial status")
			healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
				Status:  rolloutv1alpha1.HealthStatusPending,
				Message: stringPtr("Initial status"),
			}
			Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())

			By("creating the Rollout")
			rollout = &rolloutv1alpha1.Rollout{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rollout",
					Namespace: namespace,
				},
				Spec: rolloutv1alpha1.RolloutSpec{
					// Minimal spec for testing
				},
				Status: rolloutv1alpha1.RolloutStatus{
					// Initialize with empty history
					History: []rolloutv1alpha1.DeploymentHistoryEntry{},
				},
			}
			Expect(k8sClient.Create(ctx, rollout)).To(Succeed())
		})

		It("should correctly identify health checks for rollout", func() {
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}

			By("testing health check in same namespace")
			result := controllerReconciler.isHealthCheckForRollout(healthCheck, rollout)
			Expect(result).To(BeTrue())

			By("testing health check in different namespace")
			healthCheckDifferentNS := &rolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "different-ns-healthcheck",
					Namespace: "different-namespace",
				},
			}
			result = controllerReconciler.isHealthCheckForRollout(healthCheckDifferentNS, rollout)
			Expect(result).To(BeFalse())
		})

		It("should reset health check status", func() {
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  &RealClock{},
			}

			By("setting initial status")
			healthCheck.Status.Status = rolloutv1alpha1.HealthStatusHealthy
			healthCheck.Status.Message = stringPtr("Initial status")
			healthCheck.Status.LastErrorTime = &metav1.Time{Time: time.Now()}
			Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())

			By("resetting health check status")
			err := controllerReconciler.ResetHealthCheckStatus(ctx, healthCheck)
			Expect(err).NotTo(HaveOccurred())

			By("verifying status was reset")
			updatedHealthCheck := &rolloutv1alpha1.HealthCheck{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name:      healthCheck.Name,
				Namespace: healthCheck.Namespace,
			}, updatedHealthCheck)
			Expect(err).NotTo(HaveOccurred())
			Expect(updatedHealthCheck.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(updatedHealthCheck.Status.Message).NotTo(BeNil())
			Expect(*updatedHealthCheck.Status.Message).To(ContainSubstring("reset due to new deployment"))
			Expect(updatedHealthCheck.Status.LastChangeTime).NotTo(BeNil())
			Expect(updatedHealthCheck.Status.LastErrorTime).To(BeNil())
		})

		It("should handle sophisticated health check selector logic", func() {
			fakeClock := NewFakeClock()
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  fakeClock,
			}

			By("creating a rollout with health check selector")
			rolloutWithSelector := &rolloutv1alpha1.Rollout{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rollout-with-selector",
					Namespace: namespace,
				},
				Spec: rolloutv1alpha1.RolloutSpec{
					ReleaseSourceRef: &rolloutv1alpha1.ReleaseSourceReference{Name: "test-image-policy"},
					HealthCheckSelector: &rolloutv1alpha1.HealthCheckSelectorConfig{
						Selector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"app": "test-app",
							},
						},
					},
				},
				Status: rolloutv1alpha1.RolloutStatus{
					History: []rolloutv1alpha1.DeploymentHistoryEntry{},
				},
			}
			Expect(k8sClient.Create(ctx, rolloutWithSelector)).To(Succeed())

			By("creating health checks with different labels")
			healthCheckWithLabel := &rolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "healthcheck-with-label",
					Namespace: namespace,
					Labels: map[string]string{
						"app": "test-app",
					},
				},
				Spec: rolloutv1alpha1.HealthCheckSpec{
					Class: stringPtr("kustomization"),
				},
			}
			Expect(k8sClient.Create(ctx, healthCheckWithLabel)).To(Succeed())

			healthCheckWithoutLabel := &rolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "healthcheck-without-label",
					Namespace: namespace,
					Labels: map[string]string{
						"app": "other-app",
					},
				},
				Spec: rolloutv1alpha1.HealthCheckSpec{
					Class: stringPtr("kustomization"),
				},
			}
			Expect(k8sClient.Create(ctx, healthCheckWithoutLabel)).To(Succeed())

			By("testing selector matching")
			// Health check with matching label should be associated
			Expect(controllerReconciler.isHealthCheckForRollout(healthCheckWithLabel, rolloutWithSelector)).To(BeTrue())

			// Health check without matching label should not be associated
			Expect(controllerReconciler.isHealthCheckForRollout(healthCheckWithoutLabel, rolloutWithSelector)).To(BeFalse())

			By("testing rollout without selector (backward compatibility)")
			rolloutWithoutSelector := &rolloutv1alpha1.Rollout{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rollout-without-selector",
					Namespace: namespace,
				},
				Spec: rolloutv1alpha1.RolloutSpec{
					ReleaseSourceRef: &rolloutv1alpha1.ReleaseSourceReference{Name: "test-image-policy"},
				},
				Status: rolloutv1alpha1.RolloutStatus{
					History: []rolloutv1alpha1.DeploymentHistoryEntry{},
				},
			}
			Expect(k8sClient.Create(ctx, rolloutWithoutSelector)).To(Succeed())

			// Both health checks should be associated (namespace-based matching)
			Expect(controllerReconciler.isHealthCheckForRollout(healthCheckWithLabel, rolloutWithoutSelector)).To(BeTrue())
			Expect(controllerReconciler.isHealthCheckForRollout(healthCheckWithoutLabel, rolloutWithoutSelector)).To(BeTrue())
		})

		It("should handle namespace selector logic", func() {
			fakeClock := NewFakeClock()
			controllerReconciler := &HealthCheckReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				Clock:  fakeClock,
			}

			By("creating a namespace with labels")
			labeledNamespace := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "labeled-namespace",
					Labels: map[string]string{
						"environment": "test",
					},
				},
			}
			Expect(k8sClient.Create(ctx, labeledNamespace)).To(Succeed())

			By("creating a rollout with namespace selector")
			rolloutWithNamespaceSelector := &rolloutv1alpha1.Rollout{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-rollout-namespace-selector",
					Namespace: namespace,
				},
				Spec: rolloutv1alpha1.RolloutSpec{
					ReleaseSourceRef: &rolloutv1alpha1.ReleaseSourceReference{Name: "test-image-policy"},
					HealthCheckSelector: &rolloutv1alpha1.HealthCheckSelectorConfig{
						NamespaceSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"environment": "test",
							},
						},
					},
				},
				Status: rolloutv1alpha1.RolloutStatus{
					History: []rolloutv1alpha1.DeploymentHistoryEntry{},
				},
			}
			Expect(k8sClient.Create(ctx, rolloutWithNamespaceSelector)).To(Succeed())

			By("creating health checks in different namespaces")
			healthCheckInLabeledNamespace := &rolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "healthcheck-in-labeled-namespace",
					Namespace: "labeled-namespace",
				},
				Spec: rolloutv1alpha1.HealthCheckSpec{
					Class: stringPtr("kustomization"),
				},
			}
			Expect(k8sClient.Create(ctx, healthCheckInLabeledNamespace)).To(Succeed())

			By("testing namespace selector matching")
			// Health check in labeled namespace should be associated
			Expect(controllerReconciler.isHealthCheckForRollout(healthCheckInLabeledNamespace, rolloutWithNamespaceSelector)).To(BeTrue())

			// Health check in current namespace should not be associated (no matching namespace label)
			Expect(controllerReconciler.isHealthCheckForRollout(healthCheck, rolloutWithNamespaceSelector)).To(BeFalse())
		})
	})
})

var _ = Describe("HealthCheck retry reset", func() {
	ctx := context.Background()
	var namespace string
	var healthCheck *rolloutv1alpha1.HealthCheck
	var rollout *rolloutv1alpha1.Rollout
	var reconciler *HealthCheckReconciler

	BeforeEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "retry-hc-ns-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		namespace = ns.Name

		healthCheck = &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "hc", Namespace: namespace},
			Spec:       rolloutv1alpha1.HealthCheckSpec{Class: stringPtr("kustomization")},
		}
		Expect(k8sClient.Create(ctx, healthCheck)).To(Succeed())

		rollout = &rolloutv1alpha1.Rollout{
			ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: namespace},
			Spec:       rolloutv1alpha1.RolloutSpec{},
		}
		Expect(k8sClient.Create(ctx, rollout)).To(Succeed())

		reconciler = &HealthCheckReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Clock:  &RealClock{},
		}
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	})

	setHistory := func(deployAt, retryAt *time.Time) {
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: rollout.Name, Namespace: namespace}, rollout)).To(Succeed())
		entry := rolloutv1alpha1.DeploymentHistoryEntry{
			Version: rolloutv1alpha1.VersionInfo{Tag: "v1.0.0"},
		}
		if deployAt != nil {
			entry.Timestamp = metav1.NewTime(*deployAt)
		}
		if retryAt != nil {
			ts := metav1.NewTime(*retryAt)
			entry.LastRetryTimestamp = &ts
		}
		rollout.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{entry}
		Expect(k8sClient.Status().Update(ctx, rollout)).To(Succeed())
	}

	It("resets health check when LastErrorTime is before LastRetryTimestamp", func() {
		deployAt := time.Now().Add(-3 * time.Hour)
		errAt := metav1.NewTime(time.Now().Add(-1 * time.Hour))
		retryAt := time.Now().Add(-30 * time.Minute)

		// Seed HealthCheck with an error that is AFTER the deployment but BEFORE the retry.
		healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
			Status:         rolloutv1alpha1.HealthStatusUnhealthy,
			Message:        stringPtr("stale failure"),
			LastChangeTime: &errAt,
			LastErrorTime:  &errAt,
		}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())
		setHistory(&deployAt, &retryAt)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: healthCheck.Name, Namespace: namespace}})
		Expect(err).NotTo(HaveOccurred())

		updated := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: healthCheck.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		Expect(updated.Status.LastErrorTime).To(BeNil())
	})

	It("does not reset when LastErrorTime is after LastRetryTimestamp", func() {
		deployAt := time.Now().Add(-3 * time.Hour)
		retryAt := time.Now().Add(-30 * time.Minute)
		errAt := metav1.NewTime(time.Now().Add(-5 * time.Minute))

		healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
			Status:         rolloutv1alpha1.HealthStatusUnhealthy,
			Message:        stringPtr("fresh failure"),
			LastChangeTime: &errAt,
			LastErrorTime:  &errAt,
		}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())
		setHistory(&deployAt, &retryAt)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: healthCheck.Name, Namespace: namespace}})
		Expect(err).NotTo(HaveOccurred())

		updated := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: healthCheck.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusUnhealthy))
		Expect(updated.Status.LastErrorTime).NotTo(BeNil())
	})

	It("uses retry timestamp as cutoff even when deployment is older", func() {
		// Scenario: deployment long ago, HealthCheck error recorded AFTER deployment,
		// user then requests retry → LastRetryTimestamp becomes the effective cutoff.
		deployAt := time.Now().Add(-5 * time.Hour)
		errAt := metav1.NewTime(time.Now().Add(-2 * time.Hour))
		retryAt := time.Now().Add(-10 * time.Minute)

		healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
			Status:         rolloutv1alpha1.HealthStatusUnhealthy,
			Message:        stringPtr("post-deploy but pre-retry"),
			LastChangeTime: &errAt,
			LastErrorTime:  &errAt,
		}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())
		setHistory(&deployAt, &retryAt)

		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: healthCheck.Name, Namespace: namespace}})
		Expect(err).NotTo(HaveOccurred())

		updated := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: healthCheck.Name, Namespace: namespace}, updated)).To(Succeed())
		Expect(updated.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
	})
})

var _ = Describe("HealthCheck reset across namespaces (namespaceSelector)", func() {
	ctx := context.Background()
	var rolloutNS, checkNS string
	var reconciler *HealthCheckReconciler
	var rollout *rolloutv1alpha1.Rollout
	var healthCheck *rolloutv1alpha1.HealthCheck

	BeforeEach(func() {
		rns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "xns-rollout-"}}
		Expect(k8sClient.Create(ctx, rns)).To(Succeed())
		rolloutNS = rns.Name
		cns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			GenerateName: "xns-checks-",
			Labels:       map[string]string{"kuberik-test/xns": "yes"},
		}}
		Expect(k8sClient.Create(ctx, cns)).To(Succeed())
		checkNS = cns.Name

		rollout = &rolloutv1alpha1.Rollout{
			ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: rolloutNS},
			Spec: rolloutv1alpha1.RolloutSpec{
				HealthCheckSelector: &rolloutv1alpha1.HealthCheckSelectorConfig{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kuberik-test/xns": "yes"}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, rollout)).To(Succeed())

		// A check that stays Healthy and has not changed since long before the deploy.
		healthCheck = &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "hc", Namespace: checkNS},
			Spec:       rolloutv1alpha1.HealthCheckSpec{Class: stringPtr("kustomization")},
		}
		Expect(k8sClient.Create(ctx, healthCheck)).To(Succeed())
		old := metav1.NewTime(time.Now().Add(-3 * time.Hour))
		healthCheck.Status = rolloutv1alpha1.HealthCheckStatus{
			Status:         rolloutv1alpha1.HealthStatusHealthy,
			LastChangeTime: &old,
		}
		Expect(k8sClient.Status().Update(ctx, healthCheck)).To(Succeed())

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rollout), rollout)).To(Succeed())
		rollout.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{{
			Version:   rolloutv1alpha1.VersionInfo{Tag: "v2"},
			Timestamp: metav1.NewTime(time.Now().Add(-1 * time.Minute)),
		}}
		Expect(k8sClient.Status().Update(ctx, rollout)).To(Succeed())

		reconciler = &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: &RealClock{}}
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: rolloutNS}})).To(Succeed())
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: checkNS}})).To(Succeed())
	})

	It("resets a check in a selected namespace after the rollout deploys", func() {
		_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(healthCheck)})
		Expect(err).NotTo(HaveOccurred())

		updated := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(healthCheck), updated)).To(Succeed())
		Expect(updated.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		Expect(updated.Status.LastChangeTime.Time).To(BeTemporally(">", rollout.Status.History[0].Timestamp.Time))
	})

	It("enqueues checks in selected namespaces when the rollout changes", func() {
		reqs := reconciler.findHealthChecksForRollout(ctx, rollout)
		Expect(reqs).To(ContainElement(reconcile.Request{NamespacedName: client.ObjectKeyFromObject(healthCheck)}))
	})
})
