package controller

// Succeeded is decided on live reads, not on a cache one version behind; and a deploy that
// only writes a postBuild.substitute variable changes no source revision.

import (
	"context"
	"time"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

var _ = Describe("Succeeded is confirmed on live reads", func() {
	ctx := context.Background()

	It("holds Succeeded while the live read disagrees, and fails once the cache catches up", func() {
		e := newArEnv(ctx, arOpts{disabled: true})
		defer e.cleanup(ctx)
		ro := e.get(ctx)
		ro.Spec.BakeTime, ro.Spec.DeployTimeout = nil, nil
		Expect(k8sClient.Update(ctx, ro)).To(Succeed())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Spec.Bake = &rolloutv1alpha1.BakeSpec{Timeout: &metav1.Duration{Duration: time.Hour}}
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		e.deployV2(ctx)

		e.clock.Add(time.Minute)
		now := metav1.NewTime(e.clock.Now())
		stale := hc.DeepCopy()
		stale.Status.Status = rolloutv1alpha1.HealthStatusHealthy
		stale.Status.HealthySince, stale.Status.LastChangeTime, stale.Status.LastEvaluatedTime = &now, &now, &now
		e.clock.Add(time.Second)
		later := metav1.NewTime(e.clock.Now())
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Status.Status = rolloutv1alpha1.HealthStatusUnhealthy
		hc.Status.LastErrorTime, hc.Status.LastChangeTime, hc.Status.LastEvaluatedTime = &later, &later, &later
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())

		wc, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(err).NotTo(HaveOccurred())
		staleClient := interceptor.NewClient(wc, interceptor.Funcs{List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if l, ok := list.(*rolloutv1alpha1.HealthCheckList); ok {
				l.Items = []rolloutv1alpha1.HealthCheck{*stale}
				return nil
			}
			return cl.List(ctx, list, opts...)
		}})
		e.r.Client, e.r.APIReader = staleClient, k8sClient
		res, err := e.r.Reconcile(ctx, reconcile.Request{NamespacedName: e.key})
		Expect(err).NotTo(HaveOccurred())
		Expect(*e.get(ctx).Status.History[0].BakeStatus).NotTo(Equal(rolloutv1alpha1.BakeStatusSucceeded), "the live read refuses it")
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(res.RequeueAfter).To(BeNumerically("<=", 2*time.Second))

		e.r.Client = k8sClient // the cache has caught up
		e.reconcile(ctx)
		Expect(*e.get(ctx).Status.History[0].BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusFailed))
	})
})

var _ = Describe("a substitute-only deploy changes no source revision", func() {
	ctx := context.Background()

	// A Kustomization of the Rollout (substitute annotation), whose source revision is
	// the same before and after the deploy: only its spec (postBuild.substitute) changes.
	newKs := func(e *arEnv) *kustomizev1.Kustomization {
		GinkgoHelper()
		ks := &kustomizev1.Kustomization{
			ObjectMeta: metav1.ObjectMeta{Name: "app-ks", Namespace: e.ns,
				Annotations: map[string]string{"rollout.kuberik.com/substitute.IMAGE_TAG.from": "app"}},
			Spec: kustomizev1.KustomizationSpec{Path: "./", SourceRef: kustomizev1.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: "src"},
				PostBuild: &kustomizev1.PostBuild{Substitute: map[string]string{"IMAGE_TAG": "v1"}}},
		}
		Expect(k8sClient.Create(ctx, ks)).To(Succeed())
		return ks
	}
	ready := func(ks *kustomizev1.Kustomization, gen int64, inv *unstructured.Unstructured) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks)).To(Succeed())
		ks.Status.ObservedGeneration = gen
		ks.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded",
			Message: "applied", ObservedGeneration: gen, LastTransitionTime: metav1.Now()}}
		if inv != nil {
			ks.Status.Inventory = inventoryOf(inv)
		}
		Expect(k8sClient.Status().Update(ctx, ks)).To(Succeed())
	}

	It("does not call the release applied, nor a check Healthy for it, until Flux reconciled the new generation", func() {
		e := newArEnv(ctx, arOpts{disabled: true, class: healthCheckClassKustomization,
			hcAnnotations: map[string]string{"healthcheck.kuberik.com/kustomization": "app-ks"}})
		defer e.cleanup(ctx)
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: e.ns}}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		inv := &unstructured.Unstructured{}
		inv.SetAPIVersion("v1")
		inv.SetKind("ConfigMap")
		inv.SetNamespace(e.ns)
		inv.SetName("cm")
		ks := newKs(e)
		ready(ks, ks.Generation, inv) // v1 applied

		// The deploy: the Rollout writes the variable. The generation moves, nothing else does.
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks)).To(Succeed())
		ks.Spec.PostBuild.Substitute["IMAGE_TAG"] = "v2"
		Expect(k8sClient.Update(ctx, ks)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks)).To(Succeed())
		Expect(ks.Generation).To(BeEquivalentTo(2))

		rollout := e.get(ctx)
		applied, why, err := releaseApplied(ctx, k8sClient, rollout)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(BeFalse(), "Ready was written for generation 1: the old release")
		Expect(why).To(ContainSubstring("generation 2"))

		// The Kustomization check does not read the old release as Healthy either.
		health := &KustomizationHealthReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: e.clock}
		_, err = health.Reconcile(ctx, reconcile.Request{NamespacedName: e.hcKey})
		Expect(err).NotTo(HaveOccurred())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: e.ns, Name: "hc"}, hc)).To(Succeed())
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		Expect(*hc.Status.Message).To(ContainSubstring("generation 2"))

		// Flux has applied generation 2.
		ready(ks, 2, inv)
		applied, _, err = releaseApplied(ctx, k8sClient, rollout)
		Expect(err).NotTo(HaveOccurred())
		Expect(applied).To(BeTrue())
		e.clock.Add(time.Second)
		_, err = health.Reconcile(ctx, reconcile.Request{NamespacedName: e.hcKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: e.ns, Name: "hc"}, hc)).To(Succeed())
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
	})
})
