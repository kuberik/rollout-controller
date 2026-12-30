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

	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// racingStatusClient runs before just ahead of each HealthCheck status update, so a
// spec can make another writer win the race.
type racingStatusClient struct {
	client.Client
	before func(*rolloutv1alpha1.HealthCheck)
}

func (c *racingStatusClient) Status() client.SubResourceWriter {
	return &racingStatusWriter{SubResourceWriter: c.Client.Status(), c: c}
}

type racingStatusWriter struct {
	client.SubResourceWriter
	c *racingStatusClient
}

func (w *racingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if hc, ok := obj.(*rolloutv1alpha1.HealthCheck); ok {
		w.c.before(hc)
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

var _ = Describe("KustomizationHealth with wait: true", func() {
	ctx := context.Background()
	var namespace string
	var kustomization *kustomizev1.Kustomization
	var healthCheckKey types.NamespacedName

	BeforeEach(func() {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "kh-wait-ns-"}}
		Expect(k8sClient.Create(ctx, ns)).To(Succeed())
		namespace = ns.Name

		kustomization = &kustomizev1.Kustomization{
			ObjectMeta: metav1.ObjectMeta{Name: "ks", Namespace: namespace},
			Spec: kustomizev1.KustomizationSpec{
				Path:      "./",
				Wait:      true,
				SourceRef: kustomizev1.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: "src"},
			},
		}
		Expect(k8sClient.Create(ctx, kustomization)).To(Succeed())

		healthCheck := &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{
				Name:        "hc",
				Namespace:   namespace,
				Annotations: map[string]string{"healthcheck.kuberik.com/kustomization": "ks"},
			},
			Spec: rolloutv1alpha1.HealthCheckSpec{Class: stringPtr("kustomization")},
		}
		Expect(k8sClient.Create(ctx, healthCheck)).To(Succeed())
		healthCheckKey = types.NamespacedName{Name: "hc", Namespace: namespace}
	})

	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
	})

	// setConditions mirrors kustomize-controller's status after a reconciliation.
	setConditions := func(conditions ...metav1.Condition) {
		for i := range conditions {
			conditions[i].ObservedGeneration = kustomization.Generation
			conditions[i].LastTransitionTime = metav1.NewTime(time.Now().Add(-time.Minute).Truncate(time.Second))
		}
		kustomization.Status.Conditions = conditions
		kustomization.Status.ObservedGeneration = kustomization.Generation
		Expect(k8sClient.Status().Update(ctx, kustomization)).To(Succeed())
	}

	reconcileHealthCheck := func() *rolloutv1alpha1.HealthCheck {
		r := &KustomizationHealthReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			Clock:  &RealClock{},
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: healthCheckKey})
		Expect(err).NotTo(HaveOccurred())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, healthCheckKey, hc)).To(Succeed())
		return hc
	}

	It("reports unhealthy when kustomize-controller's health check failed", func() {
		// After a failed health check Flux keeps Reconciling=True (ProgressingWithRetry),
		// which kstatus alone would report as in progress.
		setConditions(
			metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: fluxmeta.HealthCheckFailedReason, Message: "timeout waiting for: [Deployment/app/web status: 'Failed']"},
			metav1.Condition{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingWithRetryReason, Message: "retrying"},
		)
		hc := reconcileHealthCheck()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusUnhealthy))
		Expect(*hc.Status.Message).To(ContainSubstring(fluxmeta.HealthCheckFailedReason))
		Expect(hc.Status.LastErrorTime).NotTo(BeNil())
		Expect(hc.Status.LastErrorTime.Time).To(BeTemporally("==", kustomization.Status.Conditions[0].LastTransitionTime.Time))
	})

	It("reports healthy from the Ready condition without an inventory", func() {
		setConditions(metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ReconciliationSucceededReason, Message: "Applied revision: v1"})
		hc := reconcileHealthCheck()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
	})

	It("reports pending when health checks were canceled for a new revision", func() {
		setConditions(metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: fluxmeta.HealthCheckCanceledReason, Message: "New reconciliation triggered by OCIRepository/ns/src"})
		hc := reconcileHealthCheck()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
	})

	It("reports pending while health checks are running", func() {
		setConditions(
			metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: fluxmeta.ProgressingReason, Message: "Reconciliation in progress"},
			metav1.Condition{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason, Message: "Running health checks"},
		)
		hc := reconcileHealthCheck()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
	})

	It("reports pending when the Ready condition predates the current generation", func() {
		setConditions(metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ReconciliationSucceededReason, Message: "Applied revision: v1"})
		kustomization.Spec.Path = "./other"
		Expect(k8sClient.Update(ctx, kustomization)).To(Succeed())
		hc := reconcileHealthCheck()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
	})

	It("keeps checking managed resources when wait is false", func() {
		kustomization.Spec.Wait = false
		Expect(k8sClient.Update(ctx, kustomization)).To(Succeed())
		setConditions(metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ReconciliationSucceededReason, Message: "Applied revision: v1"})
		hc := reconcileHealthCheck()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		Expect(*hc.Status.Message).To(ContainSubstring("no managed resources"))
	})

	// A periodic reconcile of an already applied revision is not a change.
	Context("steady-state reconcile", func() {
		steady := func() {
			kustomization.Status.LastAttemptedRevision = "basic@sha256:aaa"
			kustomization.Status.LastAppliedRevision = "basic@sha256:aaa"
			setConditions(
				metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: fluxmeta.ProgressingReason, Message: "Reconciliation in progress"},
				metav1.Condition{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason, Message: "Reconciliation in progress"},
			)
		}

		It("stays Healthy with wait: true while Reconciling=True on the applied revision", func() {
			steady()
			Expect(reconcileHealthCheck().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		})

		It("stays Healthy with wait: false while Reconciling=True on the applied revision", func() {
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: namespace}}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			kustomization.Spec.Wait = false
			Expect(k8sClient.Update(ctx, kustomization)).To(Succeed())
			kustomization.Status.Inventory = &kustomizev1.ResourceInventory{Entries: []kustomizev1.ResourceRef{{ID: namespace + "_cm__ConfigMap", Version: "v1"}}}
			steady()
			Expect(reconcileHealthCheck().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		})

		It("is Pending while a new revision is being applied", func() {
			kustomization.Status.LastAttemptedRevision = "basic@sha256:bbb"
			kustomization.Status.LastAppliedRevision = "basic@sha256:aaa"
			setConditions(
				metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionUnknown, Reason: fluxmeta.ProgressingReason, Message: "Reconciliation in progress"},
				metav1.Condition{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingReason, Message: "Reconciliation in progress"},
			)
			Expect(reconcileHealthCheck().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		})
	})

	// demo evidence shape, Ready=False BuildFailed together with Reconciling=True.
	for _, wait := range []bool{true, false} {
		It("reports a failed apply Unhealthy at the Ready transition time (wait: "+map[bool]string{true: "true", false: "false"}[wait]+")", func() {
			kustomization.Spec.Wait = wait
			Expect(k8sClient.Update(ctx, kustomization)).To(Succeed())
			kustomization.Status.LastAttemptedRevision = "basic@sha256:bbb"
			kustomization.Status.LastAppliedRevision = "basic@sha256:aaa"
			setConditions(
				metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: fluxmeta.BuildFailedReason, Message: "MalformedYAMLError: yaml: line 12"},
				metav1.Condition{Type: fluxmeta.ReconcilingCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ProgressingWithRetryReason, Message: "Building manifests for revision basic@sha256:bbb"},
			)
			hc := reconcileHealthCheck()
			Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusUnhealthy))
			Expect(*hc.Status.Message).To(ContainSubstring(fluxmeta.BuildFailedReason))
			Expect(hc.Status.LastErrorTime.Time).To(BeTemporally("==", kustomization.Status.Conditions[0].LastTransitionTime.Time))
		})
	}

	// A write that loses a race is not re-merged. Its verdict was computed from a
	// source reading older than the write that won, so the reconcile starts over and evaluates again; the
	// fresh object is the base, so what the other writer put there is kept.
	It("a conflicting status write evaluates again on the fresh object, not re-merging the verdict it had, and loses no history", func() {
		setConditions(metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: fluxmeta.BuildFailedReason, Message: "boom"})
		conflicts := 0
		witness := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
		racing := &racingStatusClient{Client: k8sClient, before: func(hc *rolloutv1alpha1.HealthCheck) {
			if conflicts > 0 {
				return
			}
			conflicts++
			// Another writer lands first, and the source changes after the evaluation that is about to be written.
			other := &rolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), other)).To(Succeed())
			other.Status.LastErrorTime = &witness
			Expect(k8sClient.Status().Update(ctx, other)).To(Succeed())
			setConditions(metav1.Condition{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: fluxmeta.ReconciliationSucceededReason, Message: "Applied revision: v1"})
		}}
		r := &KustomizationHealthReconciler{Client: racing, Scheme: k8sClient.Scheme(), Clock: &RealClock{}}
		res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: healthCheckKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(conflicts).To(Equal(1))
		Expect(res.Requeue).To(BeTrue(), "start the reconcile over")
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, healthCheckKey, hc)).To(Succeed())
		Expect(hc.Status.Status).NotTo(Equal(rolloutv1alpha1.HealthStatusUnhealthy), "the verdict computed before the conflict is not written")
		Expect(hc.Status.LastErrorTime).NotTo(BeNil(), "what the other writer put there is kept")
		By("the next reconcile evaluates the source again")
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: healthCheckKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, healthCheckKey, hc)).To(Succeed())
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		Expect(hc.Status.HealthySince).NotTo(BeNil())
		Expect(hc.Status.LastErrorTime.Time).To(BeTemporally("==", witness.Time))
	})
})
