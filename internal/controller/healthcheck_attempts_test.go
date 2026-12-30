package controller

// A check is reset for each attempt of a Rollout that selects it, by the generic reconciler.
// Providers implement nothing.

import (
	"context"
	"time"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	k8sptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

// dummyProvider is the least a provider has to do: write its verdict when the object differs from it,
// keeping everything else it read (observedRollouts included, as a typed client does).
type dummyProvider struct {
	c       client.Client
	verdict rolloutv1alpha1.HealthStatus
	msg     string
}

func (d *dummyProvider) reconcile(ctx context.Context, key types.NamespacedName) {
	GinkgoHelper()
	hc := &rolloutv1alpha1.HealthCheck{}
	Expect(d.c.Get(ctx, key, hc)).To(Succeed())
	if hc.Status.Status == d.verdict && hc.Status.Message != nil && *hc.Status.Message == d.msg {
		return
	}
	now := metav1.Now()
	hc.Status.Status, hc.Status.Message, hc.Status.LastEvaluatedTime = d.verdict, &d.msg, &now
	Expect(d.c.Status().Update(ctx, hc)).To(Succeed())
}

var _ = Describe("the generic reconciler resets a check for each attempt; providers implement nothing", func() {
	ctx := context.Background()
	var (
		ns  string
		gen *HealthCheckReconciler
		key types.NamespacedName
		dp  *dummyProvider
	)
	lbl := map[string]string{"app": "attempts"}

	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "attempts-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		gen = &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: RealClock{}}
		key = types.NamespacedName{Namespace: ns, Name: "chk"}
		class := "dummy"
		hc := &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns, Labels: lbl}, Spec: rolloutv1alpha1.HealthCheckSpec{Class: &class}}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		old, msg := metav1.NewTime(time.Now().Add(-time.Hour)), "all good"
		hc.Status.Status, hc.Status.Message, hc.Status.LastEvaluatedTime, hc.Status.HealthySince, hc.Status.LastErrorTime = rolloutv1alpha1.HealthStatusHealthy, &msg, &old, &old, &old
		hc.Status.Failures = []rolloutv1alpha1.HealthCheckFailure{{Source: "x", Kind: rolloutv1alpha1.FailureKindAlert, FirstSeenTime: old}}
		hc.Status.Observed = &rolloutv1alpha1.HealthCheckObserved{Hash: "h", Count: 2, Since: old}
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		dp = &dummyProvider{c: k8sClient, verdict: rolloutv1alpha1.HealthStatusHealthy, msg: "verdict"}
	})

	rollout := func(name string, id, attempt int64, st string) *rolloutv1alpha1.Rollout {
		GinkgoHelper()
		ro := &rolloutv1alpha1.Rollout{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: rolloutv1alpha1.RolloutSpec{ReleaseSourceRef: &rolloutv1alpha1.ReleaseSourceReference{Name: "feed"},
				HealthCheckSelector: &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: lbl}}}}
		Expect(k8sClient.Create(ctx, ro)).To(Succeed())
		setTry(ctx, ro, id, attempt, st)
		return ro
	}
	get := func() *rolloutv1alpha1.HealthCheck {
		GinkgoHelper()
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
		return hc
	}
	reconcileGen := func() {
		GinkgoHelper()
		_, err := gen.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
	}
	entry := func(name string) (rolloutv1alpha1.ObservedRollout, bool) {
		return bake.EntryOf(get().Status, ns, name)
	}
	deploying := string(rolloutv1alpha1.BakeStatusDeploying)

	It("resets for a new deployment, in one write, and keeps the history", func() {
		rollout("a", 40, 1, deploying)
		before := get().Status
		reconcileGen()
		got := get()
		Expect(got.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		Expect(*got.Status.Message).To(Equal("Re-check for " + ns + "/a attempt 1"))
		e, ok := entry("a")
		Expect(ok).To(BeTrue())
		Expect(e).To(Equal(rolloutv1alpha1.ObservedRollout{Namespace: ns, Name: "a", DeploymentID: 40, Attempt: 1}))
		Expect(got.Status.HealthySince).To(Equal(before.HealthySince))
		Expect(got.Status.LastErrorTime).To(Equal(before.LastErrorTime))
		Expect(got.Status.LastEvaluatedTime).To(Equal(before.LastEvaluatedTime))
		Expect(got.Status.Failures).To(Equal(before.Failures))
		wantObserved := before.Observed.DeepCopy()
		wantObserved.FilledAt = got.Status.Observed.FilledAt // the reset re-bases the first fill on the new attempt
		Expect(got.Status.Observed).To(Equal(wantObserved))
		By("idempotent")
		rv := got.ResourceVersion
		reconcileGen()
		Expect(get().ResourceVersion).To(Equal(rv))
	})

	It("resets again for a retry (the same deployment, attempt 2), for an AutoRollback or force deploy (a new deployment, attempt 1), and a new deployment after a retried one starts at attempt 1", func() {
		ro := rollout("a", 40, 1, deploying)
		reconcileGen()
		dp.reconcile(ctx, key)
		Expect(get().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))

		setTry(ctx, ro, 40, 2, deploying) // a retry of 40
		reconcileGen()
		e, _ := entry("a")
		Expect(e).To(Equal(rolloutv1alpha1.ObservedRollout{Namespace: ns, Name: "a", DeploymentID: 40, Attempt: 2}))
		Expect(bake.IsReset(get().Status)).To(BeTrue())
		dp.reconcile(ctx, key)

		setTry(ctx, ro, 40, 3, deploying) // and another
		reconcileGen()
		dp.reconcile(ctx, key)

		setTry(ctx, ro, 41, 1, deploying) // an AutoRollback (or force) deploy: a new deployment, back at attempt 1
		reconcileGen()
		e, _ = entry("a")
		Expect(e).To(Equal(rolloutv1alpha1.ObservedRollout{Namespace: ns, Name: "a", DeploymentID: 41, Attempt: 1}), "attempt 1 of deployment 41 is later than attempt 3 of 40")
		Expect(bake.IsReset(get().Status)).To(BeTrue())
		dp.reconcile(ctx, key)
		Expect((&bake.Reader{Namespace: ns, Name: "a", DeploymentID: 41, Attempt: 1}).Fresh(get().Status)).To(BeTrue())
		Expect((&bake.Reader{Namespace: ns, Name: "a", DeploymentID: 40, Attempt: 3}).Fresh(get().Status)).To(BeFalse(), "an older try never reads the newer entry as its own")
		setTry(ctx, ro, 41, 2, deploying) // retry of 41 is (41, 2)
		reconcileGen()
		e, _ = entry("a")
		Expect(e.DeploymentID).To(BeEquivalentTo(41))
		Expect(e.Attempt).To(BeEquivalentTo(2))
	})

	// An entry is only ever written together with a reset, so "entry == pair" means a provider wrote this
	// status after a reset for that pair. A Rollout that is not baking gets neither.
	It("a Rollout that is not baking gets no entry and causes no reset and no write", func() {
		rollout("a", 40, 1, string(rolloutv1alpha1.BakeStatusSucceeded))
		rv := get().ResourceVersion
		reconcileGen()
		got := get()
		Expect(got.ResourceVersion).To(Equal(rv), "not a single write")
		Expect(got.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		_, ok := entry("a")
		Expect(ok).To(BeFalse())
	})

	// The silent write recorded the pair of a Rollout that was not baking yet; when it started to bake at
	// the same pair, entry == pair held with no reset, and the gate counted a reading from before the step.
	It("a Rollout that starts baking at the pair it already had is reset then, and a finished one is never read by its entry", func() {
		ro := rollout("a", 40, 1, "")
		reconcileGen()
		_, ok := entry("a")
		Expect(ok).To(BeFalse(), "not baking yet: no entry")
		reader := &bake.Reader{Namespace: ns, Name: "a", DeploymentID: 40, Attempt: 1}
		Expect(reader.Fresh(get().Status)).To(BeFalse(), "the pre-step reading is not counted by an entry that was never reset for")
		setTry(ctx, ro, 40, 1, deploying)
		reconcileGen()
		Expect(bake.IsReset(get().Status)).To(BeTrue(), "baking at the same pair: the reset is written now, with the entry")
		dp.reconcile(ctx, key)
		Expect(reader.Fresh(get().Status)).To(BeTrue())
		setTry(ctx, ro, 40, 1, string(rolloutv1alpha1.BakeStatusSucceeded))
		reconcileGen()
		e, _ := entry("a")
		Expect(e.Attempt).To(BeEquivalentTo(1), "a finished Rollout keeps the entry it has")
	})

	It("upgrade: finished Rollouts and checks without the field cause zero resets and zero writes", func() {
		rollout("a", 40, 3, string(rolloutv1alpha1.BakeStatusSucceeded))
		rollout("b", 7, 1, string(rolloutv1alpha1.BakeStatusFailed))
		rv := get().ResourceVersion
		for i := 0; i < 3; i++ {
			reconcileGen()
		}
		got := get()
		Expect(got.ResourceVersion).To(Equal(rv))
		Expect(got.Status.ObservedRollouts).To(BeEmpty())
		Expect(got.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
	})

	// A check that a Rollout stops selecting (its labels change) keeps the Rollout's entry.
	It("an entry of a Rollout that stops selecting the check is removed, with no reset and the other entries untouched; selecting it again at the same pair while baking resets first", func() {
		rollout("a", 10, 1, deploying)
		rollout("b", 20, 1, deploying)
		reconcileGen()
		dp.reconcile(ctx, key)
		Expect(get().Status.ObservedRollouts).To(HaveLen(2))
		eb, _ := entry("b")
		hc := get()
		hc.Labels = map[string]string{"app": "other"} // the label that both Rollouts select is removed...
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		// ...and only B's selector still matches (B selects the new label too)
		bro := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b"}, bro)).To(Succeed())
		bro.Spec.HealthCheckSelector = &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}}
		Expect(k8sClient.Update(ctx, bro)).To(Succeed())
		reconcileGen()
		_, hasA := entry("a")
		Expect(hasA).To(BeFalse(), "A no longer selects the check: its entry is gone")
		eb2, _ := entry("b")
		Expect(eb2).To(Equal(eb), "B's entry is untouched")
		Expect(bake.IsReset(get().Status)).To(BeFalse(), "removing an entry resets nothing")
		Expect(get().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))

		By("A selects the check again at the same pair while baking: reset before any trust")
		hc = get()
		hc.Labels = lbl
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		reconcileGen()
		Expect(bake.IsReset(get().Status)).To(BeTrue())
		readerA := &bake.Reader{Namespace: ns, Name: "a", DeploymentID: 10, Attempt: 1}
		Expect(readerA.Fresh(get().Status)).To(BeFalse(), "the reset itself is not a reading")
		dp.reconcile(ctx, key)
		Expect(readerA.Fresh(get().Status)).To(BeTrue())
	})

	It("two Rollouts on one check, each with its own entry: B's attempt resets, A is neither failed nor restarted, only delayed until the provider answers", func() {
		a := rollout("a", 10, 1, deploying)
		reconcileGen()
		dp.reconcile(ctx, key)
		b := rollout("b", 20, 1, string(rolloutv1alpha1.BakeStatusSucceeded))
		reconcileGen()
		ea, _ := entry("a")
		_, hasB := entry("b")
		Expect(ea.DeploymentID).To(BeEquivalentTo(10))
		Expect(hasB).To(BeFalse(), "B is not baking: no entry, no reset")
		spec := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 10 * time.Minute}, Timeout: &metav1.Duration{Duration: 2 * time.Hour}}
		readerA := &bake.Reader{Namespace: ns, Name: "a", DeploymentID: 10, Attempt: 1}
		cutoff := time.Now().Add(-30 * time.Minute)
		Expect(bake.EvaluateFor(get().Status, spec, cutoff, readerA, nil, time.Now()).Baked).To(BeTrue())

		setTry(ctx, b, 21, 1, deploying) // B starts a deployment
		reconcileGen()
		during := bake.EvaluateFor(get().Status, spec, cutoff, readerA, nil, time.Now())
		Expect(during.Failed).To(BeFalse())
		Expect(during.Baked).To(BeFalse(), "A is delayed for the length of the blink")
		Expect(get().Status.HealthySince).NotTo(BeNil(), "and its clock is not restarted")
		ea, _ = entry("a")
		Expect(ea.DeploymentID).To(BeEquivalentTo(10), "A's entry is untouched")
		dp.reconcile(ctx, key)
		Expect(bake.EvaluateFor(get().Status, spec, cutoff, readerA, nil, time.Now()).Baked).To(BeTrue())
		_ = a
	})

	It("a stale view of a Rollout writes an older pair at most once: the reader of the newer pair is not fresh until the entry equals it, and the writes converge", func() {
		ro := rollout("a", 40, 2, deploying)
		reconcileGen()
		dp.reconcile(ctx, key)
		setTry(ctx, ro, 40, 3, deploying)
		reader := &bake.Reader{Namespace: ns, Name: "a", DeploymentID: 40, Attempt: 3}
		wc, werr := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(werr).NotTo(HaveOccurred())
		stale := true
		view := &HealthCheckReconciler{Client: interceptor.NewClient(wc, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				if rl, ok := list.(*rolloutv1alpha1.RolloutList); ok && stale {
					for i := range rl.Items {
						if rl.Items[i].Name == "a" && len(rl.Items[i].Status.History) > 0 {
							rl.Items[i].Status.History[0].Attempt = 1 // an older view than the entry
						}
					}
				}
				return nil
			},
		}), Scheme: k8sClient.Scheme(), Clock: RealClock{}}
		_, err := view.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		e, _ := entry("a")
		Expect(e.Attempt).To(BeEquivalentTo(1), "the stale view wrote its older pair, once")
		dp.reconcile(ctx, key)
		Expect(reader.Fresh(get().Status)).To(BeFalse(), "the reader of the newer pair does not trust it")
		By("the view catches up: one more reset, then nothing")
		stale = false
		rvs := map[string]bool{}
		writes := 0
		for i := 0; i < 5; i++ {
			note := func() {
				if rv := get().ResourceVersion; !rvs[rv] {
					rvs[rv] = true
					writes++
				}
			}
			_, err := view.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			note()
			dp.reconcile(ctx, key)
			note()
		}
		Expect(writes).To(Equal(2), "the reconciler's reset and the provider's verdict: no loop")
		Expect(reader.Fresh(get().Status)).To(BeTrue())
	})

	It("removes the entries of Rollouts that are gone, or no longer select the check", func() {
		a := rollout("a", 10, 1, deploying)
		rollout("b", 20, 1, deploying)
		reconcileGen()
		dp.reconcile(ctx, key)
		Expect(get().Status.ObservedRollouts).To(HaveLen(2))
		Expect(k8sClient.Delete(ctx, a)).To(Succeed())
		reconcileGen()
		Expect(get().Status.ObservedRollouts).To(HaveLen(1))
		Expect(get().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy), "a clean-up is no reset")
		b := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b"}, b)).To(Succeed())
		b.Spec.HealthCheckSelector = &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}}
		Expect(k8sClient.Update(ctx, b)).To(Succeed())
		reconcileGen()
		Expect(get().Status.ObservedRollouts).To(BeEmpty())
	})

	It("a Rollout deleted and created again under the same name restarts at (1, 1) and gets a reset", func() {
		a := rollout("a", 5, 3, deploying)
		reconcileGen()
		dp.reconcile(ctx, key)
		Expect(k8sClient.Delete(ctx, a)).To(Succeed())
		rollout("a", 1, 1, deploying)
		reconcileGen()
		e, _ := entry("a")
		Expect(e.DeploymentID).To(BeEquivalentTo(1))
		Expect(bake.IsReset(get().Status)).To(BeTrue())
		dp.reconcile(ctx, key)
		Expect((&bake.Reader{Namespace: ns, Name: "a", DeploymentID: 1, Attempt: 1}).Fresh(get().Status)).To(BeTrue())
	})

	It("a stale read of the check right after the reconciler's own write conflicts, reads again, sees the entry, and resets nothing", func() {
		rollout("a", 40, 1, deploying)
		stale := get() // before the reset
		reconcileGen()
		dp.reconcile(ctx, key)
		Expect(get().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		rv := get().ResourceVersion
		wc, werr := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(werr).NotTo(HaveOccurred())
		served, updates, conflicts := false, 0, 0
		view := &HealthCheckReconciler{Client: interceptor.NewClient(wc, interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if hc, ok := obj.(*rolloutv1alpha1.HealthCheck); ok && !served {
					served = true
					stale.DeepCopyInto(hc) // the cache has not seen the reconciler's write yet
					return nil
				}
				return c.Get(ctx, k, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				updates++
				err := c.SubResource(sub).Update(ctx, obj, opts...)
				if apierrors.IsConflict(err) {
					conflicts++
				}
				return err
			},
		}), Scheme: k8sClient.Scheme(), Clock: RealClock{}}
		_, err := view.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		Expect(served).To(BeTrue())
		Expect(updates).To(Equal(1))
		Expect(conflicts).To(Equal(1), "the stale write was refused by the resourceVersion")
		Expect(get().ResourceVersion).To(Equal(rv), "no second reset, nothing written")
		Expect(bake.IsReset(get().Status)).To(BeFalse())
		Expect((&bake.Reader{Namespace: ns, Name: "a", DeploymentID: 40, Attempt: 1}).Fresh(get().Status)).To(BeTrue())
	})

	It("an idle check writes nothing, and a new attempt writes twice: the reconciler's reset and the provider's verdict", func() {
		ro := rollout("a", 40, 1, deploying)
		reconcileGen()
		dp.reconcile(ctx, key)
		rvs := map[string]bool{get().ResourceVersion: true}
		writes := 0
		note := func() {
			if rv := get().ResourceVersion; !rvs[rv] {
				rvs[rv] = true
				writes++
			}
		}
		for i := 0; i < 8; i++ {
			reconcileGen()
			dp.reconcile(ctx, key)
			note()
		}
		Expect(writes).To(Equal(0))
		setTry(ctx, ro, 40, 2, deploying)
		reconcileGen()
		note()
		dp.reconcile(ctx, key)
		note()
		for i := 0; i < 4; i++ {
			reconcileGen()
			dp.reconcile(ctx, key)
			note()
		}
		Expect(writes).To(Equal(2))
	})
})

// setTry writes the Rollout's current try: history[0] with that id and attempt.
func setTry(ctx context.Context, ro *rolloutv1alpha1.Rollout, id, attempt int64, st string) {
	GinkgoHelper()
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ro), ro)).To(Succeed())
	e := rolloutv1alpha1.DeploymentHistoryEntry{ID: k8sptr.To(id), Attempt: attempt, Version: rolloutv1alpha1.VersionInfo{Tag: "v"}, Timestamp: metav1.Now(), BakeStatus: &st}
	if len(ro.Status.History) > 0 && ro.Status.History[0].ID != nil && *ro.Status.History[0].ID == id {
		ro.Status.History[0].Attempt, ro.Status.History[0].BakeStatus = attempt, &st
	} else {
		ro.Status.History = append([]rolloutv1alpha1.DeploymentHistoryEntry{e}, ro.Status.History...)
	}
	Expect(k8sClient.Status().Update(ctx, ro)).To(Succeed())
}

var _ = Describe("each real provider rewrites the reset by its normal path and keeps the entries", func() {
	ctx := context.Background()
	pair := func(ns, name string, id, attempt int64) rolloutv1alpha1.ObservedRollout {
		return rolloutv1alpha1.ObservedRollout{Namespace: ns, Name: name, DeploymentID: id, Attempt: attempt}
	}

	It("kstatus: Healthy again after the reset, the history and the entries untouched", func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "attempts-kst-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns := n.Name
		clock := &FakeClock{now: metav1.NewTime(time.Now().Truncate(time.Second))}
		prov := &KStatusHealthReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
		gen := &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
		lbl := map[string]string{"app": "attempts-kst"}
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: ns, Labels: lbl}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(clock.Now().Add(-time.Hour))}}
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		Expect(k8sClient.Create(ctx, &rolloutv1alpha1.ResourceHealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns},
			Spec: rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: lbl}}}})).To(Succeed())
		class := healthCheckClassKStatus
		hc := &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns, Labels: lbl},
			Spec: rolloutv1alpha1.HealthCheckSpec{Class: &class, SourceRef: &rolloutv1alpha1.HealthCheckSourceRef{APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: "chk"}}}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		key := client.ObjectKeyFromObject(hc)
		ro := &rolloutv1alpha1.Rollout{ObjectMeta: metav1.ObjectMeta{Name: "r", Namespace: ns}, Spec: rolloutv1alpha1.RolloutSpec{
			ReleaseSourceRef:    &rolloutv1alpha1.ReleaseSourceReference{Name: "feed"},
			HealthCheckSelector: &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: lbl}}}}
		Expect(k8sClient.Create(ctx, ro)).To(Succeed())
		setTry(ctx, ro, 1, 1, string(rolloutv1alpha1.BakeStatusSucceeded)) // not baking: no entry, no reset
		run := func(r reconcile.Reconciler) {
			GinkgoHelper()
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			clock.Add(30 * time.Second)
		}
		run(prov)
		run(gen)
		before := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key, before)).To(Succeed())
		Expect(before.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		Expect(before.Status.ObservedRollouts).To(BeEmpty(), "a finished Rollout: no entry, no reset")

		setTry(ctx, ro, 2, 1, string(rolloutv1alpha1.BakeStatusDeploying)) // a new deployment
		run(gen)
		got := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(bake.IsReset(got.Status)).To(BeTrue())
		run(prov) // the provider's normal pass: the object differs from its verdict
		Expect(k8sClient.Get(ctx, key, got)).To(Succeed())
		Expect(got.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		Expect(got.Status.ObservedRollouts).To(ConsistOf(pair(ns, "r", 2, 1)), "the provider's write kept the entries")
		Expect((&bake.Reader{Namespace: ns, Name: "r", DeploymentID: 2, Attempt: 1}).Fresh(got.Status)).To(BeTrue())
		Expect(got.Status.HealthySince).To(Equal(before.Status.HealthySince), "the history survived the reset")
	})

	It("Kustomization: rewrites the reset and keeps the entries; an attempt recorded while it reads is not answered with that older reading", func() {
		e := newArEnv(ctx, arOpts{disabled: true, hcAnnotations: map[string]string{"healthcheck.kuberik.com/kustomization": "app-ks"}})
		defer e.cleanup(ctx)
		ks := &kustomizev1.Kustomization{ObjectMeta: metav1.ObjectMeta{Name: "app-ks", Namespace: e.ns},
			Spec: kustomizev1.KustomizationSpec{Path: "./", SourceRef: kustomizev1.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: "src"}}}
		Expect(k8sClient.Create(ctx, ks)).To(Succeed())
		Expect(k8sClient.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: e.ns}})).To(Succeed())
		inv := &unstructured.Unstructured{}
		inv.SetAPIVersion("v1")
		inv.SetKind("ConfigMap")
		inv.SetNamespace(e.ns)
		inv.SetName("cm")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks)).To(Succeed())
		ks.Status.LastAppliedRevision, ks.Status.LastAttemptedRevision, ks.Status.ObservedGeneration = "r1", "r1", 1
		ks.Status.Inventory = inventoryOf(inv)
		ks.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded", Message: "ok", ObservedGeneration: 1, LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, ks)).To(Succeed())
		prov := &KustomizationHealthReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: e.clock}
		gen := &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: e.clock}
		run := func(r reconcile.Reconciler) error {
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: e.hcKey})
			return err
		}
		getHC := func() *rolloutv1alpha1.HealthCheck {
			hc := &rolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
			return hc
		}
		Expect(run(prov)).To(Succeed())
		hs := getHC().Status.HealthySince.DeepCopy()
		e.deployV2(ctx) // the env's Rollout selects the check and is now deploying
		cur := e.get(ctx).Status.History[0]
		mine := &bake.Reader{Namespace: e.ns, Name: "app", DeploymentID: *cur.ID, Attempt: cur.Attempt}
		Expect(run(gen)).To(Succeed())
		Expect(bake.IsReset(getHC().Status)).To(BeTrue())
		e.clock.Add(time.Second)
		Expect(run(prov)).To(Succeed())
		Expect(bake.IsReset(getHC().Status)).To(BeFalse())
		Expect(mine.Fresh(getHC().Status)).To(BeTrue())
		Expect(getHC().Status.ObservedRollouts).To(HaveLen(1), "the shared writer kept the entries")
		Expect(getHC().Status.HealthySince).To(Equal(hs))

		By("a retry (attempt 2) recorded between the provider's read and its write: the stale verdict is not written over the reset")
		r2 := e.get(ctx)
		r2.Status.History[0].Attempt = 2
		Expect(k8sClient.Status().Update(ctx, r2)).To(Succeed())
		wc, werr := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
		Expect(werr).NotTo(HaveOccurred())
		called := false
		racing := &KustomizationHealthReconciler{Client: interceptor.NewClient(wc, interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				called = true
				Expect(run(gen)).To(Succeed()) // the generic reconciler records attempt 2 after the provider read
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		}), Scheme: k8sClient.Scheme(), Clock: e.clock}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks)).To(Succeed())
		ks.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionFalse, Reason: "BuildFailed", Message: "boom", ObservedGeneration: 1, LastTransitionTime: metav1.Now()}}
		Expect(k8sClient.Status().Update(ctx, ks)).To(Succeed())
		e.clock.Add(time.Second)
		res, rerr := racing.Reconcile(ctx, reconcile.Request{NamespacedName: e.hcKey})
		Expect(rerr).NotTo(HaveOccurred())
		Expect(res.Requeue).To(BeTrue(), "the write conflicts and the reconcile starts over: the source is read and evaluated again")
		Expect(called).To(BeTrue())
		Expect(bake.IsReset(getHC().Status)).To(BeTrue(), "the reset stands")
		attempt2 := &bake.Reader{Namespace: e.ns, Name: "app", DeploymentID: *cur.ID, Attempt: 2}
		Expect(attempt2.Fresh(getHC().Status)).To(BeFalse())
		Expect(run(prov)).To(Succeed())
		Expect(getHC().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusUnhealthy))
		Expect(attempt2.Fresh(getHC().Status)).To(BeTrue())
	})
})

var _ = Describe("attempt counts the tries of one deployment", func() {
	ctx := context.Background()

	It("a deploy starts at attempt 1, a retry raises it, and an AutoRollback deploy after a retried deployment starts again at attempt 1", func() {
		e := newArEnv(ctx, arOpts{})
		defer e.cleanup(ctx)
		e.deployV2(ctx)
		Expect(e.get(ctx).Status.History[0].Attempt).To(BeEquivalentTo(1))
		ro := e.get(ctx)
		ro.Status.History[0].Attempt = 3 // v2 was retried twice
		Expect(k8sClient.Status().Update(ctx, ro)).To(Succeed())
		e.failHC(ctx, fail("RolloutTest app/smoke", rolloutv1alpha1.FailureKindTestFailed, ""))
		e.reconcile(ctx)
		h := e.get(ctx).Status.History
		Expect(h).To(HaveLen(3))
		Expect(h[0].DeployKind).To(Equal(rolloutv1alpha1.DeployKindAutoRollback))
		Expect(h[0].Attempt).To(BeEquivalentTo(1), "the rollback deploy is a new deployment: its first try")
		Expect(h[1].Attempt).To(BeEquivalentTo(3))
		Expect(*h[0].ID > *h[1].ID).To(BeTrue(), "and it is later than every try of the deployment before it (ordered by id first)")
	})
})

// Through the real manager: the label that selected the check is removed from the
// HealthCheck (as the PrometheusAlertCheck producer does when a label leaves the producer); no manual Reconcile.
var _ = Describe("a Rollout that stops selecting a check loses its entry by a watch", func() {
	ctx := context.Background()
	It("removes the entry within seconds of the label change, writing no reset", func() {
		e := newArEnv(ctx, arOpts{disabled: true})
		defer e.cleanup(ctx)
		startWake(e, false)
		Eventually(func() int {
			hc := &rolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
			return len(hc.Status.ObservedRollouts)
		}, 10*time.Second, 100*time.Millisecond).Should(Equal(1), "baking Rollout: entry written with its reset")
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Labels = nil
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		Eventually(func() int {
			Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
			return len(hc.Status.ObservedRollouts)
		}, 10*time.Second, 100*time.Millisecond).Should(Equal(0), "the entry of a Rollout that no longer selects the check is removed")
	})
})
