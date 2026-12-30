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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

var _ = Describe("kstatus provider", func() {
	ctx := context.Background()
	var ns string
	var clock *FakeClock
	var rec *KStatusHealthReconciler

	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "kstatus-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		clock = &FakeClock{now: metav1.NewTime(time.Now())}
		rec = &KStatusHealthReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
	})

	// check creates a ResourceHealthCheck with target and its kstatus HealthCheck.
	check := func(target rolloutv1alpha1.ResourceTarget) types.NamespacedName {
		rhc := &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns},
			Spec:       rolloutv1alpha1.ResourceHealthCheckSpec{Target: target},
		}
		Expect(k8sClient.Create(ctx, rhc)).To(Succeed())
		class := healthCheckClassKStatus
		hc := &rolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns},
			Spec: rolloutv1alpha1.HealthCheckSpec{Class: &class, SourceRef: &rolloutv1alpha1.HealthCheckSourceRef{
				APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: "chk"}},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		return client.ObjectKeyFromObject(hc)
	}
	eval := func(key types.NamespacedName) *rolloutv1alpha1.HealthCheck {
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		hc := &rolloutv1alpha1.HealthCheck{}
		ExpectWithOffset(1, k8sClient.Get(ctx, key, hc)).To(Succeed())
		clock.Add(30 * time.Second)
		return hc
	}

	deployment := func(name string, replicas, ready int32) {
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": name}},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
					Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
				},
			},
		}
		ExpectWithOffset(1, k8sClient.Create(ctx, d)).To(Succeed())
		d.Status = appsv1.DeploymentStatus{
			ObservedGeneration: d.Generation, Replicas: replicas, UpdatedReplicas: replicas,
			ReadyReplicas: ready, AvailableReplicas: ready,
		}
		avail := corev1.ConditionTrue
		if ready < replicas {
			avail = corev1.ConditionFalse
		}
		d.Status.Conditions = []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentAvailable, Status: avail, Reason: "x"},
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable"},
		}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, d)).To(Succeed())
	}

	// pod creates a pod with labels and a status. restarts < 0 means no crash loop.
	type podState struct {
		phase       corev1.PodPhase
		ready       bool
		restarts    int32
		crashLoop   bool
		unscheduled bool
	}
	pod := func(name string, labels map[string]string, st podState) {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}},
		}
		ExpectWithOffset(1, k8sClient.Create(ctx, p)).To(Succeed())
		p.Status.Phase = st.phase
		readyStatus := corev1.ConditionFalse
		if st.ready {
			readyStatus = corev1.ConditionTrue
		}
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: readyStatus}}
		if st.unscheduled {
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable"}}
		}
		if st.crashLoop {
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{
				Name: "c", RestartCount: st.restarts,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
				// The time of the failure comes from the container: when it last terminated.
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.Now()}},
			}}
		}
		ExpectWithOffset(1, k8sClient.Status().Update(ctx, p)).To(Succeed())
	}

	Describe("Deployment target", func() {
		It("is Healthy when all replicas are ready", func() {
			deployment("web", 2, 2)
			key := check(rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "Deployment", Name: "web"})
			hc := eval(key)
			Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
			Expect(hc.Status.LastEvaluatedTime).NotTo(BeNil())
		})
		It("is Pending while replicas roll", func() {
			deployment("web", 2, 1)
			key := check(rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "Deployment", Name: "web"})
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		})
	})

	Describe("empty selection", func() {
		It("is Pending, by name and by selector", func() {
			key := check(rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "Deployment", Name: "absent"})
			hc := eval(key)
			Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(*hc.Status.Message).To(ContainSubstring("selects no objects"))
		})
		It("is Pending for a selector matching nothing", func() {
			deployment("web", 1, 1)
			key := check(rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "Deployment",
				Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "other"}}})
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		})
	})

	Describe("Pod rules", func() {
		lbl := map[string]string{"app": "p"}
		target := rolloutv1alpha1.ResourceTarget{Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: lbl}}

		It("treats a crash loop below 3 restarts as starting", func() {
			pod("p1", lbl, podState{phase: corev1.PodRunning, crashLoop: true, restarts: 2})
			key := check(target)
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			hc := eval(key)
			Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(hc.Status.FailureSuspects).To(BeEmpty())
		})
		It("keeps one failed reading Pending and fails on the second", func() {
			pod("p1", lbl, podState{phase: corev1.PodRunning, crashLoop: true, restarts: 3})
			key := check(target)
			first := eval(key)
			Expect(first.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(first.Status.LastErrorTime).To(BeNil())
			Expect(first.Status.FailureSuspects).To(HaveLen(1))
			second := eval(key)
			Expect(second.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusUnhealthy))
			Expect(second.Status.LastErrorTime).NotTo(BeNil())
			Expect(second.Status.Failures).To(HaveLen(1))
			Expect(second.Status.Failures[0].Reason).To(Equal("ContainerCrashLooping"))
		})
		It("forgets a suspect that recovers before the second reading", func() {
			pod("p1", lbl, podState{phase: corev1.PodRunning, crashLoop: true, restarts: 3})
			key := check(target)
			Expect(eval(key).Status.FailureSuspects).To(HaveLen(1))
			p := &corev1.Pod{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "p1"}, p)).To(Succeed())
			p.Status.ContainerStatuses = nil
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
			hc := eval(key)
			Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
			Expect(hc.Status.FailureSuspects).To(BeEmpty())
		})
		It("keeps an unschedulable pod in progress", func() {
			pod("p1", lbl, podState{phase: corev1.PodPending, unscheduled: true})
			key := check(target)
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		})
		It("does not count an evicted pod", func() {
			pod("p1", lbl, podState{phase: corev1.PodFailed})
			pod("p2", lbl, podState{phase: corev1.PodRunning, ready: true})
			key := check(target)
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		})
		It("is Healthy when every pod is ready", func() {
			pod("p1", lbl, podState{phase: corev1.PodRunning, ready: true})
			Expect(eval(check(target)).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		})
	})

	Describe("failure confirmation", func() {
		lbl := map[string]string{"app": "q"}
		target := rolloutv1alpha1.ResourceTarget{Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: lbl}}

		It("does not confirm two readings taken back to back", func() {
			pod("p1", lbl, podState{phase: corev1.PodRunning, crashLoop: true, restarts: 3})
			key := check(target)
			rec.Clock = clock // eval advances the clock 30s; here it must not
			read := func() *rolloutv1alpha1.HealthCheck {
				_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				Expect(err).NotTo(HaveOccurred())
				hc := &rolloutv1alpha1.HealthCheck{}
				Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
				return hc
			}
			Expect(read().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			clock.Add(2 * time.Second)
			hc := read()
			Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(hc.Status.FailureSuspects).To(HaveLen(1))
			clock.Add(28 * time.Second) // the requeue interval has now passed since the first sighting
			Expect(read().Status.Status).To(Equal(rolloutv1alpha1.HealthStatusUnhealthy))
		})
		It("honours the check's requeue-interval annotation as the gap", func() {
			pod("p1", lbl, podState{phase: corev1.PodRunning, crashLoop: true, restarts: 3})
			key := check(target)
			hc := &rolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
			hc.Annotations = map[string]string{"healthcheck.kuberik.com/requeue-interval": "2m"}
			Expect(k8sClient.Update(ctx, hc)).To(Succeed())
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))   // +0s
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))   // +30s
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))   // +60s
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))   // +90s
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusUnhealthy)) // +120s
		})
	})

	Describe("lastEvaluatedTime writes", func() {
		It("a steady check writes nothing: no periodic stamp", func() {
			deployment("web", 1, 1)
			key := check(rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "Deployment", Name: "web"})
			first := eval(key)
			Expect(first.Status.LastEvaluatedTime).NotTo(BeNil())
			rv := first.ResourceVersion
			for i := 0; i < 6; i++ {
				Expect(eval(key).ResourceVersion).To(Equal(rv), "reading %d wrote", i+2)
			}
		})

		// A status write that conflicts starts the reconcile over; the verdict computed from the
		// source before the conflicting write is not written.
		It("a conflicting status write evaluates the pods again, it does not write the verdict it had", func() {
			deployment("web", 1, 0)
			key := check(rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "Deployment", Name: "web"})
			raced := false
			racing := &KStatusHealthReconciler{Client: &racingStatusClient{Client: k8sClient, before: func(hc *rolloutv1alpha1.HealthCheck) {
				if raced {
					return
				}
				raced = true
				other := &rolloutv1alpha1.HealthCheck{}
				Expect(k8sClient.Get(ctx, key, other)).To(Succeed())
				msg := "someone else wrote"
				other.Status.Message = &msg
				Expect(k8sClient.Status().Update(ctx, other)).To(Succeed())
				d := &appsv1.Deployment{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "web", Namespace: ns}, d)).To(Succeed())
				d.Status.ReadyReplicas, d.Status.AvailableReplicas = 1, 1 // the source changes after the evaluation about to be written
				d.Status.Conditions[0].Status = corev1.ConditionTrue
				Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
			}}, Scheme: k8sClient.Scheme(), Clock: clock}
			res, err := racing.Reconcile(ctx, reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Requeue).To(BeTrue())
			hc := &rolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
			Expect(*hc.Status.Message).To(Equal("someone else wrote"), "the verdict computed before the conflict was not written")
			clock.Add(30 * time.Second)
			hc = eval(key)
			Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		})

		// No stamp-only writes at all. A steadily Pending check writes once (the transition).
		It("a steadily Pending check writes once in N readings (no periodic stamp)", func() {
			pod("p1", map[string]string{"app": "pend"}, podState{phase: corev1.PodRunning, ready: false})
			key := check(rolloutv1alpha1.ResourceTarget{Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "pend"}}})
			const n = 8
			writes := 0
			var rv string
			for i := 0; i < n; i++ {
				hc := eval(key)
				Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
				if hc.ResourceVersion != rv {
					writes++
					rv = hc.ResourceVersion
				}
			}
			Expect(writes).To(Equal(1))
		})
	})

	// healthySince is since when what the check selects has been healthy. A pod
	// joining restarts it (at the reading that sees it Healthy), a pod leaving does not,
	// and a selection that was empty in between does not let an old healthySince stand.
	// What a pod and a workload are, for the clock.
	Describe("identity of what runs", func() {
		lbl := map[string]string{"app": "id"}
		target := rolloutv1alpha1.ResourceTarget{Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: lbl}}
		running := podState{phase: corev1.PodRunning, ready: true}
		hsOf := func(hc *rolloutv1alpha1.HealthCheck) time.Time {
			ExpectWithOffset(1, hc.Status.HealthySince).NotTo(BeNil())
			return hc.Status.HealthySince.Time
		}

		It("a container restart restarts the clock; a 5m bake is not Baked 21s after the pod recovered", func() {
			pod("p1", lbl, running)
			key := check(target)
			first := eval(key)
			h1 := hsOf(first)
			var p corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "p1"}, &p)).To(Succeed())
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "c", RestartCount: 1, Ready: true}}
			Expect(k8sClient.Status().Update(ctx, &p)).To(Succeed())
			again := eval(key)
			h2 := hsOf(again)
			Expect(h2).To(BeTemporally(">", h1), "the pod ran again: new evidence to wait for")
			Expect(again.Status.Observed.Joined).To(BeEquivalentTo(1))
			Expect(*again.Status.Message).To(ContainSubstring("1 new pods since"))
			spec := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}}
			res := bake.Evaluate(again.Status, spec, h1.Add(-time.Minute), nil, again.Status.LastEvaluatedTime.Time.Add(21*time.Second))
			Expect(res.Baked).To(BeFalse())
		})

		It("nothing selected: a label selector observes zero objects (not applicable), a named object that is missing is expected (not)", func() {
			got := eval(check(rolloutv1alpha1.ResourceTarget{Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "none"}}}))
			Expect(got.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(got.Status.Observed).NotTo(BeNil())
			Expect(got.Status.Observed.Count).To(BeEquivalentTo(0))
			res := bake.Evaluate(got.Status, nil, got.Status.LastEvaluatedTime.Time.Add(-time.Second), nil, got.Status.LastEvaluatedTime.Time)
			Expect(res.NotApplicable).To(BeTrue())
		})

		It("a named object that is missing is expected: Pending, one (placeholder) member, not applicable never", func() {
			got := eval(check(rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "Deployment", Name: "web"}))
			Expect(got.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(got.Status.Observed.Count).To(BeEquivalentTo(1))
			Expect(bake.Evaluate(got.Status, nil, got.Status.LastEvaluatedTime.Time.Add(-time.Second), nil, got.Status.LastEvaluatedTime.Time).NotApplicable).To(BeFalse())
		})

		It("a pod the rules do not count (a finished Job pod) is not part of the identity", func() {
			pod("p1", lbl, running)
			key := check(target)
			h1 := hsOf(eval(key))
			pod("job-1", lbl, podState{phase: corev1.PodSucceeded})
			Expect(hsOf(eval(key))).To(Equal(h1))
		})

		It("scaling a Deployment is not a change, a new template is", func() {
			deployment("web", 2, 2)
			dkey := check(rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "Deployment", Name: "web"})
			h1 := hsOf(eval(dkey))
			var d appsv1.Deployment
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &d)).To(Succeed())
			three := int32(3)
			d.Spec.Replicas = &three // an HPA
			Expect(k8sClient.Update(ctx, &d)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &d)).To(Succeed())
			d.Status.ObservedGeneration, d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas = d.Generation, 3, 3, 3, 3
			Expect(k8sClient.Status().Update(ctx, &d)).To(Succeed())
			Expect(hsOf(eval(dkey))).To(Equal(h1), "generation moved, what runs did not")

			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &d)).To(Succeed())
			d.Spec.Template.Spec.Containers[0].Image = "busybox:2"
			Expect(k8sClient.Update(ctx, &d)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &d)).To(Succeed())
			d.Status.ObservedGeneration = d.Generation
			Expect(k8sClient.Status().Update(ctx, &d)).To(Succeed())
			Expect(hsOf(eval(dkey))).To(BeTemporally(">", h1), "a new template restarts the clock")
		})
	})

	Describe("what the check observes", func() {
		lbl := map[string]string{"app": "obs"}
		target := rolloutv1alpha1.ResourceTarget{Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: lbl}}
		since := func(hc *rolloutv1alpha1.HealthCheck) time.Time {
			ExpectWithOffset(1, hc.Status.HealthySince).NotTo(BeNil())
			return hc.Status.HealthySince.Time
		}
		running := podState{phase: corev1.PodRunning, ready: true}

		It("restarts the clock when a pod joins, even when it is Healthy at the reading that sees it; not when one leaves", func() {
			pod("p1", lbl, running)
			key := check(target)
			first := since(eval(key))
			Expect(eval(key).Status.HealthySince.Time).To(Equal(first), "steady")

			pod("p2", lbl, running) // joins, already Ready
			joined := eval(key)
			Expect(since(joined)).To(BeTemporally(">", first), "the new pod restarts the clock")
			restarted := since(joined)

			var p1 corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "p1"}, &p1)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &p1, client.GracePeriodSeconds(0))).To(Succeed())
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "p1"}, &corev1.Pod{}) != nil
			}).Should(BeTrue())
			Expect(since(eval(key))).To(Equal(restarted), "a pod leaving is not new evidence to wait for")
		})

		It("a step check whose selection was empty in between does not keep an old healthySince", func() {
			pod("p1", lbl, running)
			key := check(target)
			old := since(eval(key))

			var p1 corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "p1"}, &p1)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &p1, client.GracePeriodSeconds(0))).To(Succeed())
			Eventually(func() bool {
				return k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "p1"}, &corev1.Pod{}) != nil
			}).Should(BeTrue())
			Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending), "no pods selected")

			pod("p2", lbl, podState{phase: corev1.PodRunning, ready: false}) // slow to start
			slow := eval(key)
			Expect(slow.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
			Expect(slow.Status.HealthySince).To(BeNil(), "the join cleared the old healthySince: the new pod has not been healthy for a second yet")

			var p2 corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "p2"}, &p2)).To(Succeed())
			p2.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, &p2)).To(Succeed())
			Expect(since(eval(key))).To(BeTemporally(">", old), "set when the new pod turns Healthy")
		})
	})
})

var _ = Describe("HealthCheck watch predicate", func() {
	It("drops updates that change only status.lastEvaluatedTime", func() {
		now := metav1.Now()
		old := &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "n", ResourceVersion: "1"}}
		old.Status.Status = rolloutv1alpha1.HealthStatusHealthy
		stamped := old.DeepCopy()
		stamped.ResourceVersion = "2"
		stamped.Status.LastEvaluatedTime = &now
		Expect(onlyLastEvaluatedChanged(old, stamped)).To(BeTrue())
		changed := stamped.DeepCopy()
		changed.Status.Status = rolloutv1alpha1.HealthStatusUnhealthy
		Expect(onlyLastEvaluatedChanged(old, changed)).To(BeFalse())
		relabelled := stamped.DeepCopy()
		relabelled.Labels = map[string]string{"x": "y"}
		Expect(onlyLastEvaluatedChanged(old, relabelled)).To(BeFalse())
	})
})
