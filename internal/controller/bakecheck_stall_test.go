package controller

import (
	"context"
	"time"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// a Kruise Rollout stalled by the step gate (BakeCheckFailed) is explained by
// the named step check, so the Rollout fails and rolls back at once. Nothing waits
// for RolloutTests.
var _ = Describe("A Kruise Rollout stalled on a failed step check", func() {
	ctx := context.Background()

	It("fails the Rollout and rolls back promptly", func() {
		e := newArEnv(ctx, arOpts{})
		defer e.cleanup(ctx)
		e.deployV2(ctx)
		ks := &kustomizev1.Kustomization{
			ObjectMeta: metav1.ObjectMeta{Name: "ks", Namespace: e.ns},
			Spec: kustomizev1.KustomizationSpec{Path: "./", Wait: false,
				SourceRef: kustomizev1.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: "src"}},
		}
		Expect(k8sClient.Create(ctx, ks)).To(Succeed())
		e.clock.Add(time.Minute)
		ks.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded",
			Message: "applied", ObservedGeneration: ks.Generation, LastTransitionTime: metav1.NewTime(e.clock.Now())}}
		ks.Status.ObservedGeneration = ks.Generation
		kruise := failedObj("rollouts.kruise.io/v1beta1", "Rollout", e.ns, "web", nil, map[string]interface{}{
			"type": "Stalled", "status": "True", "reason": "BakeCheckFailed",
			"message":            "Health check " + e.ns + "/step-1 failed for canary rev-1 (attempt 1) (Unhealthy). Rollout is paused and requires manual intervention.",
			"lastTransitionTime": e.clock.Now().UTC().Format(time.RFC3339)})
		ks.Status.Inventory = inventoryOf(kruise)
		Expect(k8sClient.Status().Update(ctx, ks)).To(Succeed())

		wc, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme.Scheme})
		Expect(err).NotTo(HaveOccurred())
		c := interceptor.NewClient(wc, interceptor.Funcs{Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if u, ok := obj.(*unstructured.Unstructured); ok && u.GetKind() == "Rollout" && schema.FromAPIVersionAndKind(u.GetAPIVersion(), u.GetKind()).Group != "" {
				kruise.DeepCopyInto(u)
				return nil
			}
			return cl.Get(ctx, key, obj, opts...)
		}})
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Annotations = map[string]string{"healthcheck.kuberik.com/kustomization": "ks"}
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		health := &KustomizationHealthReconciler{Client: c, Scheme: k8sClient.Scheme(), Clock: e.clock}
		_, err = health.Reconcile(ctx, reconcile.Request{NamespacedName: e.hcKey})
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusUnhealthy))
		Expect(hc.Status.Failures).To(HaveLen(1))
		Expect(hc.Status.FailuresDeferred).To(BeFalse())

		e.reconcile(ctx)
		h := e.get(ctx).Status.History
		Expect(*h[1].BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusFailed), "the stall is explained: nothing to wait for")
		Expect(h).To(HaveLen(3), "the rollback deploy")
	})
})

// Rollouts that carry no spec.bakeTime or spec.deployTimeout have a check with
// its own spec.bake. A check turning Unhealthy must still wake the Rollout it is
// selected by, or the failure waits for the next unrelated event or requeue
// (160 s in run 10).
var _ = Describe("A HealthCheck event wakes a Rollout that bakes by per-check spec.bake", func() {
	ctx := context.Background()

	It("enqueues a Rollout without bakeTime or deployTimeout for a check with spec.bake", func() {
		e := newArEnv(ctx, arOpts{})
		defer e.cleanup(ctx)
		ro := e.get(ctx)
		ro.Spec.BakeTime, ro.Spec.DeployTimeout = nil, nil
		Expect(k8sClient.Update(ctx, ro)).To(Succeed())

		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Spec.Bake = &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 3 * time.Minute}, Timeout: &metav1.Duration{Duration: 15 * time.Minute}}
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())

		Expect(e.r.findRolloutsForHealthCheck(ctx, hc)).To(ConsistOf(reconcile.Request{NamespacedName: e.key}))
	})
})
