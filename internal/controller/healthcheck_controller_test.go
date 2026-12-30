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

			By("a Rollout with no healthCheckSelector selects nothing")
			Expect(controllerReconciler.isHealthCheckForRollout(healthCheck, rollout)).To(BeFalse())

			By("testing health check in same namespace")
			rollout.Spec.HealthCheckSelector = &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{}}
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

			By("testing rollout without selector")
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

			// A Rollout without a selector selects no check, in its namespace or any other.
			Expect(controllerReconciler.isHealthCheckForRollout(healthCheckWithLabel, rolloutWithoutSelector)).To(BeFalse())
			Expect(controllerReconciler.isHealthCheckForRollout(healthCheckWithoutLabel, rolloutWithoutSelector)).To(BeFalse())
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
						Selector: &metav1.LabelSelector{},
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
