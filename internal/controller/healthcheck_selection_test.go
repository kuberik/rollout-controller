package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	k8sptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

// One definition of "selects" for the Rollout and the generic reconciler, and the reset's
// treatment of status.failuresDeferred.
var _ = Describe("which checks a Rollout selects, and what its reset touches", func() {
	ctx := context.Background()
	var (
		ns  string
		gen *HealthCheckReconciler
		key types.NamespacedName
	)
	lbl := map[string]string{"app": "sel"}

	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "sel-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		gen = &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: RealClock{}}
		key = types.NamespacedName{Namespace: ns, Name: "chk"}
		class := "dummy"
		hc := &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns, Labels: lbl}, Spec: rolloutv1alpha1.HealthCheckSpec{Class: &class}}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		msg := "all good"
		hc.Status.Status, hc.Status.Message = rolloutv1alpha1.HealthStatusHealthy, &msg
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
	})

	bakingRollout := func(name string, sel *rolloutv1alpha1.HealthCheckSelectorConfig) {
		GinkgoHelper()
		ro := &rolloutv1alpha1.Rollout{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: rolloutv1alpha1.RolloutSpec{ReleaseSourceRef: &rolloutv1alpha1.ReleaseSourceReference{Name: "feed"}, HealthCheckSelector: sel}}
		Expect(k8sClient.Create(ctx, ro)).To(Succeed())
		ro.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{{ID: k8sptr.To(int64(1)), Attempt: 1, Timestamp: metav1.Now(),
			Version: rolloutv1alpha1.VersionInfo{Tag: "v1"}, BakeStatus: k8sptr.To(rolloutv1alpha1.BakeStatusDeploying)}}
		Expect(k8sClient.Status().Update(ctx, ro)).To(Succeed())
	}
	get := func() *rolloutv1alpha1.HealthCheck {
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
		return hc
	}
	reconcileGen := func() {
		GinkgoHelper()
		_, err := gen.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
	}

	It("a baking Rollout that selects nothing neither resets the check nor records an entry: no selector, no label selector, a selector that does not parse", func() {
		bakingRollout("none", nil)
		bakingRollout("ns-only", &rolloutv1alpha1.HealthCheckSelectorConfig{NamespaceSelector: &metav1.LabelSelector{}})
		bakingRollout("broken", &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Bogus", Values: []string{"sel"}}}}})
		rv := get().ResourceVersion
		reconcileGen()
		hc := get()
		Expect(hc.ResourceVersion).To(Equal(rv), "nothing was written")
		Expect(hc.Status.ObservedRollouts).To(BeEmpty())
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))

		for _, name := range []string{"none", "ns-only", "broken"} {
			ro := &rolloutv1alpha1.Rollout{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, ro)).To(Succeed())
			selected, err := listSelectedHealthChecks(ctx, k8sClient, ns, ro)
			if name == "broken" {
				Expect(err).To(HaveOccurred(), "the Rollout reports a selector that does not parse")
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(selected).To(BeEmpty(), name)
			Expect(gen.isHealthCheckForRollout(get(), ro)).To(BeFalse(), name)
		}
	})

	It("a Rollout that selects the check agrees with the Rollout's own list", func() {
		bakingRollout("sel", &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: lbl}})
		ro := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "sel"}, ro)).To(Succeed())
		selected, err := listSelectedHealthChecks(ctx, k8sClient, ns, ro)
		Expect(err).NotTo(HaveOccurred())
		Expect(selected).To(HaveLen(1))
		Expect(gen.isHealthCheckForRollout(get(), ro)).To(BeTrue())
		reconcileGen()
		Expect(get().Status.ObservedRollouts).To(HaveLen(1))
	})

	It("the reset clears filledAt of an empty set and never writes it for a filled one: another Rollout's deadline does not move", func() {
		first := metav1.NewTime(time.Now().Add(-10 * time.Minute).Truncate(time.Second))
		old := metav1.NewTime(time.Now().Add(-time.Hour))
		set := func(count int32, filled *metav1.Time) {
			hc := get()
			hc.Status.Observed = &rolloutv1alpha1.HealthCheckObserved{Hash: "h", Count: count, Since: old, FilledAt: filled}
			Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		}
		spec := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}, Timeout: &metav1.Duration{Duration: 30 * time.Minute}}
		set(2, &first)
		bakingRollout("a", &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: lbl}})
		reconcileGen()
		ra := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "a"}, ra)).To(Succeed())
		cutoffA := ra.Status.History[0].Timestamp.Time.Add(-20 * time.Minute) // A's attempt began before the first fill
		now := time.Now()
		before := bake.Evaluate(get().Status, spec, cutoffA, nil, now)
		Expect(get().Status.Observed.FilledAt.Time).To(Equal(first.Time), "a filled set keeps its first fill")

		By("B is retried while A bakes: B's reset of the filled set writes no time")
		bakingRollout("b", &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: lbl}})
		reconcileGen()
		rb := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "b"}, rb)).To(Succeed())
		rb.Status.History[0].Attempt = 2
		Expect(k8sClient.Status().Update(ctx, rb)).To(Succeed())
		reconcileGen()
		Expect(get().Status.Observed.FilledAt.Time).To(Equal(first.Time))
		Expect(bake.Evaluate(get().Status, spec, cutoffA, nil, now)).To(Equal(before), "A's deadline did not move")

		By("a retry while the set is empty: the next fill is the first of the new attempt")
		set(0, &first)
		rb.Status.History[0].Attempt = 3
		Expect(k8sClient.Status().Update(ctx, rb)).To(Succeed())
		reconcileGen()
		Expect(get().Status.Observed.FilledAt).To(BeNil())
	})

	It("a Rollout is woken by a check only when it selects it (the same definition as the reset)", func() {
		sel := func(name string, cfg *rolloutv1alpha1.HealthCheckSelectorConfig) {
			GinkgoHelper()
			Expect(k8sClient.Create(ctx, &rolloutv1alpha1.Rollout{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec: rolloutv1alpha1.RolloutSpec{ReleaseSourceRef: &rolloutv1alpha1.ReleaseSourceReference{Name: "feed"},
					BakeTime: &metav1.Duration{Duration: time.Minute}, HealthCheckSelector: cfg}})).To(Succeed())
		}
		sel("selects", &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: lbl}})
		sel("no-selector", nil)
		sel("ns-only", &rolloutv1alpha1.HealthCheckSelectorConfig{NamespaceSelector: &metav1.LabelSelector{}})
		sel("other-label", &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "nope"}}})
		sel("broken", &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "app", Operator: "Bogus", Values: []string{"sel"}}}}})
		r := &RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		reqs := r.findRolloutsForHealthCheck(ctx, get())
		var got []string
		for _, q := range reqs {
			if q.Namespace == ns {
				got = append(got, q.Name)
			}
		}
		Expect(got).To(ConsistOf("selects"))
	})

	It("the reset clears failuresDeferred, and keeps the failures and the error time", func() {
		hc := get()
		old := metav1.NewTime(time.Now().Add(-time.Hour))
		hc.Status.FailuresDeferred, hc.Status.LastErrorTime = true, &old
		hc.Status.Failures = []rolloutv1alpha1.HealthCheckFailure{{Source: "x", Kind: rolloutv1alpha1.FailureKindAlert, FirstSeenTime: old}}
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		bakingRollout("sel", &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: lbl}})
		reconcileGen()
		got := get()
		Expect(got.Status.FailuresDeferred).To(BeFalse())
		Expect(got.Status.Failures).To(HaveLen(1))
		Expect(got.Status.LastErrorTime).NotTo(BeNil(), "the witness survives")
	})
})

// A change of what a Rollout selects reaches the reset through the manager's watches, with no manual Reconcile.
var _ = Describe("a change of what a Rollout selects wakes the reset", func() {
	ctx := context.Background()

	entries := func(e *arEnv) []rolloutv1alpha1.ObservedRollout {
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		return hc.Status.ObservedRollouts
	}
	setSelector := func(e *arEnv, sel *rolloutv1alpha1.HealthCheckSelectorConfig) {
		GinkgoHelper()
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			ro := e.get(ctx)
			ro.Spec.HealthCheckSelector = sel
			return k8sClient.Update(ctx, ro)
		})).To(Succeed())
	}
	baking := func(e *arEnv) {
		GinkgoHelper()
		Eventually(func() string { return e.bakeState(ctx) }, 10*time.Second, 100*time.Millisecond).Should(MatchRegexp("^v2/(Deploying|InProgress)$"))
	}

	It("matchLabels edited: a newly selected check is reset, an unselected one loses its entry", func() {
		e := newArEnv(ctx, arOpts{disabled: true})
		defer e.cleanup(ctx)
		setSelector(e, &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}})
		startWake(e, false)
		baking(e)
		Consistently(func() int { return len(entries(e)) }, 2*time.Second, 200*time.Millisecond).Should(BeZero(), "not selected, not reset")

		setSelector(e, &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "test-app"}}})
		Eventually(func() int { return len(entries(e)) }, 10*time.Second, 100*time.Millisecond).Should(Equal(1), "newly selected while baking: reset with its entry")

		setSelector(e, &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}})
		Eventually(func() int { return len(entries(e)) }, 10*time.Second, 100*time.Millisecond).Should(BeZero(), "no longer selected: entry removed")
	})

	It("namespaceSelector edited: the check is reset when the Rollout starts selecting its namespace", func() {
		e := newArEnv(ctx, arOpts{disabled: true})
		defer e.cleanup(ctx)
		sel := func(team string) *rolloutv1alpha1.HealthCheckSelectorConfig {
			return &rolloutv1alpha1.HealthCheckSelectorConfig{
				Selector:          &metav1.LabelSelector{MatchLabels: map[string]string{"app": "test-app"}},
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": team}},
			}
		}
		nsObj := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: e.ns}, nsObj)).To(Succeed())
		nsObj.Labels = map[string]string{"team": "blue"}
		Expect(k8sClient.Update(ctx, nsObj)).To(Succeed())
		setSelector(e, sel("red"))
		startWake(e, false)
		baking(e)
		Consistently(func() int { return len(entries(e)) }, 2*time.Second, 200*time.Millisecond).Should(BeZero())
		setSelector(e, sel("blue"))
		Eventually(func() int { return len(entries(e)) }, 10*time.Second, 100*time.Millisecond).Should(Equal(1))
	})

	It("a label change on the check's Namespace selects and unselects it", func() {
		e := newArEnv(ctx, arOpts{disabled: true})
		defer e.cleanup(ctx)
		setSelector(e, &rolloutv1alpha1.HealthCheckSelectorConfig{
			Selector:          &metav1.LabelSelector{MatchLabels: map[string]string{"app": "test-app"}},
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "blue"}},
		})
		startWake(e, false)
		baking(e)
		Consistently(func() int { return len(entries(e)) }, 2*time.Second, 200*time.Millisecond).Should(BeZero(), "the namespace has no team label")
		label := func(v map[string]string) {
			GinkgoHelper()
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				n := &corev1.Namespace{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: e.ns}, n); err != nil {
					return err
				}
				n.Labels = v
				return k8sClient.Update(ctx, n)
			})).To(Succeed())
		}
		label(map[string]string{"team": "blue"})
		Eventually(func() int { return len(entries(e)) }, 10*time.Second, 100*time.Millisecond).Should(Equal(1), "the Namespace now matches: reset")
		label(nil)
		Eventually(func() int { return len(entries(e)) }, 10*time.Second, 100*time.Millisecond).Should(BeZero(), "the Namespace stopped matching: entry removed")
	})
})
