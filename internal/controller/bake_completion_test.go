/*
Copyright 2026.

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
	"testing"
	"time"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	k8sptr "k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// The Rollout decides from the checks' status alone.
var _ = Describe("stateless completion", func() {
	ctx := context.Background()
	var (
		ns    string
		clock *FakeClock
		rr    *RolloutReconciler
	)
	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bake-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		clock = NewFakeClock()
		rr = &RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
	})

	seed := func(name, label string, deployedAt time.Time) *rolloutv1alpha1.Rollout {
		ro := &rolloutv1alpha1.Rollout{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: rolloutv1alpha1.RolloutSpec{
				ReleaseSourceRef:    &rolloutv1alpha1.ReleaseSourceReference{Name: "src"},
				HealthCheckSelector: &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": label}}},
			},
		}
		Expect(k8sClient.Create(ctx, ro)).To(Succeed())
		ro.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{{
			ID: k8sptr.To[int64](1), Version: rolloutv1alpha1.VersionInfo{Tag: "1.0.0"},
			Timestamp: metav1.NewTime(deployedAt), BakeStatus: k8sptr.To(rolloutv1alpha1.BakeStatusDeploying),
		}}
		Expect(k8sClient.Status().Update(ctx, ro)).To(Succeed())
		return ro
	}
	step := func(ro *rolloutv1alpha1.Rollout) string {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ro), ro)).To(Succeed())
		_, err := rr.handleBakeTime(ctx, ns, ro)
		Expect(err).NotTo(HaveOccurred())
		return k8sptr.Deref(ro.Status.History[0].BakeStatus, "")
	}

	It("a failure one Rollout is about to read survives the deploy of another that shares the check", func() {
		t0 := clock.Now()
		a := seed("a", "shared", t0)                  // deployed first
		b := seed("b", "shared", t0.Add(time.Minute)) // deployed after the error below
		hc := &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: ns, Labels: map[string]string{"app": "shared"}}}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		hc.Status.Status = rolloutv1alpha1.HealthStatusUnhealthy
		hc.Status.LastErrorTime = &metav1.Time{Time: t0.Add(30 * time.Second)}
		hc.Status.LastChangeTime = &metav1.Time{Time: t0.Add(30 * time.Second)}
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		clock.Add(2 * time.Minute)

		// Nothing erased the error when B deployed: A, whose attempt began before it, fails.
		Expect(step(a)).To(Equal(rolloutv1alpha1.BakeStatusFailed))
		// B began after it: the error is an earlier attempt's.
		Expect(step(b)).NotTo(Equal(rolloutv1alpha1.BakeStatusFailed))
	})

	It("the same check bakes for two Rollouts from their own cutoffs", func() {
		t0 := clock.Now()
		a := seed("a", "shared", t0)
		b := seed("b", "shared", t0.Add(4*time.Minute))
		hc := &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: ns, Labels: map[string]string{"app": "shared"}},
			Spec:       rolloutv1alpha1.HealthCheckSpec{Bake: &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}}},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		since := t0.Add(time.Minute)
		hc.Status.Status = rolloutv1alpha1.HealthStatusHealthy
		hc.Status.HealthySince = &metav1.Time{Time: since}
		hc.Status.LastChangeTime = &metav1.Time{Time: since}
		clock.Add(7 * time.Minute)
		hc.Status.LastEvaluatedTime = &metav1.Time{Time: clock.Now()}
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())

		Expect(step(a)).To(Equal(rolloutv1alpha1.BakeStatusSucceeded), "healthy 6 minutes of the attempt")
		Expect(step(b)).To(Equal(rolloutv1alpha1.BakeStatusInProgress), "healthy only 3 minutes after its own cutoff")
	})

	It("holds the Rollout while the release is partly out, then completes", func() {
		ro := seed("shop", "pods", clock.Now())
		hc := &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "pods", Namespace: ns, Labels: map[string]string{"app": "pods"}}}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		clock.Add(time.Minute)
		hc.Status.Status = rolloutv1alpha1.HealthStatusHealthy
		hc.Status.HealthySince = &metav1.Time{Time: clock.Now()}
		hc.Status.LastChangeTime = &metav1.Time{Time: clock.Now()}
		hc.Status.LastEvaluatedTime = &metav1.Time{Time: clock.Now()}
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())

		// The Rollout's own write target: a Kustomization managing a Deployment that a
		// progressive controller holds at a partial rollout.
		replicas := int32(5)
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: ns},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "api"}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "api"}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, d)).To(Succeed())
		setDeployment := func(updated int32) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(d), d)).To(Succeed())
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 5, UpdatedReplicas: updated, ReadyReplicas: 5, AvailableReplicas: 5}
			d.Status.Conditions = []appsv1.DeploymentCondition{
				{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "x"},
				{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"},
			}
			Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
		}
		setDeployment(1)
		ks := &kustomizev1.Kustomization{
			ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: ns, Annotations: map[string]string{"rollout.kuberik.com/substitute.TAG.from": "shop"}},
			Spec: kustomizev1.KustomizationSpec{
				Interval: metav1.Duration{Duration: time.Minute}, Path: "./", Prune: true,
				SourceRef: kustomizev1.CrossNamespaceSourceReference{Kind: "GitRepository", Name: "src"},
			},
		}
		Expect(k8sClient.Create(ctx, ks)).To(Succeed())
		ks.Status.ObservedGeneration = ks.Generation
		ks.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded", ObservedGeneration: ks.Generation, LastTransitionTime: metav1.Now()}}
		ks.Status.Inventory = &kustomizev1.ResourceInventory{Entries: []kustomizev1.ResourceRef{{ID: ns + "_api_apps_Deployment", Version: "v1"}}}
		Expect(k8sClient.Status().Update(ctx, ks)).To(Succeed())

		clock.Add(time.Second)
		Expect(step(ro)).To(Equal(rolloutv1alpha1.BakeStatusInProgress), "the pods are baked but the release is only partly out")
		Expect(*ro.Status.History[0].BakeStatusMessage).To(ContainSubstring("fully out"))
		setDeployment(5)
		Expect(step(ro)).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
	})

	It("a Healthy check that is not evaluated after the cutoff is not baked", func() {
		ro := seed("shop", "pods", clock.Now())
		hc := &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "pods", Namespace: ns, Labels: map[string]string{"app": "pods"}},
			Spec:       rolloutv1alpha1.HealthCheckSpec{Bake: &rolloutv1alpha1.BakeSpec{}},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		hc.Status.Status = rolloutv1alpha1.HealthStatusHealthy
		hc.Status.HealthySince = &metav1.Time{Time: clock.Now().Add(-time.Hour)}
		hc.Status.LastEvaluatedTime = &metav1.Time{Time: clock.Now().Add(-time.Hour)}
		hc.Status.LastChangeTime = hc.Status.HealthySince
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		clock.Add(time.Minute)
		Expect(step(ro)).NotTo(Equal(rolloutv1alpha1.BakeStatusSucceeded))
		hc.Status.LastEvaluatedTime = &metav1.Time{Time: clock.Now()}
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		Expect(step(ro)).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
	})
})

// the scale is per history entry: only the deployed version's own patches
// scale the bake, and an earlier or later entry does not.
var _ = Describe("a patch bake at the Rollout level", func() {
	ctx := context.Background()
	It("is scaled by the deployed entry's patches, per history[0]", func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bake-patch-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns := n.Name
		clock := NewFakeClock()
		rr := &RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
		t0 := clock.Now()
		ro := &rolloutv1alpha1.Rollout{
			ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
			Spec: rolloutv1alpha1.RolloutSpec{
				ReleaseSourceRef:    &rolloutv1alpha1.ReleaseSourceReference{Name: "src"},
				HealthCheckSelector: &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "shop"}}},
				Patches:             &rolloutv1alpha1.PatchRollout{BakePercent: k8sptr.To[int32](25)},
			},
		}
		Expect(k8sClient.Create(ctx, ro)).To(Succeed())
		hc := &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "pods", Namespace: ns, Labels: map[string]string{"app": "shop"}},
			Spec:       rolloutv1alpha1.HealthCheckSpec{Bake: &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 10 * time.Minute}}},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		healthyFor := func(d time.Duration) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
			hc.Status.Status = rolloutv1alpha1.HealthStatusHealthy
			hc.Status.HealthySince = &metav1.Time{Time: t0.Add(time.Second)}
			hc.Status.LastChangeTime = hc.Status.HealthySince
			clock.Add(t0.Add(d).Sub(clock.Now()))
			hc.Status.LastEvaluatedTime = &metav1.Time{Time: clock.Now()}
			Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		}
		deploy := func(tag, patches string) {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ro), ro)).To(Succeed())
			entry := rolloutv1alpha1.DeploymentHistoryEntry{
				ID: k8sptr.To(int64(len(ro.Status.History) + 1)), Version: rolloutv1alpha1.VersionInfo{Tag: tag, Patches: patches},
				Timestamp: metav1.NewTime(t0), BakeStatus: k8sptr.To(rolloutv1alpha1.BakeStatusDeploying),
			}
			ro.Status.History = append([]rolloutv1alpha1.DeploymentHistoryEntry{entry}, ro.Status.History...)
			Expect(k8sClient.Status().Update(ctx, ro)).To(Succeed())
		}
		step := func() string {
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ro), ro)).To(Succeed())
			_, err := rr.handleBakeTime(ctx, ns, ro)
			Expect(err).NotTo(HaveOccurred())
			return k8sptr.Deref(ro.Status.History[0].BakeStatus, "")
		}

		By("a patch release over 1.0.0: 25% of 10m is 2m30s; 2m is not enough")
		deploy("1.0.1", "1.0.0")
		healthyFor(2 * time.Minute)
		Expect(step()).To(Equal(rolloutv1alpha1.BakeStatusInProgress))
		healthyFor(3 * time.Minute)
		Expect(step()).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))

		By("the next entry is not a patch: the earlier entry's patches do not scale it")
		deploy("1.1.0", "")
		Expect(ro.Status.History[1].Version.Patches).To(Equal("1.0.0"))
		t0 = clock.Now()
		ro.Status.History[0].Timestamp = metav1.NewTime(t0)
		Expect(k8sClient.Status().Update(ctx, ro)).To(Succeed())
		healthyFor(3 * time.Minute)
		Expect(step()).To(Equal(rolloutv1alpha1.BakeStatusInProgress), "3m of a full 10m bake")
		healthyFor(11 * time.Minute)
		Expect(step()).To(Equal(rolloutv1alpha1.BakeStatusSucceeded))
	})
})

var _ = Describe("providers keep the health history", func() {
	ctx := context.Background()
	var (
		ns    string
		clock *FakeClock
		kh    *KustomizationHealthReconciler
		hc    *rolloutv1alpha1.HealthCheck
	)
	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bake-prov-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		clock = NewFakeClock()
		kh = &KustomizationHealthReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
		hc = &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "hc", Namespace: ns}}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
	})
	write := func(s rolloutv1alpha1.HealthStatus, errAt *time.Time) *rolloutv1alpha1.HealthCheck {
		clock.Add(time.Minute)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		var et *metav1.Time
		if errAt != nil {
			et = &metav1.Time{Time: *errAt}
		}
		_, err := kh.updateHealthCheckStatus(ctx, hc, s, "m", et)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(hc), hc)).To(Succeed())
		return hc
	}

	It("writes healthySince on the first Healthy, leaves it over Pending, and clears it on Unhealthy", func() {
		got := write(rolloutv1alpha1.HealthStatusPending, nil)
		Expect(got.Status.HealthySince).To(BeNil())
		got = write(rolloutv1alpha1.HealthStatusHealthy, nil)
		since := got.Status.HealthySince.Time
		got = write(rolloutv1alpha1.HealthStatusPending, nil)
		Expect(got.Status.HealthySince.Time).To(Equal(since), "Pending does not clear healthySince")
		got = write(rolloutv1alpha1.HealthStatusHealthy, nil)
		Expect(got.Status.HealthySince.Time).To(Equal(since), "nor does Healthy again")
		errAt := clock.Now()
		got = write(rolloutv1alpha1.HealthStatusUnhealthy, &errAt)
		Expect(got.Status.HealthySince).To(BeNil())
		Expect(got.Status.LastErrorTime.Time).To(Equal(errAt), "the error time is the input's")
	})

	It("an Unhealthy verdict with no usable error time is stored Pending, invents no error time, and still ends the run of health", func() {
		got := write(rolloutv1alpha1.HealthStatusHealthy, nil)
		Expect(got.Status.HealthySince).NotTo(BeNil())
		got = write(rolloutv1alpha1.HealthStatusUnhealthy, nil)
		Expect(got.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		Expect(got.Status.LastErrorTime).To(BeNil())
		Expect(got.Status.HealthySince).To(BeNil(), "four minutes of this must not be counted as health")
		got = write(rolloutv1alpha1.HealthStatusHealthy, nil)
		Expect(got.Status.HealthySince).NotTo(BeNil())
	})

	It("lastErrorTime only moves forward, an older failing object cannot pull it back", func() {
		newer := clock.Now().Add(time.Hour)
		got := write(rolloutv1alpha1.HealthStatusUnhealthy, &newer)
		Expect(got.Status.LastErrorTime.Time).To(Equal(newer))
		older := newer.Add(-30 * time.Minute)
		got = write(rolloutv1alpha1.HealthStatusUnhealthy, &older)
		Expect(got.Status.LastErrorTime.Time).To(Equal(newer), "the witness stays at the newest error")
		later := newer.Add(time.Minute)
		got = write(rolloutv1alpha1.HealthStatusUnhealthy, &later)
		Expect(got.Status.LastErrorTime.Time).To(Equal(later))
	})
})

var _ = Describe("a Kustomization's source revision", func() {
	ctx := context.Background()
	It("is not applied until the Kustomization applied what its source offers", func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bake-src-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		oci := &sourcev1.OCIRepository{
			ObjectMeta: metav1.ObjectMeta{Name: "src", Namespace: n.Name},
			Spec: sourcev1.OCIRepositorySpec{URL: "oci://ghcr.io/x/y", Interval: &metav1.Duration{Duration: time.Minute},
				Reference: &sourcev1.OCIRepositoryRef{Tag: "2.0.0"}},
		}
		Expect(k8sClient.Create(ctx, oci)).To(Succeed())
		oci.Status.Artifact = &fluxmeta.Artifact{Path: "p", URL: "http://x/p", Revision: "2.0.0@sha256:bb", Digest: "sha256:aa", LastUpdateTime: metav1.Now()}
		Expect(k8sClient.Status().Update(ctx, oci)).To(Succeed())
		ks := &kustomizev1.Kustomization{Status: kustomizev1.KustomizationStatus{}}
		key := types.NamespacedName{Namespace: n.Name, Name: "src"}
		Expect(sourceRevisionNotApplied(ctx, k8sClient, ks, "OCIRepository", key)).To(ContainSubstring("attempted"))
		ks.Status.LastAttemptedRevision = "2.0.0@sha256:bb"
		Expect(sourceRevisionNotApplied(ctx, k8sClient, ks, "OCIRepository", key)).To(ContainSubstring("applied"))
		ks.Status.LastAppliedRevision = "2.0.0@sha256:bb"
		Expect(sourceRevisionNotApplied(ctx, k8sClient, ks, "OCIRepository", key)).To(BeEmpty())
		By("a source that cannot be read says nothing")
		Expect(sourceRevisionNotApplied(ctx, k8sClient, ks, "OCIRepository", types.NamespacedName{Namespace: n.Name, Name: "gone"})).To(BeEmpty())
	})
})

// What a failed bake reports, and which failure wins.
var _ = Describe("failure records and precedence", func() {
	ctx := context.Background()
	var (
		ns    string
		clock *FakeClock
		rr    *RolloutReconciler
		ro    *rolloutv1alpha1.Rollout
		t0    time.Time
	)
	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bake-rec-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		clock = NewFakeClock()
		rr = &RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
		t0 = clock.Now()
		ro = &rolloutv1alpha1.Rollout{
			ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
			Spec: rolloutv1alpha1.RolloutSpec{
				ReleaseSourceRef:    &rolloutv1alpha1.ReleaseSourceReference{Name: "src"},
				HealthCheckSelector: &rolloutv1alpha1.HealthCheckSelectorConfig{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "shop"}}},
			},
		}
		Expect(k8sClient.Create(ctx, ro)).To(Succeed())
		ro.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{{
			ID: k8sptr.To[int64](1), Version: rolloutv1alpha1.VersionInfo{Tag: "1.0.0"},
			Timestamp: metav1.NewTime(t0), BakeStatus: k8sptr.To(rolloutv1alpha1.BakeStatusDeploying),
		}}
		Expect(k8sClient.Status().Update(ctx, ro)).To(Succeed())
	})
	mk := func(name string, bake *rolloutv1alpha1.BakeSpec, st rolloutv1alpha1.HealthCheckStatus) {
		hc := &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": "shop"}},
			Spec: rolloutv1alpha1.HealthCheckSpec{Bake: bake}}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		hc.Status = st
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
	}
	tm := func(d time.Duration) *metav1.Time { return &metav1.Time{Time: t0.Add(d)} }
	step := func() *rolloutv1alpha1.DeploymentHistoryEntry {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ro), ro)).To(Succeed())
		_, err := rr.handleBakeTime(ctx, ns, ro)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ro), ro)).To(Succeed())
		return &ro.Status.History[0]
	}
	names := func(e *rolloutv1alpha1.DeploymentHistoryEntry) []string {
		out := make([]string, 0, len(e.FailedHealthChecks))
		for _, f := range e.FailedHealthChecks {
			out = append(out, f.Name)
		}
		return out
	}

	It("a TimedOut failure lists only the check that failed, not the fresh Healthy ones", func() {
		start := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: time.Minute}, Timeout: &metav1.Duration{Duration: 5 * time.Minute}}
		mk("a-stuck", start, rolloutv1alpha1.HealthCheckStatus{Status: rolloutv1alpha1.HealthStatusPending, LastChangeTime: tm(-time.Hour), LastEvaluatedTime: tm(time.Minute)})
		mk("y-fine", start, rolloutv1alpha1.HealthCheckStatus{Status: rolloutv1alpha1.HealthStatusHealthy, HealthySince: tm(-time.Hour), LastChangeTime: tm(-time.Hour), LastEvaluatedTime: tm(7 * time.Minute)})
		clock.Add(7 * time.Minute)
		e := step()
		Expect(k8sptr.Deref(e.BakeStatus, "")).To(Equal(rolloutv1alpha1.BakeStatusFailed))
		Expect(names(e)).To(Equal([]string{"a-stuck"}))
	})

	It("Unhealthy wins over TimedOut whatever the order of the checks", func() {
		start := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: time.Minute}, Timeout: &metav1.Duration{Duration: 5 * time.Minute}}
		mk("a-stuck", start, rolloutv1alpha1.HealthCheckStatus{Status: rolloutv1alpha1.HealthStatusPending, LastEvaluatedTime: tm(time.Minute)})
		mk("b-broken", start, rolloutv1alpha1.HealthCheckStatus{Status: rolloutv1alpha1.HealthStatusUnhealthy, LastErrorTime: tm(2 * time.Minute), LastChangeTime: tm(2 * time.Minute), LastEvaluatedTime: tm(3 * time.Minute)})
		clock.Add(7 * time.Minute)
		e := step()
		Expect(k8sptr.Deref(e.BakeStatus, "")).To(Equal(rolloutv1alpha1.BakeStatusFailed))
		Expect(*e.BakeStatusMessage).To(ContainSubstring("reported an error"))
		Expect(names(e)).To(Equal([]string{"b-broken"}))
	})
})

func TestDeferredFailureCheckIsStrict(t *testing.T) {
	cutoff := time.Now().Truncate(time.Second)
	hc := rolloutv1alpha1.HealthCheck{Status: rolloutv1alpha1.HealthCheckStatus{
		LastErrorTime: &metav1.Time{Time: cutoff}, FailuresDeferred: true}}
	if deferredFailureCheck([]rolloutv1alpha1.HealthCheck{hc}, cutoff) != nil {
		t.Fatal("an error exactly at the cutoff is not a failure")
	}
	hc.Status.LastErrorTime = &metav1.Time{Time: cutoff.Add(time.Second)}
	if deferredFailureCheck([]rolloutv1alpha1.HealthCheck{hc}, cutoff) == nil {
		t.Fatal("an error after the cutoff is")
	}
}

func TestMergeNewFailuresKeepsTheRecord(t *testing.T) {
	t0 := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	t1 := metav1.NewTime(t0.Add(time.Hour))
	rec := []rolloutv1alpha1.HealthCheckFailure{
		{Source: "A", Kind: rolloutv1alpha1.FailureKindNotReady, FirstSeenTime: t0},
		{Source: "B", Kind: rolloutv1alpha1.FailureKindNotReady, FirstSeenTime: t0},
	}
	got := mergeNewFailures(rec, []rolloutv1alpha1.HealthCheckFailure{{Source: "A", Kind: rolloutv1alpha1.FailureKindNotReady, FirstSeenTime: t1}})
	if len(got) != 2 {
		t.Fatalf("the earlier failure B must stay on record: %+v", got)
	}
	for _, f := range got {
		if f.Source == "A" && !f.FirstSeenTime.Equal(&t1) {
			t.Fatalf("A seen again after a pause starts over: %v", f.FirstSeenTime)
		}
		if f.Source == "B" && !f.FirstSeenTime.Equal(&t0) {
			t.Fatalf("B untouched: %v", f.FirstSeenTime)
		}
	}
}
