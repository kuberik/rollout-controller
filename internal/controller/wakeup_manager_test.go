package controller

// Wake-up coverage: the real manager runs, nothing calls
// Reconcile, one change is made the way the producing controller makes it, and the
// consumer must react within a bound. Event-driven consumers get eventBound; a
// consumer that is interval-driven by design is asserted against its interval,
// named in the spec. The Rollout's own requeue is 10 s while a bake waits
// (pendingBakePoll), so eventBound (3 s) is below it: a missing watch is not
// hidden by the timer.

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
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

const wakeEventBound = 3 * time.Second

// startWake runs the Rollout controller (and, with health, the Kustomization check
// provider) against the namespace of e, with the real clock.
func startWake(e *arEnv, health bool) {
	GinkgoHelper()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: k8sClient.Scheme(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Cache:      cacheOptionsFor(e.ns),
		Controller: ctrlconfig.Controller{SkipNameValidation: ptrTo(true)},
	})
	Expect(err).NotTo(HaveOccurred())
	Expect((&RolloutReconciler{CatalogueAvailable: true, Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Clock: RealClock{}}).SetupWithManager(mgr)).To(Succeed())
	// The generic reconciler resets the checks for the attempts of the Rollouts that select them
	Expect((&HealthCheckReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Clock: RealClock{}}).SetupWithManager(mgr)).To(Succeed())
	if health {
		Expect((&KustomizationHealthReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Clock: RealClock{}}).SetupWithManager(mgr)).To(Succeed())
	}
	mctx, cancel := context.WithCancel(context.Background())
	DeferCleanup(cancel)
	go func() { defer GinkgoRecover(); _ = mgr.Start(mctx) }()
	Expect(mgr.GetCache().WaitForCacheSync(mctx)).To(BeTrue())
}

var _ = Describe("Wake-up coverage: the Rollout controller reacts with no manual Reconcile", func() {
	ctx := context.Background()
	var e *arEnv

	// perCheck: a Rollout with no bakeTime and no deployTimeout, one check with its own
	// spec.bake; the manager deploys v2 on its own.
	perCheck := func(bakeTime time.Duration, health bool) {
		GinkgoHelper()
		e = newArEnv(ctx, arOpts{disabled: true})
		ro := e.get(ctx)
		ro.Spec.BakeTime, ro.Spec.DeployTimeout = nil, nil
		Expect(k8sClient.Update(ctx, ro)).To(Succeed())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Spec.Bake = &rolloutv1alpha1.BakeSpec{Timeout: &metav1.Duration{Duration: 2*time.Hour + bakeTime}}
		if bakeTime > 0 {
			hc.Spec.Bake.Time = &metav1.Duration{Duration: bakeTime}
		}
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		startWake(e, health)
		Eventually(func() string { return e.bakeState(ctx) }, 10*time.Second, 100*time.Millisecond).Should(Equal("v2/Deploying"),
			"the manager deployed v2 by itself")
	}
	AfterEach(func() { e.cleanup(ctx) })

	// writeHC is the provider's write of a reading.
	writeHC := func(mut func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time)) {
		GinkgoHelper()
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			hc := &rolloutv1alpha1.HealthCheck{}
			if err := k8sClient.Get(ctx, e.hcKey, hc); err != nil {
				return err
			}
			mut(&hc.Status, metav1.NewTime(time.Now()))
			return k8sClient.Status().Update(ctx, hc)
		})).To(Succeed())
	}
	// settle: the deploy reconcile is over and the check has had no reading; the next
	// reconcile of the Rollout is its 10 s poll. Two seconds also put the deploy time
	// (second resolution) behind any error time written next.
	settle := func() { time.Sleep(2 * time.Second) }

	// Dependency: HealthCheck Unhealthy -> Rollout (event: the check carries its own spec.bake).
	It("HealthCheck Unhealthy fails a Rollout that bakes by per-check spec.bake only", func() {
		perCheck(time.Minute, false)
		settle()
		writeHC(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.LastErrorTime, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusUnhealthy, &now, &now, &now
		})
		Eventually(func() string { return e.bakeState(ctx) }, wakeEventBound, 100*time.Millisecond).Should(Equal("v2/Failed"))
	})

	// Dependency: HealthCheck Healthy -> Rollout (event).
	It("HealthCheck Healthy completes a Rollout whose only bake is the check's (no time)", func() {
		perCheck(0, false)
		settle()
		writeHC(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusHealthy, &now, &now, &now
		})
		Eventually(func() string { return e.bakeState(ctx) }, wakeEventBound, 100*time.Millisecond).Should(Equal("v2/Succeeded"))
	})

	// Dependency: HealthCheck Pending -> Rollout (event): the Rollout says it waits (the clock does not stop).
	It("HealthCheck Pending pauses the bake and the Rollout says so", func() {
		perCheck(time.Hour, false)
		settle()
		writeHC(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusHealthy, &now, &now, &now
		})
		Eventually(func() string { return e.bakeState(ctx) }, wakeEventBound, 100*time.Millisecond).Should(Equal("v2/InProgress"))
		time.Sleep(1500 * time.Millisecond) // the bake is running; the next poll of the Rollout is about 8 s away
		writeHC(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusPending, &now, &now
		})
		Eventually(func() string {
			m := e.get(ctx).Status.History[0].BakeStatusMessage
			if m == nil {
				return ""
			}
			return *m
		}, wakeEventBound, 100*time.Millisecond).Should(HavePrefix("Waiting for health check"))
	})

	// Dependency: the end of a bake with no event. INTERVAL-DRIVEN by design: the
	// check wrote one Healthy reading and nothing after it; the Rollout requeues at the
	// check's bake end (Remaining) and completes then, to the second.
	It("a bake ends at the check's bake end with no HealthCheck event after the first reading", func() {
		const length = 5 * time.Second
		perCheck(length, false)
		settle()
		var wrote time.Time
		writeHC(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			wrote = now.Time
			st.Status, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusHealthy, &now, &now, &now
		})
		Eventually(func() string { return e.bakeState(ctx) }, wakeEventBound, 100*time.Millisecond).Should(Equal("v2/InProgress"))
		Eventually(func() string { return e.bakeState(ctx) }, length+wakeEventBound, 100*time.Millisecond).Should(Equal("v2/Succeeded"))
		end := e.get(ctx).Status.History[0].BakeEndTime.Time
		Expect(end.Sub(wrote)).To(BeNumerically(">=", length-time.Second), "not before the bake length")
		Expect(end.Sub(wrote)).To(BeNumerically("<=", length+2*time.Second), "at the bake end, not at the next 10 s poll")
	})

	// Dependency: retry annotation -> Rollout (event: the annotation is on the Rollout).
	It("the retry annotation starts a new attempt of a failed Rollout", func() {
		perCheck(time.Minute, false)
		settle()
		writeHC(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.LastErrorTime, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusUnhealthy, &now, &now, &now
		})
		Eventually(func() string { return e.bakeState(ctx) }, wakeEventBound, 100*time.Millisecond).Should(Equal("v2/Failed"))
		time.Sleep(1500 * time.Millisecond)
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			ro := e.get(ctx)
			if ro.Annotations == nil {
				ro.Annotations = map[string]string{}
			}
			ro.Annotations[rolloutv1alpha1.RetryAnnotation] = "now"
			return k8sClient.Update(ctx, ro)
		})).To(Succeed())
		Eventually(func() int64 { return e.get(ctx).Status.History[0].Attempt }, wakeEventBound, 100*time.Millisecond).Should(BeEquivalentTo(2))
	})

	// A deploy and a retry reset the selected checks (the generic reconciler, on the Rollout's attempt
	// change); the provider's next verdict is fresh for the Rollout by the entry, whatever clock wrote it.
	// Real manager, no manual Reconcile anywhere.
	It("a retry resets the selected checks within seconds and the Rollout takes the provider's next reading as fresh", func() {
		perCheck(time.Minute, false)
		hcOf := func() *rolloutv1alpha1.HealthCheck {
			hc := &rolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
			return hc
		}
		pairNow := func() rolloutv1alpha1.ObservedRollout {
			h := e.get(ctx).Status.History[0]
			return rolloutv1alpha1.ObservedRollout{Namespace: e.ns, Name: "app", DeploymentID: *h.ID, Attempt: h.Attempt}
		}
		By("the deploy: the check is reset for (id, 1)")
		Eventually(func() bool {
			en, ok := bake.EntryOf(hcOf().Status, e.ns, "app")
			return ok && en == pairNow()
		}, wakeEventBound, 100*time.Millisecond).Should(BeTrue())
		Expect(bake.IsReset(hcOf().Status)).To(BeTrue(), "nobody has written a verdict yet")
		settle()
		By("the provider (the test) writes its verdict with a clock an hour behind: fresh by the entry")
		writeHC(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			old := metav1.NewTime(now.Add(-time.Hour))
			msg := "verdict"
			st.Status, st.Message, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusHealthy, &msg, &now, &old, &old
		})
		Eventually(func() string { return e.bakeState(ctx) }, wakeEventBound, 100*time.Millisecond).Should(Equal("v2/InProgress"))

		By("a failure and a retry: attempt 2 of the same deployment, the check is reset again")
		writeHC(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.LastErrorTime, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusUnhealthy, &now, &now, &now
		})
		Eventually(func() string { return e.bakeState(ctx) }, wakeEventBound, 100*time.Millisecond).Should(Equal("v2/Failed"))
		time.Sleep(1500 * time.Millisecond)
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			ro := e.get(ctx)
			if ro.Annotations == nil {
				ro.Annotations = map[string]string{}
			}
			ro.Annotations[rolloutv1alpha1.RetryAnnotation] = "now"
			return k8sClient.Update(ctx, ro)
		})).To(Succeed())
		Eventually(func() int64 { return e.get(ctx).Status.History[0].Attempt }, wakeEventBound, 100*time.Millisecond).Should(BeEquivalentTo(2))
		Eventually(func() bool {
			en, ok := bake.EntryOf(hcOf().Status, e.ns, "app")
			return ok && en == pairNow() && en.Attempt == 2
		}, wakeEventBound, 100*time.Millisecond).Should(BeTrue())
		Expect(bake.IsReset(hcOf().Status)).To(BeTrue())
		Expect(e.bakeState(ctx)).NotTo(Equal("v2/Failed"), "the old error and the old verdict are not the retry's")
	})

	// Dependency: the release guard (the Rollout's own Flux Kustomization applying the
	// release) -> Rollout. INTERVAL-DRIVEN by design: the Rollout controller watches no
	// Kustomization, so a bake that is complete but whose release is not out yet is
	// looked at again every pendingBakePoll (10 s).
	It("a Kustomization applying the release completes a finished bake within pendingBakePoll", func() {
		perCheck(0, false)
		ks := &kustomizev1.Kustomization{
			ObjectMeta: metav1.ObjectMeta{Name: "app-ks", Namespace: e.ns,
				Annotations: map[string]string{"rollout.kuberik.com/substitute.IMAGE_TAG.from": "app"}},
			Spec: kustomizev1.KustomizationSpec{Path: "./", SourceRef: kustomizev1.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: "src"}},
		}
		Expect(k8sClient.Create(ctx, ks)).To(Succeed())
		src := &unstructured.Unstructured{}
		src.SetGroupVersionKind(schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "OCIRepository"})
		src.SetNamespace(e.ns)
		src.SetName("src")
		Expect(unstructured.SetNestedField(src.Object, "oci://example.com/app", "spec", "url")).To(Succeed())
		Expect(unstructured.SetNestedField(src.Object, "60s", "spec", "interval")).To(Succeed())
		Expect(k8sClient.Create(ctx, src)).To(Succeed())
		Expect(unstructured.SetNestedMap(src.Object, map[string]interface{}{
			"revision": "rev1", "digest": "sha256:0", "path": "p", "url": "http://example.com/p", "lastUpdateTime": metav1.Now().UTC().Format(time.RFC3339),
		}, "status", "artifact")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, src)).To(Succeed())
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: e.ns}}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())
		inv := &unstructured.Unstructured{}
		inv.SetAPIVersion("v1")
		inv.SetKind("ConfigMap")
		inv.SetNamespace(e.ns)
		inv.SetName("cm")
		setKs := func(applied string) {
			GinkgoHelper()
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks); err != nil {
					return err
				}
				ks.Status.LastAttemptedRevision, ks.Status.LastAppliedRevision = "rev1", applied
				ks.Status.ObservedGeneration = ks.Generation
				ks.Status.Inventory = inventoryOf(inv)
				ks.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded",
					Message: "applied", ObservedGeneration: ks.Generation, LastTransitionTime: metav1.Now()}}
				return k8sClient.Status().Update(ctx, ks)
			})).To(Succeed())
		}
		setKs("rev0")
		settle()
		writeHC(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.HealthySince, st.LastChangeTime, st.LastEvaluatedTime = rolloutv1alpha1.HealthStatusHealthy, &now, &now, &now
		})
		Eventually(func() string { return e.bakeState(ctx) }, wakeEventBound, 100*time.Millisecond).Should(Equal("v2/InProgress"),
			"the check is baked; the release is not out")
		Consistently(func() string { return e.bakeState(ctx) }, 2*time.Second, 200*time.Millisecond).Should(Equal("v2/InProgress"))

		setKs("rev1")
		wrote := time.Now()
		Eventually(func() string { return e.bakeState(ctx) }, pendingBakePoll+wakeEventBound, 100*time.Millisecond).Should(Equal("v2/Succeeded"))
		GinkgoWriter.Printf("Kustomization applied -> Rollout Succeeded after %v (pendingBakePoll %v)\n", time.Since(wrote), pendingBakePoll)
	})

	// Dependency: Kruise Rollout stall -> Kustomization check -> Rollout. The Kustomization check
	// (KustomizationHealthReconciler) watches HealthChecks and Kustomizations, not the
	// objects of the inventory: INTERVAL-DRIVEN, by the check's requeue interval (the
	// annotation healthcheck.kuberik.com/requeue-interval, at least 5 s, 30 s by default).
	// The Rollout then hears the check by event.
	It("a stalled Kruise Rollout turns the Kustomization check Unhealthy within its interval and fails the Rollout at once", func() {
		const interval = 5 * time.Second
		perCheck(time.Hour, true)
		ks := &kustomizev1.Kustomization{
			ObjectMeta: metav1.ObjectMeta{Name: "ks", Namespace: e.ns},
			Spec: kustomizev1.KustomizationSpec{Path: "./", Wait: false,
				SourceRef: kustomizev1.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: "src"}},
		}
		Expect(k8sClient.Create(ctx, ks)).To(Succeed())
		kruise := failedObj("rollouts.kruise.io/v1beta1", "Rollout", e.ns, "web", nil)
		Expect(k8sClient.Create(ctx, kruise)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: e.ns, Name: "web"}, kruise)).To(Succeed())
		kruise.Object["status"] = map[string]interface{}{"observedGeneration": kruise.GetGeneration(), "phase": "Progressing"}
		Expect(k8sClient.Status().Update(ctx, kruise)).To(Succeed())
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: e.ns, Name: "ks"}, ks)).To(Succeed())
		ks.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded",
			Message: "applied", ObservedGeneration: ks.Generation, LastTransitionTime: metav1.Now()}}
		ks.Status.ObservedGeneration = ks.Generation
		ks.Status.Inventory = inventoryOf(kruise)
		Expect(k8sClient.Status().Update(ctx, ks)).To(Succeed())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			hc := &rolloutv1alpha1.HealthCheck{}
			if err := k8sClient.Get(ctx, e.hcKey, hc); err != nil {
				return err
			}
			hc.Annotations = map[string]string{"healthcheck.kuberik.com/kustomization": "ks", "healthcheck.kuberik.com/requeue-interval": interval.String()}
			return k8sClient.Update(ctx, hc)
		})).To(Succeed())
		// The check reads the Kustomization: not Unhealthy while nothing is stalled.
		Eventually(func() string {
			hc := &rolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
			return string(hc.Status.Status)
		}, 10*time.Second, 100*time.Millisecond).ShouldNot(BeEmpty())
		hcStatus := func() rolloutv1alpha1.HealthStatus {
			hc := &rolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
			return hc.Status.Status
		}
		Expect(hcStatus()).NotTo(Equal(rolloutv1alpha1.HealthStatusUnhealthy))
		settle()

		// Kruise (here: the step gate) stalls the Kruise Rollout.
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: e.ns, Name: "web"}, kruise)).To(Succeed())
		kruise.Object["status"] = map[string]interface{}{"observedGeneration": kruise.GetGeneration(), "phase": "Progressing",
			"conditions": []interface{}{map[string]interface{}{
				"type": "Stalled", "status": "True", "reason": "BakeCheckFailed",
				"message":            "Health check " + e.ns + "/step-1 failed for canary rev-1 (attempt 1) (Unhealthy). Rollout is paused and requires manual intervention.",
				"lastTransitionTime": time.Now().UTC().Format(time.RFC3339)}}}
		Expect(k8sClient.Status().Update(ctx, kruise)).To(Succeed())
		stalledAt := time.Now()

		Eventually(hcStatus, interval+wakeEventBound, 100*time.Millisecond).Should(Equal(rolloutv1alpha1.HealthStatusUnhealthy),
			"the Kustomization check looks at the inventory every requeue interval")
		GinkgoWriter.Printf("Kruise stall -> Kustomization check Unhealthy after %v (interval %v)\n", time.Since(stalledAt), interval)
		turned := time.Now()
		Eventually(func() string { return e.bakeState(ctx) }, wakeEventBound, 100*time.Millisecond).Should(Equal("v2/Failed"),
			"the Rollout hears its check turn Unhealthy by event")
		GinkgoWriter.Printf("Kustomization check Unhealthy -> Rollout Failed after %v\n", time.Since(turned))
	})
})

// bakeState is "tag/bakeStatus" of the newest history entry.
func (e *arEnv) bakeState(ctx context.Context) string {
	ro := &rolloutv1alpha1.Rollout{}
	if err := k8sClient.Get(ctx, e.key, ro); err != nil || len(ro.Status.History) == 0 || ro.Status.History[0].BakeStatus == nil {
		return ""
	}
	return ro.Status.History[0].Version.Tag + "/" + *ro.Status.History[0].BakeStatus
}
