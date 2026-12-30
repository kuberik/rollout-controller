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

var _ = Describe("ResourceHealthCheck generator", func() {
	ctx := context.Background()
	var ns string
	var rec *ResourceHealthCheckReconciler

	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "rhc-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		rec = &ResourceHealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	reconcileOnce := func(name string) *rolloutv1alpha1.HealthCheck {
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		hc := &rolloutv1alpha1.HealthCheck{}
		ExpectWithOffset(1, k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, hc)).To(Succeed())
		return hc
	}
	bake := func() *rolloutv1alpha1.BakeSpec {
		return &rolloutv1alpha1.BakeSpec{
			Time:    &metav1.Duration{Duration: 10 * 60e9},
			MinTime: &metav1.Duration{Duration: 2 * 60e9},
		}
	}

	It("generates a kustomization HealthCheck for appliedBy Kustomization", func() {
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "rel", Namespace: ns, Labels: map[string]string{"app": "api"}},
			Spec: rolloutv1alpha1.ResourceHealthCheckSpec{
				Target: rolloutv1alpha1.ResourceTarget{AppliedBy: &rolloutv1alpha1.AppliedBy{
					Kind: rolloutv1alpha1.AppliedByKustomization, Name: "api", Namespace: "flux-system"}},
				Bake: bake(),
			},
		}
		Expect(k8sClient.Create(ctx, rhc)).To(Succeed())
		hc := reconcileOnce("rel")
		Expect(*hc.Spec.Class).To(Equal("kustomization"))
		Expect(hc.Annotations).To(HaveKeyWithValue("healthcheck.kuberik.com/kustomization", "flux-system/api"))
		Expect(hc.Labels).To(HaveKeyWithValue("app", "api"))
		Expect(hc.Spec.SourceRef).To(Equal(&rolloutv1alpha1.HealthCheckSourceRef{
			APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: "rel"}))
		Expect(hc.Spec.Bake.Time.Duration.Minutes()).To(BeNumerically("==", 10))
		ref := metav1.GetControllerOf(hc)
		Expect(ref).NotTo(BeNil())
		Expect(ref.Kind).To(Equal("ResourceHealthCheck"))
		Expect(ref.Name).To(Equal("rel"))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rhc), rhc)).To(Succeed())
		Expect(rhc.Status.HealthCheckName).To(Equal("rel"))
		Expect(rhc.Status.Conditions).To(HaveLen(1))
		Expect(rhc.Status.Conditions[0].Type).To(Equal("Ready"))
		Expect(rhc.Status.Conditions[0].Status).To(Equal(metav1.ConditionTrue))
	})

	It("maps appliedBy HelmRelease to the helmrelease class, defaulting the namespace", func() {
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "chart", Namespace: ns},
			Spec: rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{
				AppliedBy: &rolloutv1alpha1.AppliedBy{Kind: rolloutv1alpha1.AppliedByHelmRelease, Name: "api"}}},
		}
		Expect(k8sClient.Create(ctx, rhc)).To(Succeed())
		hc := reconcileOnce("chart")
		Expect(*hc.Spec.Class).To(Equal("helmrelease"))
		Expect(hc.Annotations).To(HaveKeyWithValue("healthcheck.kuberik.com/helmrelease", ns+"/api"))
	})

	It("maps a kind target to the kstatus class without a reference annotation", func() {
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "canary", Namespace: ns},
			Spec: rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{
				Group: "rollouts.kruise.io", Kind: "Rollout", Name: "api"}},
		}
		Expect(k8sClient.Create(ctx, rhc)).To(Succeed())
		hc := reconcileOnce("canary")
		Expect(*hc.Spec.Class).To(Equal("kstatus"))
		Expect(hc.Annotations).To(BeEmpty())
		Expect(hc.Spec.Bake).To(BeNil())
		Expect(hc.Labels).To(HaveKeyWithValue("resource.healthcheck.kuberik.com/target-kind", "Rollout"))
	})

	It("stamps the Kruise batch a pod check's selector names", func() {
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "batch2", Namespace: ns},
			Spec: rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{Kind: "Pod",
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api", "rollouts.kruise.io/rollout-batch-id": "2"}}}},
		}
		Expect(k8sClient.Create(ctx, rhc)).To(Succeed())
		hc := reconcileOnce("batch2")
		Expect(hc.Labels).To(HaveKeyWithValue("resource.healthcheck.kuberik.com/target-kind", "Pod"))
		Expect(hc.Labels).To(HaveKeyWithValue("resource.healthcheck.kuberik.com/batch-id", "2"))
	})

	It("stamps the target kind of a Pod check over the producer's labels", func() {
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "pods", Namespace: ns, Labels: map[string]string{"app": "api"}},
			Spec:       rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{Kind: "Pod", Name: "api"}},
		}
		Expect(k8sClient.Create(ctx, rhc)).To(Succeed())
		hc := reconcileOnce("pods")
		Expect(hc.Labels).To(HaveKeyWithValue("resource.healthcheck.kuberik.com/target-kind", "Pod"))
		Expect(hc.Labels).To(HaveKeyWithValue("app", "api"))
	})

	It("keeps labels and bake in sync on every reconcile", func() {
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "sync", Namespace: ns, Labels: map[string]string{"app": "api", "tier": "x"},
				Annotations: map[string]string{"note": "n", "kubectl.kubernetes.io/last-applied-configuration": "{}", "kustomize.toolkit.fluxcd.io/checksum": "c"}},
			Spec: rolloutv1alpha1.ResourceHealthCheckSpec{
				Target: rolloutv1alpha1.ResourceTarget{Kind: "Deployment", Group: "apps", Name: "api"},
				Bake:   bake(),
			},
		}
		Expect(k8sClient.Create(ctx, rhc)).To(Succeed())
		first := reconcileOnce("sync")
		Expect(first.Labels).To(HaveKeyWithValue("tier", "x"))
		Expect(first.Annotations).To(HaveKeyWithValue("note", "n"))
		Expect(first.Annotations).NotTo(HaveKey("kubectl.kubernetes.io/last-applied-configuration"))
		Expect(first.Annotations).NotTo(HaveKey("kustomize.toolkit.fluxcd.io/checksum"))

		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rhc), rhc)).To(Succeed())
		rhc.Labels = map[string]string{"app": "api2"}
		rhc.Spec.Bake.Time = &metav1.Duration{Duration: 30 * 60e9}
		Expect(k8sClient.Update(ctx, rhc)).To(Succeed())
		hc := reconcileOnce("sync")
		Expect(hc.Labels).To(Equal(map[string]string{"app": "api2", "resource.healthcheck.kuberik.com/target-kind": "Deployment"}))
		Expect(hc.Spec.Bake.Time.Duration.Minutes()).To(BeNumerically("==", 30))
	})

	It("does not take over a HealthCheck it does not control", func() {
		class := "kstatus"
		Expect(k8sClient.Create(ctx, &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: ns}, Spec: rolloutv1alpha1.HealthCheckSpec{Class: &class}})).To(Succeed())
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "mine", Namespace: ns},
			Spec:       rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{Kind: "Pod"}},
		}
		Expect(k8sClient.Create(ctx, rhc)).To(Succeed())
		hc := reconcileOnce("mine")
		Expect(hc.Spec.SourceRef).To(BeNil())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(rhc), rhc)).To(Succeed())
		Expect(rhc.Status.Conditions[0].Status).To(Equal(metav1.ConditionFalse))
		Expect(rhc.Status.Conditions[0].Reason).To(Equal("NameConflict"))
	})
})

var _ = Describe("ResourceHealthCheck and HealthCheck validation", func() {
	ctx := context.Background()
	var ns string
	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "rhc-cel-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
	})

	It("requires kind when appliedBy is unset", func() {
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "nokind", Namespace: ns},
			Spec:       rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{Name: "api"}},
		}
		err := k8sClient.Create(ctx, rhc)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("kind is required when appliedBy is not set"))
	})
	It("accepts appliedBy without kind", func() {
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "ok", Namespace: ns},
			Spec: rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{
				AppliedBy: &rolloutv1alpha1.AppliedBy{Kind: rolloutv1alpha1.AppliedByKustomization, Name: "a"}}},
		}
		Expect(k8sClient.Create(ctx, rhc)).To(Succeed())
	})
	It("rejects bake minTime above time and a zero time", func() {
		class := "kstatus"
		mk := func(b *rolloutv1alpha1.BakeSpec) error {
			return k8sClient.Create(ctx, &rolloutv1alpha1.HealthCheck{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "b-", Namespace: ns},
				Spec:       rolloutv1alpha1.HealthCheckSpec{Class: &class, Bake: b}})
		}
		d := func(s int) *metav1.Duration { return &metav1.Duration{Duration: time.Duration(s) * time.Second} }
		Expect(mk(&rolloutv1alpha1.BakeSpec{Time: d(60), MinTime: d(120)})).To(MatchError(ContainSubstring("minTime must not exceed time")))
		Expect(mk(&rolloutv1alpha1.BakeSpec{Time: d(0)})).To(MatchError(ContainSubstring("time must be greater than zero")))
		Expect(mk(&rolloutv1alpha1.BakeSpec{Time: d(120), MinTime: d(60)})).To(Succeed())
	})
	It("bounds spec.patches.bakePercent to 1..100", func() {
		mk := func(p int32) error {
			return k8sClient.Create(ctx, &rolloutv1alpha1.Rollout{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "r-", Namespace: ns},
				Spec:       rolloutv1alpha1.RolloutSpec{Patches: &rolloutv1alpha1.PatchRollout{BakePercent: &p}}})
		}
		Expect(mk(0)).NotTo(Succeed())
		Expect(mk(101)).NotTo(Succeed())
		Expect(mk(25)).To(Succeed())
	})
})
