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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/internal/releasecatalogue"
)

const day = 24 * time.Hour

// cdRel is one catalogue release with the clock fields the policy reads.
type cdRel struct {
	tag       string
	created   time.Time
	firstSeen time.Time
	pre       bool
	observed  bool
}

// cooldownSource is the OCIReleaseSource every cooldown test reads; it shares
// its name with the Rollout.
const cooldownSource = "kuberik"

// setCatalogue replaces the slice of the (ready) source with rels, in
// sequence order.
func setCatalogue(ctx context.Context, ns string, rels ...cdRel) {
	s := &releasecatalogue.ReleaseSlice{}
	key := types.NamespacedName{Namespace: ns, Name: cooldownSource + "-00000"}
	ExpectWithOffset(1, k8sClient.Get(ctx, key, s)).To(Succeed())
	s.Releases = nil
	for i, r := range rels {
		s.Releases = append(s.Releases, releasecatalogue.Release{
			Tag: r.tag, Sequence: int64(i + 1), Created: metav1.NewTime(r.created),
			CreatedObserved: r.observed, FirstSeen: metav1.NewTime(r.firstSeen), Preexisting: r.pre,
		})
	}
	ExpectWithOffset(1, k8sClient.Update(ctx, s)).To(Succeed())
}

// deleteSource removes the Rollout's OCIReleaseSource, so its catalogue
// cannot be read any more.
func deleteSource(ctx context.Context, ns, name string) {
	u := unstructuredKind(releasecatalogue.KindOCIReleaseSource)
	u.SetNamespace(ns)
	u.SetName(name)
	ExpectWithOffset(1, k8sClient.Delete(ctx, u)).To(Succeed())
}

var _ = Describe("CooldownPolicy", func() {
	ctx := context.Background()
	const rollout = "kuberik"

	var (
		ns         string
		clock      *FakeClock
		policyKey  types.NamespacedName
		rolloutRec *RolloutReconciler
		policyRec  *CooldownPolicyReconciler
	)

	rolloutKey := func() types.NamespacedName { return types.NamespacedName{Name: rollout, Namespace: ns} }

	// newRollout creates the Rollout, optionally with deployedTag in its history.
	newRollout := func(deployedTag string) {
		ro := approvalTestRollout(ctx, ns, rollout, map[string]string{"group": "upstream"})
		if deployedTag != "" {
			succeeded := rolloutv1alpha1.BakeStatusSucceeded
			ro.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{{
				Version: rolloutv1alpha1.VersionInfo{Tag: deployedTag}, Timestamp: metav1.Now(), BakeStatus: &succeeded,
			}}
			Expect(k8sClient.Status().Update(ctx, ro)).To(Succeed())
		}
	}
	newPolicy := func(minAge time.Duration) {
		Expect(k8sClient.Create(ctx, &rolloutv1alpha1.CooldownPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "upstream-week", Namespace: ns},
			Spec: rolloutv1alpha1.CooldownPolicySpec{
				RolloutSelector: metav1.LabelSelector{MatchLabels: map[string]string{"group": "upstream"}},
				MinAge:          metav1.Duration{Duration: minAge},
			},
		})).To(Succeed())
	}
	reconcilePolicy := func() reconcile.Result {
		res, err := policyRec.Reconcile(ctx, reconcile.Request{NamespacedName: policyKey})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	reconcileRollout := func() *rolloutv1alpha1.Rollout {
		_, err := rolloutRec.Reconcile(ctx, reconcile.Request{NamespacedName: rolloutKey()})
		Expect(err).NotTo(HaveOccurred())
		ro := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, rolloutKey(), ro)).To(Succeed())
		return ro
	}
	gates := func(policy string) []rolloutv1alpha1.RolloutGate {
		list := &rolloutv1alpha1.RolloutGateList{}
		Expect(k8sClient.List(ctx, list, client.InNamespace(ns), client.MatchingLabels{
			LabelCooldownPolicyName: policy, LabelRolloutName: rollout,
		})).To(Succeed())
		return list.Items
	}
	gate := func() rolloutv1alpha1.RolloutGate {
		g := gates("upstream-week")
		ExpectWithOffset(1, g).To(HaveLen(1))
		return g[0]
	}
	gateDesc := func() string { return gate().Annotations["gate.kuberik.com/description"] }
	allowed := func() []string {
		g := gate()
		ExpectWithOffset(1, g.Spec.AllowedVersions).NotTo(BeNil())
		return *g.Spec.AllowedVersions
	}
	deployed := func(ro *rolloutv1alpha1.Rollout) string { return ro.Status.History[0].Version.Tag }
	gatesCondition := func(ro *rolloutv1alpha1.Rollout) *metav1.Condition {
		return meta.FindStatusCondition(ro.Status.Conditions, rolloutv1alpha1.RolloutGatesPassing)
	}

	BeforeEach(func() {
		ns = approvalTestNamespace(ctx, nil)
		clock = NewFakeClock()
		policyKey = types.NamespacedName{Name: "upstream-week", Namespace: ns}
		rolloutRec = &RolloutReconciler{CatalogueAvailable: true, Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
		policyRec = &CooldownPolicyReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
		policyRec.CatalogueAvailable = true
		newTestFeed(ns, rollout).Publish("0.9.0")
	})
	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	})

	It("writes the gate by design: name, labels, owner, no appliesTo", func() {
		newRollout("0.9.0")
		newPolicy(7 * day)
		reconcilePolicy()
		g := gate()
		Expect(g.Name).To(Equal(cooldownGateName(cooldownPolicyKind, ns, "upstream-week", rollout)))
		Expect(g.Name).To(MatchRegexp(`^cooldown-upstream-week-kuberik-[0-9a-f]{5}$`))
		Expect(g.Labels).To(HaveKeyWithValue(LabelCooldownPolicyKind, "CooldownPolicy"))
		Expect(g.Labels).To(HaveKeyWithValue(LabelCooldownPolicyNamespace, ns))
		Expect(g.Labels).NotTo(HaveKey(rolloutv1alpha1.GateControllerLabel))
		Expect(g.Annotations).To(HaveKeyWithValue("gate.kuberik.com/pretty-name", "Cooldown"))
		Expect(g.OwnerReferences).To(HaveLen(1))
		Expect(*g.OwnerReferences[0].Controller).To(BeTrue())
		Expect(*g.Spec.Passing).To(BeTrue())
		Expect(g.Spec.AppliesTo).To(Equal([]rolloutv1alpha1.GateDirection{rolloutv1alpha1.GateDirectionDeploy}), "Deploy only: appliesTo is left unset and the API defaults it")
		Expect(g.Spec.AllowedVersions).NotTo(BeNil())

		rv := g.ResourceVersion
		reconcilePolicy()
		Expect(gate().ResourceVersion).To(Equal(rv), "an unchanged reconcile writes nothing")
	})

	It("says what the gate does while nothing is held: the policy's description, else a static sentence", func() {
		newRollout("0.9.0")
		t0 := clock.Now()
		setCatalogue(ctx, ns, cdRel{tag: "0.9.0", created: t0.Add(-30 * day), firstSeen: t0.Add(-30 * day), pre: true})
		newPolicy(7 * day)
		reconcilePolicy()
		Expect(gateDesc()).To(Equal("Holds new releases until they are 7 days old."))

		p := &rolloutv1alpha1.CooldownPolicy{}
		Expect(k8sClient.Get(ctx, policyKey, p)).To(Succeed())
		p.Annotations = map[string]string{"gate.kuberik.com/description": "Upstream releases wait a week"}
		Expect(k8sClient.Update(ctx, p)).To(Succeed())
		reconcilePolicy()
		Expect(gateDesc()).To(Equal("Upstream releases wait a week"))
		Expect(gate().Annotations).To(HaveKeyWithValue("gate.kuberik.com/pretty-name", "Cooldown"))
	})

	It("follows the §6.1 timeline: newest allowed wins, requeue at the earliest opening", func() {
		newRollout("0.9.0")
		t0 := clock.Now()
		rel := func(tag string, created time.Time, pre bool) cdRel {
			return cdRel{tag: tag, created: created, firstSeen: created, pre: pre}
		}
		r090 := rel("0.9.0", t0.Add(-30*day), true)
		// preexisting: age counts from created, 19h before the first reconcile.
		r0100 := rel("0.10.0", t0.Add(-19*time.Hour), true)
		setCatalogue(ctx, ns, r090, r0100)
		newPolicy(7 * day)
		res := reconcilePolicy()

		Expect(allowed()).To(BeEmpty())
		Expect(allowed()).NotTo(BeNil())
		opens := r0100.created.Add(7 * day)
		Expect(gateDesc()).To(Equal("0.10.0 is 19 hours old; cooldown needs 7 days (opens " + opens.UTC().Format("Jan 2 15:04 UTC") + ")"))
		Expect(res.RequeueAfter).To(BeNumerically("~", opens.Sub(t0), 2*time.Second))

		ro := reconcileRollout()
		Expect(deployed(ro)).To(Equal("0.9.0"))
		Expect(gatesCondition(ro).Reason).To(Equal("NoAllowedVersions"))

		By("0.10.0 opens")
		clock.Add(6*day + 5*time.Hour)
		reconcilePolicy()
		Expect(allowed()).To(Equal([]string{"0.10.0"}))
		Expect(gateDesc()).To(Equal("Holds new releases until they are 7 days old."))
		Expect(deployed(reconcileRollout())).To(Equal("0.10.0"))

		By("0.10.1 and 0.10.2 arrive; both are held, the earliest opening is 0.10.1")
		t1 := clock.Now()
		r0101 := rel("0.10.1", t1, false)
		clock.Add(2 * day)
		t2 := clock.Now()
		r0102 := rel("0.10.2", t2, false)
		setCatalogue(ctx, ns, r090, r0100, r0101, r0102)
		res = reconcilePolicy()
		Expect(allowed()).To(BeEmpty())
		Expect(res.RequeueAfter).To(BeNumerically("~", t1.Add(7*day).Sub(clock.Now()), 2*time.Second))
		Expect(gateDesc()).To(Equal("0.10.2 is less than a minute old; cooldown needs 7 days (opens " + t2.Add(7*day).UTC().Format("Jan 2 15:04 UTC") + ")"))

		By("0.10.1 opens: it deploys although 0.10.2 is newer")
		clock.Add(5 * day)
		res = reconcilePolicy()
		Expect(allowed()).To(Equal([]string{"0.10.1"}))
		Expect(res.RequeueAfter).To(BeNumerically("~", t2.Add(7*day).Sub(clock.Now()), 2*time.Second))
		Expect(gateDesc()).To(ContainSubstring("0.10.2 is 5 days old"))
		Expect(deployed(reconcileRollout())).To(Equal("0.10.1"))

		By("0.10.2 opens")
		clock.Add(2 * day)
		reconcilePolicy()
		Expect(allowed()).To(Equal([]string{"0.10.2"}))
		Expect(gateDesc()).To(Equal("Holds new releases until they are 7 days old."))
		Expect(deployed(reconcileRollout())).To(Equal("0.10.2"))

		By("up to date: nothing is held, the list is empty and the Rollout stays passing")
		reconcilePolicy()
		Expect(allowed()).To(BeEmpty())
		Expect(gatesCondition(reconcileRollout()).Status).To(Equal(metav1.ConditionTrue))
	})

	It("does not hold a first deploy", func() {
		old := clock.Now().Add(-30 * day)
		young := clock.Now().Add(-1 * time.Hour)
		setCatalogue(ctx, ns,
			cdRel{tag: "0.9.0", created: old, firstSeen: old, pre: true},
			cdRel{tag: "0.10.0", created: young, firstSeen: young, pre: true})
		newRollout("")
		newPolicy(7 * day)
		reconcilePolicy()
		Expect(allowed()).To(Equal([]string{"0.9.0"}), "no history: every old-enough release")

		By("the Rollout takes the newest old-enough release")
		Expect(deployed(reconcileRollout())).To(Equal("0.9.0"))
	})

	It("takes the newest release on a first deploy when nothing is old enough, or the gate is missing", func() {
		young := clock.Now().Add(-1 * time.Hour)
		setCatalogue(ctx, ns,
			cdRel{tag: "0.9.0", created: young, firstSeen: young, pre: true},
			cdRel{tag: "0.10.0", created: young, firstSeen: young, pre: true})
		newRollout("")
		newPolicy(7 * day)
		// The policy has not reconciled: no gate, and a first deploy is not held.
		Expect(deployed(reconcileRollout())).To(Equal("0.10.0"))
	})

	It("holds a Rollout with history with GatePending until the gate exists", func() {
		old := clock.Now().Add(-30 * day)
		setCatalogue(ctx, ns,
			cdRel{tag: "0.9.0", created: old, firstSeen: old, pre: true},
			cdRel{tag: "0.10.0", created: old, firstSeen: old, pre: true})
		newRollout("0.9.0")
		newPolicy(7 * day)

		ro := reconcileRollout()
		Expect(deployed(ro)).To(Equal("0.9.0"))
		c := gatesCondition(ro)
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("GatePending"))
		Expect(c.Message).To(Equal("Waiting for cooldown policy upstream-week to write its gate"))

		By("a manual deploy is never held")
		fresh := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, rolloutKey(), fresh)).To(Succeed())
		w := "0.10.0"
		fresh.Spec.WantedVersion = &w
		Expect(k8sClient.Update(ctx, fresh)).To(Succeed())
		Expect(deployed(reconcileRollout())).To(Equal("0.10.0"))
	})

	It("lets the gate write release GatePending, then deploys the old-enough release", func() {
		old := clock.Now().Add(-30 * day)
		setCatalogue(ctx, ns,
			cdRel{tag: "0.9.0", created: old, firstSeen: old, pre: true},
			cdRel{tag: "0.10.0", created: old, firstSeen: old, pre: true})
		newRollout("0.9.0")
		newPolicy(7 * day)
		Expect(gatesCondition(reconcileRollout()).Reason).To(Equal("GatePending"))
		reconcilePolicy()
		Expect(deployed(reconcileRollout())).To(Equal("0.10.0"))
	})

	It("skips only the cooldown gate with bypass-gates-only", func() {
		newRollout("0.9.0")
		young := clock.Now().Add(-1 * time.Hour)
		old := clock.Now().Add(-30 * day)
		setCatalogue(ctx, ns,
			cdRel{tag: "0.9.0", created: old, firstSeen: old, pre: true},
			cdRel{tag: "0.10.0", created: young, firstSeen: young})
		newPolicy(7 * day)
		reconcilePolicy()
		Expect(gatesCondition(reconcileRollout()).Reason).To(Equal("NoAllowedVersions"))

		ro := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, rolloutKey(), ro)).To(Succeed())
		ro.Annotations = map[string]string{
			annotationBypassGates:     "0.10.0",
			annotationBypassGatesOnly: gate().Name,
		}
		Expect(k8sClient.Update(ctx, ro)).To(Succeed())
		ro = reconcileRollout()
		Expect(deployed(ro)).To(Equal("0.10.0"))
		Expect(ro.Annotations).NotTo(HaveKey(annotationBypassGates))
	})

	It("never consults the gate for a rollback", func() {
		newRollout("0.9.0")
		newPolicy(7 * day)
		reconcilePolicy()
		ro := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, rolloutKey(), ro)).To(Succeed())
		rb, err := rolloutRec.rollbackGatesFor(ctx, ro)
		Expect(err).NotTo(HaveOccurred())
		Expect(rb).To(BeEmpty())
	})

	It("ignores a forged created on a release that is not preexisting", func() {
		newRollout("0.9.0")
		now := clock.Now()
		old := now.Add(-30 * day)
		forged := now.Add(-400 * day)
		setCatalogue(ctx, ns,
			cdRel{tag: "0.9.0", created: old, firstSeen: old, pre: true},
			cdRel{tag: "0.10.3", created: forged, firstSeen: now})
		newPolicy(7 * day)
		res := reconcilePolicy()
		Expect(allowed()).To(BeEmpty())
		Expect(res.RequeueAfter).To(BeNumerically("~", 7*day, 2*time.Second))

		By("the same dates on a preexisting release count from created")
		setCatalogue(ctx, ns,
			cdRel{tag: "0.9.0", created: old, firstSeen: old, pre: true},
			cdRel{tag: "0.10.3", created: forged, firstSeen: now, pre: true})
		reconcilePolicy()
		Expect(allowed()).To(Equal([]string{"0.10.3"}))
	})

	It("lets the strictest of two policies decide", func() {
		newRollout("0.9.0")
		now := clock.Now()
		old := now.Add(-30 * day)
		four := now.Add(-4 * day)
		setCatalogue(ctx, ns,
			cdRel{tag: "0.9.0", created: old, firstSeen: old, pre: true},
			cdRel{tag: "0.10.0", created: four, firstSeen: four, pre: true})
		newPolicy(7 * day)
		Expect(k8sClient.Create(ctx, &rolloutv1alpha1.CooldownPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "short", Namespace: ns},
			Spec: rolloutv1alpha1.CooldownPolicySpec{
				RolloutSelector: metav1.LabelSelector{MatchLabels: map[string]string{"group": "upstream"}},
				MinAge:          metav1.Duration{Duration: 3 * day},
			},
		})).To(Succeed())
		reconcilePolicy()
		_, err := policyRec.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "short", Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())

		Expect(gates("short")[0].Spec.AllowedVersions).To(Equal(&[]string{"0.10.0"}))
		Expect(allowed()).To(BeEmpty())
		ro := reconcileRollout()
		Expect(deployed(ro)).To(Equal("0.9.0"))
		Expect(gatesCondition(ro).Reason).To(Equal("NoAllowedVersions"))
	})

	It("deletes the gate when the policy no longer selects the Rollout, and when it is deleted", func() {
		newRollout("0.9.0")
		newPolicy(7 * day)
		reconcilePolicy()
		Expect(gates("upstream-week")).To(HaveLen(1))

		ro := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, rolloutKey(), ro)).To(Succeed())
		ro.Labels = map[string]string{"group": "other"}
		Expect(k8sClient.Update(ctx, ro)).To(Succeed())
		reconcilePolicy()
		Expect(gates("upstream-week")).To(BeEmpty())

		ro.Labels = map[string]string{"group": "upstream"}
		Expect(k8sClient.Update(ctx, ro)).To(Succeed())
		reconcilePolicy()
		Expect(gates("upstream-week")).To(HaveLen(1))
		Expect(gate().OwnerReferences[0].Kind).To(Equal("CooldownPolicy"),
			"the owner reference is what garbage-collects the gate with the policy")
	})

	It("writes the gate at once without a catalogue, keeps the last list when it goes away", func() {
		deleteSource(ctx, ns, rollout)
		newRollout("0.9.0")
		newPolicy(7 * day)
		reconcilePolicy()
		Expect(allowed()).To(BeEmpty())
		p := &rolloutv1alpha1.CooldownPolicy{}
		Expect(k8sClient.Get(ctx, policyKey, p)).To(Succeed())
		c := meta.FindStatusCondition(p.Status.Conditions, "Ready")
		Expect(c.Status).To(Equal(metav1.ConditionFalse))
		Expect(c.Reason).To(Equal("CatalogueUnavailable"))
	})

	It("keeps the last list when the catalogue becomes unavailable later", func() {
		newRollout("0.9.0")
		old := clock.Now().Add(-30 * day)
		setCatalogue(ctx, ns,
			cdRel{tag: "0.9.0", created: old, firstSeen: old, pre: true},
			cdRel{tag: "0.10.0", created: old, firstSeen: old, pre: true})
		newPolicy(7 * day)
		reconcilePolicy()
		Expect(allowed()).To(Equal([]string{"0.10.0"}))

		deleteSource(ctx, ns, rollout)
		reconcilePolicy()
		Expect(allowed()).To(Equal([]string{"0.10.0"}))
		p := &rolloutv1alpha1.CooldownPolicy{}
		Expect(k8sClient.Get(ctx, policyKey, p)).To(Succeed())
		Expect(meta.FindStatusCondition(p.Status.Conditions, "Ready").Reason).To(Equal("CatalogueUnavailable"))
	})

	It("rejects a minAge of zero", func() {
		err := k8sClient.Create(ctx, &rolloutv1alpha1.CooldownPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "zero", Namespace: ns},
			Spec:       rolloutv1alpha1.CooldownPolicySpec{MinAge: metav1.Duration{}},
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("minAge must be greater than zero"))
	})
})

var _ = Describe("ClusterCooldownPolicy", func() {
	ctx := context.Background()

	It("writes cluster-scoped gates in the namespaces its selector admits", func() {
		nsIn := approvalTestNamespace(ctx, map[string]string{"team": "platform"})
		nsOut := approvalTestNamespace(ctx, map[string]string{"team": "shop"})
		for _, n := range []string{nsIn, nsOut} {
			newTestFeed(n, "cilium").Publish("1.0.0")
			approvalTestRollout(ctx, n, "cilium", map[string]string{"group": "infra"})
		}
		p := &rolloutv1alpha1.ClusterCooldownPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "infra-week"},
			Spec: rolloutv1alpha1.ClusterCooldownPolicySpec{
				RolloutSelector:   metav1.LabelSelector{MatchLabels: map[string]string{"group": "infra"}},
				NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"team": "platform"}},
				MinAge:            metav1.Duration{Duration: 168 * time.Hour},
			},
		}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, p)).To(Succeed()) })

		clock := NewFakeClock()
		r := &ClusterCooldownPolicyReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
		r.CatalogueAvailable = true
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: "infra-week"}})
		Expect(err).NotTo(HaveOccurred())

		list := &rolloutv1alpha1.RolloutGateList{}
		Expect(k8sClient.List(ctx, list, client.MatchingLabels{LabelCooldownPolicyName: "infra-week"})).To(Succeed())
		var inNS []string
		for _, g := range list.Items {
			if g.Namespace == nsIn || g.Namespace == nsOut {
				inNS = append(inNS, g.Namespace)
				Expect(g.Name).To(HavePrefix("cluster-cooldown-infra-week-cilium-"))
				Expect(g.Labels).To(HaveKeyWithValue(LabelCooldownPolicyKind, "ClusterCooldownPolicy"))
				Expect(g.Labels).NotTo(HaveKey(LabelCooldownPolicyNamespace))
			}
		}
		Expect(inNS).To(Equal([]string{nsIn}))

		got := &rolloutv1alpha1.ClusterCooldownPolicy{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "infra-week"}, got)).To(Succeed())
		Expect(got.Status.Rollouts).To(ContainElement(nsIn + "/cilium"))
		Expect(got.Status.Rollouts).NotTo(ContainElement(nsOut + "/cilium"))
	})
})
