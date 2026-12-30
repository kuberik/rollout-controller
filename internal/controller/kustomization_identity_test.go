package controller

// At the provider: what the Kustomization class observes (the applied
// revision and the generation Flux reconciled), and that a restart of the clock never
// erases a failure.

import (
	"context"
	"time"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

var _ = Describe("the Kustomization check's identity", func() {
	ctx := context.Background()
	var (
		e      *arEnv
		ks     *kustomizev1.Kustomization
		health *KustomizationHealthReconciler
		inv    *unstructured.Unstructured
	)
	applied := func(rev string, gen int64) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks)).To(Succeed())
		ks.Status.LastAppliedRevision, ks.Status.LastAttemptedRevision = rev, rev
		ks.Status.ObservedGeneration = gen
		ks.Status.Inventory = inventoryOf(inv)
		ks.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded",
			Message: "applied", ObservedGeneration: gen, LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, ks)).To(Succeed())
	}
	read := func() *rolloutv1alpha1.HealthCheck {
		GinkgoHelper()
		e.clock.Add(time.Minute)
		_, err := health.Reconcile(ctx, reconcile.Request{NamespacedName: e.hcKey})
		Expect(err).NotTo(HaveOccurred())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		return hc
	}

	BeforeEach(func() {
		e = newArEnv(ctx, arOpts{disabled: true, hcAnnotations: map[string]string{"healthcheck.kuberik.com/kustomization": "app-ks"}})
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: e.ns}}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		inv = &unstructured.Unstructured{}
		inv.SetAPIVersion("v1")
		inv.SetKind("ConfigMap")
		inv.SetNamespace(e.ns)
		inv.SetName("cm")
		ks = &kustomizev1.Kustomization{
			ObjectMeta: metav1.ObjectMeta{Name: "app-ks", Namespace: e.ns},
			Spec: kustomizev1.KustomizationSpec{Path: "./", SourceRef: kustomizev1.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: "src"},
				PostBuild: &kustomizev1.PostBuild{Substitute: map[string]string{"IMAGE_TAG": "v1"}}},
		}
		Expect(k8sClient.Create(ctx, ks)).To(Succeed())
		health = &KustomizationHealthReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: e.clock}
	})
	AfterEach(func() { e.cleanup(ctx) })

	It("restarts the clock on a new applied revision or reconciled generation, not on a periodic reconcile", func() {
		applied("r1", 1)
		first := read().Status.HealthySince.Time
		applied("r1", 1) // Flux reconciled again: nothing changed
		Expect(read().Status.HealthySince.Time).To(Equal(first))

		By("a new revision applied")
		applied("r2", 1)
		second := read().Status.HealthySince.Time
		Expect(second).To(BeTemporally(">", first))

		By("a substitute-only deploy: same revision, a new generation reconciled")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks)).To(Succeed())
		ks.Spec.PostBuild.Substitute["IMAGE_TAG"] = "v2"
		Expect(k8sClient.Update(ctx, ks)).To(Succeed())
		applied("r2", 2)
		Expect(read().Status.HealthySince.Time).To(BeTemporally(">", second))
	})

	It("a status written before the identity existed (healthySince, no observed) restarts at the first reading", func() {
		applied("r1", 1)
		old := metav1.NewTime(e.clock.Now().Add(-time.Hour))
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Status = rolloutv1alpha1.HealthCheckStatus{Status: rolloutv1alpha1.HealthStatusHealthy,
			HealthySince: &old, LastChangeTime: &old, LastEvaluatedTime: &old} // what a build without the identity left
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		got := read()
		Expect(got.Status.Observed).NotTo(BeNil())
		Expect(got.Status.HealthySince).NotTo(BeNil())
		Expect(got.Status.HealthySince.Time).To(BeTemporally(">", old.Time), "not the old healthySince: nothing is known about what it was about")
		second := read()
		Expect(second.Status.HealthySince.Time).To(Equal(got.Status.HealthySince.Time), "once: the next readings keep it")
	})

	It("a restart of the clock never erases a failure (a shared check)", func() {
		applied("r1", 1)
		read()
		// Rollout A's cutoff, then an error after it.
		cutoffA := e.clock.Now()
		e.clock.Add(time.Minute)
		errAt := metav1.NewTime(e.clock.Now())
		Expect(k8sClient.Get(ctx, e.hcKey, &rolloutv1alpha1.HealthCheck{})).To(Succeed())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: e.ns, Name: "hc"}, hc)).To(Succeed())
		hc.Status.Status, hc.Status.LastErrorTime, hc.Status.HealthySince = rolloutv1alpha1.HealthStatusUnhealthy, &errAt, nil
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())

		// Rollout B deploys through the same Kustomization: a new revision, healthy again.
		applied("r2", 1)
		got := read()
		Expect(got.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		Expect(got.Status.LastErrorTime).NotTo(BeNil())
		Expect(got.Status.LastErrorTime.Time).To(BeTemporally("==", errAt.Time), "the witness is untouched")
		res := bake.Evaluate(got.Status, &rolloutv1alpha1.BakeSpec{}, cutoffA, nil, e.clock.Now())
		Expect(res.Failed).To(BeTrue(), "A's attempt still fails on the error, whatever B's deploy did to the clock")
		// B's own attempt (cutoff after the error) bakes from the restart.
		resB := bake.Evaluate(got.Status, &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: time.Hour}}, errAt.Time.Add(time.Second), nil, e.clock.Now())
		Expect(resB.Failed).To(BeFalse())
		Expect(resB.Reason).To(Equal("Baking"))
	})

	// the Kustomization's identity includes the workloads of its inventory (their
	// template, not their replicas).
	It("a Deployment whose new template shows up a reading after the revision does not let the rollout count as bake", func() {
		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: e.ns},
			Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox:1"}}}}},
		}
		Expect(k8sClient.Create(ctx, dep)).To(Succeed())
		current := func() {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep)).To(Succeed())
			one := int32(1)
			dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: one, UpdatedReplicas: one, ReadyReplicas: one, AvailableReplicas: one,
				Conditions: []appsv1.DeploymentCondition{
					{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "x"},
					{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"}}}
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		}
		current()
		depObj := &unstructured.Unstructured{}
		depObj.SetAPIVersion("apps/v1")
		depObj.SetKind("Deployment")
		depObj.SetNamespace(e.ns)
		depObj.SetName("web")
		inv = depObj
		applied("r1", 1)
		first := read().Status.HealthySince.Time

		By("the new revision is applied, the Deployment still the old one and Healthy (a stale inventory reading)")
		applied("r2", 1)
		stale := read().Status.HealthySince.Time
		Expect(stale).To(BeTemporally(">", first), "the revision is a join")

		By("then the Deployment rolls: its template is new, not Healthy yet")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep)).To(Succeed())
		dep.Spec.Template.Spec.Containers[0].Image = "busybox:2"
		Expect(k8sClient.Update(ctx, dep)).To(Succeed()) // status.observedGeneration stays behind: in progress
		rolling := read()
		Expect(rolling.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		Expect(rolling.Status.HealthySince).To(BeNil(), "the new template is a second join: the stale reading's time is thrown away")

		By("Healthy again: the clock starts here, not at the stale reading")
		current()
		final := read().Status.HealthySince.Time
		Expect(final).To(BeTemporally(">", stale))
	})

	It("scaling the Deployment of the inventory (an HPA) does not restart the clock", func() {
		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: e.ns},
			Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox:1"}}}}},
		}
		Expect(k8sClient.Create(ctx, dep)).To(Succeed())
		current := func(n int32) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep)).To(Succeed())
			dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n,
				Conditions: []appsv1.DeploymentCondition{
					{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "x"},
					{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"}}}
			Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		}
		current(1)
		inv = &unstructured.Unstructured{}
		inv.SetAPIVersion("apps/v1")
		inv.SetKind("Deployment")
		inv.SetNamespace(e.ns)
		inv.SetName("web")
		applied("r1", 1)
		first := read().Status.HealthySince.Time
		for n := int32(2); n < 5; n++ {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep)).To(Succeed())
			dep.Spec.Replicas = &n
			Expect(k8sClient.Update(ctx, dep)).To(Succeed())
			current(n)
			Expect(read().Status.HealthySince.Time).To(Equal(first))
		}
	})

	It("a HelmRelease upgrade that keeps the chart version and the generation is still a change", func() {
		hr := func(version int, digest string) *unstructured.Unstructured {
			u := &unstructured.Unstructured{Object: map[string]interface{}{"status": map[string]interface{}{
				"history": []interface{}{map[string]interface{}{"chartVersion": "1.0.0", "version": int64(version), "digest": digest}}}}}
			return u
		}
		a, b := helmObserved(hr(3, "sha256:a")), helmObserved(hr(4, "sha256:a"))
		c := helmObserved(hr(3, "sha256:b"))
		Expect(a.Members).NotTo(Equal(b.Members))
		Expect(a.Members).NotTo(Equal(c.Members))
		Expect(a.Members).To(Equal(helmObserved(hr(3, "sha256:a")).Members))
	})
})
