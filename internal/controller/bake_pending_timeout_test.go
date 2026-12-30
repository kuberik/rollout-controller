package controller

// Two kinds of Pending, and timeout = the bake must finish in time.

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

	k8sptr "k8s.io/utils/ptr"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

var _ = Describe("the Kustomization check", func() {
	ctx := context.Background()
	var (
		e      *arEnv
		ks     *kustomizev1.Kustomization
		health *KustomizationHealthReconciler
		dep    *appsv1.Deployment
		inv    *unstructured.Unstructured
		start  time.Time
	)
	length, timeout := 5*time.Minute, 15*time.Minute // timeout is absolute from the cutoff
	spec := func() *rolloutv1alpha1.BakeSpec {
		return &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: length}, Timeout: &metav1.Duration{Duration: timeout}}
	}
	applied := func() {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks)).To(Succeed())
		ks.Status.LastAppliedRevision, ks.Status.LastAttemptedRevision = "r1", "r1"
		ks.Status.ObservedGeneration = 1
		ks.Status.Inventory = inventoryOf(inv)
		ks.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded",
			Message: "applied", ObservedGeneration: 1, LastTransitionTime: metav1.NewTime(e.clock.Now())}}
		Expect(k8sClient.Status().Update(ctx, ks)).To(Succeed())
	}
	// replicas sets the Deployment status: n of 5 pods available (a crash-looping pod is not).
	replicas := func(n int32) {
		GinkgoHelper()
		five := int32(5)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep)).To(Succeed())
		dep.Spec.Replicas = &five
		Expect(k8sClient.Update(ctx, dep)).To(Succeed())
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep)).To(Succeed())
		long := metav1.NewTime(start.Add(-time.Hour))
		dep.Status = appsv1.DeploymentStatus{ObservedGeneration: dep.Generation, Replicas: 5, UpdatedReplicas: 5, ReadyReplicas: n, AvailableReplicas: n,
			Conditions: []appsv1.DeploymentCondition{
				{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable", LastTransitionTime: long, LastUpdateTime: long},
				{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable", LastTransitionTime: long, LastUpdateTime: long}}}
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
	}
	// read advances the clock by 30s and reads the check.
	read := func() *rolloutv1alpha1.HealthCheck {
		GinkgoHelper()
		e.clock.Add(30 * time.Second)
		_, err := health.Reconcile(ctx, reconcile.Request{NamespacedName: e.hcKey})
		Expect(err).NotTo(HaveOccurred())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		return hc
	}
	judge := func(hc *rolloutv1alpha1.HealthCheck, after time.Duration) bake.Result {
		return bake.Evaluate(hc.Status, spec(), start, nil, start.Add(after))
	}

	BeforeEach(func() {
		e = newArEnv(ctx, arOpts{disabled: true, hcAnnotations: map[string]string{"healthcheck.kuberik.com/kustomization": "app-ks"}})
		e.clock.now = metav1.NewTime(e.clock.Now().Truncate(time.Second))
		start = e.clock.Now() // the deploy: the cutoff
		ks = &kustomizev1.Kustomization{
			ObjectMeta: metav1.ObjectMeta{Name: "app-ks", Namespace: e.ns},
			Spec:       kustomizev1.KustomizationSpec{Path: "./", SourceRef: kustomizev1.CrossNamespaceSourceReference{Kind: "OCIRepository", Name: "src"}},
		}
		Expect(k8sClient.Create(ctx, ks)).To(Succeed())
		health = &KustomizationHealthReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: e.clock}
		dep = &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: e.ns},
			Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox:1"}}}}},
		}
		Expect(k8sClient.Create(ctx, dep)).To(Succeed())
		inv = &unstructured.Unstructured{}
		inv.SetAPIVersion("apps/v1")
		inv.SetKind("Deployment")
		inv.SetNamespace(e.ns)
		inv.SetName("web")
		replicas(5)
		applied()
	})
	AfterEach(func() { e.cleanup(ctx) })

	It("a Deployment at 4/5 (a pod crash-looping) is observed-not-ready: it restarts the clock, and the bake fails at cutoff + timeout", func() {
		hc := read()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		Expect(hc.Status.HealthySince).NotTo(BeNil())
		replicas(4)
		hc = read()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		Expect(hc.Status.HealthySince).To(BeNil(), "observed-not-ready Pending clears the clock")
		for i := 0; i < 10; i++ {
			hc = read()
		}
		Expect(hc.Status.HealthySince).To(BeNil())
		Expect(judge(hc, timeout).Failed).To(BeFalse(), "the deadline itself is not past")
		res := judge(hc, timeout+time.Second)
		Expect(res.Failed).To(BeTrue())
		Expect(res.Reason).To(Equal(bake.ReasonTimedOut))
		Expect(res.FailedAt).To(Equal(start.Add(timeout)))
	})

	It("one flaky restart only delays: it recovers, the bake counts from the recovery and finishes inside the deadline", func() {
		read()
		replicas(4)
		read() // observed-not-ready: restart
		lastNotReady := e.clock.Now()
		replicas(5)
		hc := read() // Healthy again
		hs := hc.Status.HealthySince
		Expect(hs).NotTo(BeNil())
		Expect(hs.Time).To(Equal(lastNotReady), "the Deployment's own ready time is long ago: our last not-ready reading bounds it")
		Expect(bake.Evaluate(hc.Status, spec(), start, nil, hs.Time.Add(length-time.Second)).Baked).To(BeFalse())
		Expect(bake.Evaluate(hc.Status, spec(), start, nil, hs.Time.Add(length)).Baked).To(BeTrue())
		Expect(hs.Time.Add(length).Before(start.Add(timeout))).To(BeTrue())
	})

	It("a provider outage (blind Pending) neither restarts nor delays: the bake counts on and the deadline is the same", func() {
		first := read().Status.HealthySince.Time
		By("the Kustomization cannot be read")
		Expect(k8sClient.Delete(ctx, ks)).To(Succeed())
		hc := read()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		Expect(hc.Status.HealthySince).NotTo(BeNil())
		Expect(hc.Status.HealthySince.Time).To(Equal(first), "blind: the clock is left alone")
		Expect(judge(hc, 1*time.Minute+length+time.Second).Reason).To(Equal("Pending"), "not Healthy now, so not Baked, but nothing was lost")
	})

	It("the Kustomization check (appliedBy a Kustomization) is never empty: its deadline counts from the cutoff", func() {
		hc := read()
		Expect(hc.Status.Observed).NotTo(BeNil())
		Expect(hc.Status.Observed.FilledAt.Time).To(BeTemporally("==", hc.CreationTimestamp.Time), "revision, generation and workloads: it never observes nothing, so it holds the check's creation time")
		replicas(3)
		for i := 0; i < 4; i++ {
			hc = read()
		}
		Expect(hc.Status.Observed.FilledAt.Time).To(BeTemporally("==", hc.CreationTimestamp.Time))
		tryStart := hc.CreationTimestamp.Add(time.Minute) // a try that starts after the check was created
		res := bake.Evaluate(hc.Status, spec(), tryStart, nil, tryStart.Add(timeout+time.Second))
		Expect(res.Failed).To(BeTrue())
		Expect(res.FailedAt).To(Equal(tryStart.Add(timeout)))
	})

	It("a canary: the Kustomization check is Pending through it, so a timeout shorter than the canary fails it (the timeout must cover the canary)", func() {
		hc := read()
		replicas(3) // the canary: the Deployment is held below its replicas for 12 minutes
		for i := 0; i < 24; i++ {
			hc = read()
		}
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		short := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: length}, Timeout: &metav1.Duration{Duration: 10 * time.Minute}}
		Expect(bake.Evaluate(hc.Status, short, start, nil, e.clock.Now()).Failed).To(BeTrue(), "timeout 10m < 12m canary")
		Expect(bake.Evaluate(hc.Status, spec(), start, nil, e.clock.Now()).Failed).To(BeFalse(), "timeout 15m covers the 12m canary")
		By("the canary ends: Healthy, the bake runs and finishes inside the deadline")
		replicas(5)
		hc = read()
		Expect(hc.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		Expect(bake.Evaluate(hc.Status, spec(), start, nil, e.clock.Now().Add(length+time.Second)).Baked).To(BeFalse(), "12.5m + 5m is past the 15m deadline: too late")
	})
})

var _ = Describe("pods (kstatus class), the step check's rule", func() {
	ctx := context.Background()
	var (
		ns    string
		clock *FakeClock
		rec   *KStatusHealthReconciler
	)
	lbl := map[string]string{"app": "pending-timeout"}
	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "pending-timeout-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		clock = &FakeClock{now: metav1.NewTime(time.Now().Truncate(time.Second))}
		rec = &KStatusHealthReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
	})
	var pods []string
	mkPod := func(name string, ready bool) {
		GinkgoHelper()
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: lbl},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		pods = append(pods, name)
		p.Status.Phase = corev1.PodRunning
		st := corev1.ConditionTrue
		if !ready {
			st = corev1.ConditionFalse
		}
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: st, LastTransitionTime: metav1.NewTime(clock.Now().Add(-time.Hour))}}
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
	}
	setReady := func(name string, ready bool) {
		GinkgoHelper()
		var p corev1.Pod
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &p)).To(Succeed())
		st := corev1.ConditionTrue
		if !ready {
			st = corev1.ConditionFalse
		}
		p.Status.Conditions[0].Status = st
		p.Status.Conditions[0].LastTransitionTime = metav1.NewTime(clock.Now().Add(-5 * time.Second))
		Expect(k8sClient.Status().Update(ctx, &p)).To(Succeed())
	}
	var key types.NamespacedName
	setup := func() {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns},
			Spec:       rolloutv1alpha1.ResourceHealthCheckSpec{Target: rolloutv1alpha1.ResourceTarget{Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: lbl}}}})).To(Succeed())
		class := healthCheckClassKStatus
		hc := &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns},
			Spec: rolloutv1alpha1.HealthCheckSpec{Class: &class, SourceRef: &rolloutv1alpha1.HealthCheckSourceRef{APIVersion: "kuberik.com/v1alpha1", Kind: "ResourceHealthCheck", Name: "chk"}}}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		key = client.ObjectKeyFromObject(hc)
	}
	eval := func() *rolloutv1alpha1.HealthCheck {
		GinkgoHelper()
		clock.Add(30 * time.Second)
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
		return hc
	}
	length, timeout := 2*time.Minute, 5*time.Minute
	spec := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: length}, Timeout: &metav1.Duration{Duration: timeout}}

	It("a step check has nothing to look at until its step: the Rollout does not time it out, and it times out from the time its pods appeared", func() {
		deploy := clock.Now()
		setup() // no pods yet: the step has not started
		stepSpec := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}, Timeout: &metav1.Duration{Duration: 10 * time.Minute}}
		hc := eval()
		Expect(hc.Status.Observed.Count).To(BeEquivalentTo(0))
		clock.Add(12 * time.Minute) // the step starts 12m after the deploy (> the 10m timeout)
		Expect(bake.Evaluate(hc.Status, stepSpec, deploy, nil, clock.Now()).Failed).To(BeFalse(), "an empty check has no deadline running")
		mkPod("a", false)
		hc = eval() // the pods appear
		Expect(hc.Status.Observed.FilledAt).NotTo(BeNil())
		filled := hc.Status.Observed.FilledAt.Time
		Expect(bake.Evaluate(hc.Status, stepSpec, deploy, nil, filled.Add(9*time.Minute)).Failed).To(BeFalse(), "the Rollout does not time out a canary whose step began late")
		res := bake.Evaluate(hc.Status, stepSpec, deploy, nil, filled.Add(10*time.Minute+time.Second))
		Expect(res.Failed).To(BeTrue(), "never baked: timed out 10m after the pods appeared")
		Expect(res.FailedAt).To(Equal(filled.Add(10 * time.Minute)))
		By("a healthy canary bakes inside it")
		setReady("a", true)
		hc = eval()
		Expect(bake.Evaluate(hc.Status, stepSpec, deploy, nil, hc.Status.HealthySince.Add(5*time.Minute)).Baked).To(BeTrue())
	})

	It("a set that empties and fills again keeps its first fill: the deadline does not move, and a flapping set fails at the original deadline", func() {
		stepStart := clock.Now()
		setup() // the step has not started: no pods
		stepSpec := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}, Timeout: &metav1.Duration{Duration: 10 * time.Minute}}
		eval()
		clock.Add(2 * time.Minute)
		mkPod("a", false)
		hc := eval()
		Expect(hc.Status.Observed.FilledAt).NotTo(BeNil())
		first := hc.Status.Observed.FilledAt.Time
		for i := 0; i < 3; i++ { // the pod is replaced again and again
			Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: ns}}, client.GracePeriodSeconds(0))).To(Succeed())
			hc = eval()
			Expect(hc.Status.Observed.Count).To(BeEquivalentTo(0))
			clock.Add(time.Minute)
			p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: ns, Labels: lbl},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
			Expect(k8sClient.Create(ctx, p)).To(Succeed())
			hc = eval()
			Expect(hc.Status.Observed.Count).To(BeEquivalentTo(1))
			Expect(hc.Status.Observed.FilledAt.Time).To(Equal(first), "the refill does not move the first fill")
		}
		Expect(bake.Evaluate(hc.Status, stepSpec, stepStart, nil, first.Add(10*time.Minute)).Failed).To(BeFalse())
		res := bake.Evaluate(hc.Status, stepSpec, stepStart, nil, first.Add(10*time.Minute+time.Second))
		Expect(res.Failed).To(BeTrue(), "the check never bakes: it fails at the deadline of the first fill")
		Expect(res.FailedAt).To(Equal(first.Add(10 * time.Minute)))
	})

	It("a set that was filled before it was first read holds the check's creation time, and keeps it when it empties and refills", func() {
		mkPod("a", false)
		setup()
		stepSpec := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}, Timeout: &metav1.Duration{Duration: 10 * time.Minute}}
		hc := eval()
		created := hc.CreationTimestamp.Time
		Expect(hc.Status.Observed.FilledAt.Time).To(BeTemporally("==", created))
		Expect(k8sClient.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: ns}}, client.GracePeriodSeconds(0))).To(Succeed())
		eval()
		clock.Add(3 * time.Minute)
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: ns, Labels: lbl},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		hc = eval()
		Expect(hc.Status.Observed.Count).To(BeEquivalentTo(1))
		Expect(hc.Status.Observed.FilledAt.Time).To(BeTemporally("==", created), "the refill is not a first fill")
		By("a check created before the try started: the deadline counts from the try's start")
		tryStart := created.Add(time.Minute)
		res := bake.Evaluate(hc.Status, stepSpec, tryStart, nil, tryStart.Add(10*time.Minute+time.Second))
		Expect(res.Failed).To(BeTrue())
		Expect(res.FailedAt).To(Equal(tryStart.Add(10 * time.Minute)))
		By("a check created during the try (added mid-bake to running objects): the deadline counts from its creation")
		earlier := created.Add(-time.Minute)
		res = bake.Evaluate(hc.Status, stepSpec, earlier, nil, created.Add(10*time.Minute+time.Second))
		Expect(res.Failed).To(BeTrue())
		Expect(res.FailedAt).To(Equal(created.Add(10 * time.Minute)))
		Expect(bake.Evaluate(hc.Status, stepSpec, earlier, nil, created.Add(10*time.Minute)).Failed).To(BeFalse())
	})

	It("all pods flapping never bakes and fails at cutoff + timeout; the step check's cutoff is the step's start", func() {
		stepStart := clock.Now()
		mkPod("a", true)
		mkPod("b", true)
		setup()
		var hc *rolloutv1alpha1.HealthCheck
		for i := 0; i < 14; i++ { // 7 minutes of readings, each pod flapping every reading
			setReady("a", i%2 == 0)
			setReady("b", i%2 == 0)
			hc = eval()
			Expect(bake.Evaluate(hc.Status, spec, stepStart, nil, clock.Now()).Baked).To(BeFalse())
		}
		res := bake.Evaluate(hc.Status, spec, stepStart, nil, stepStart.Add(timeout+time.Second))
		Expect(res.Failed).To(BeTrue())
		Expect(res.FailedAt).To(Equal(stepStart.Add(timeout)))
		Expect(bake.Evaluate(hc.Status, spec, stepStart, nil, stepStart.Add(timeout)).Failed).To(BeFalse())
	})

	It("one pod flapping restarts the clock at each not-ready reading: a bake that would have finished is delayed, and fails if the deadline comes first", func() {
		stepStart := clock.Now()
		mkPod("a", true)
		mkPod("b", true)
		setup()
		eval()
		hc := func() *rolloutv1alpha1.HealthCheck { setReady("b", false); return eval() }()
		Expect(hc.Status.HealthySince).To(BeNil())
		setReady("b", true)
		hc = eval()
		Expect(hc.Status.HealthySince).NotTo(BeNil())
		Expect(hc.Status.HealthySince.Time).To(BeTemporally(">", stepStart.Add(30*time.Second)))
		done := hc.Status.HealthySince.Time.Add(length)
		Expect(bake.Evaluate(hc.Status, spec, stepStart, nil, done).Baked).To(BeTrue())
		Expect(done.Before(stepStart.Add(timeout))).To(BeTrue(), "inside the deadline")
	})
})

var _ = Describe("a pod check with no members to read", func() {
	It("an empty selection is not an observed-not-ready Pending (it stays NotApplicable, nothing restarts)", func() {
		o := &bake.Observed{Members: nil}
		var st rolloutv1alpha1.HealthCheckStatus
		bake.Observe(&st, rolloutv1alpha1.HealthStatusPending, o, time.Now(), time.Time{})
		Expect(st.Observed.Count).To(BeEquivalentTo(0))
		Expect(o.NotReady).To(BeFalse())
	})
})

var _ = Describe("the timeout is absolute, and the API says so", func() {
	ctx := context.Background()
	var ns string
	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "bakeabs-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
	})
	d := func(x time.Duration) *metav1.Duration { return &metav1.Duration{Duration: x} }
	create := func(name string, b *rolloutv1alpha1.BakeSpec) error {
		class := "kstatus"
		return k8sClient.Create(ctx, &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: rolloutv1alpha1.HealthCheckSpec{Class: &class, Bake: b}})
	}

	It("rejects a timeout that is not greater than time, with a clear message", func() {
		err := create("equal", &rolloutv1alpha1.BakeSpec{Time: d(10 * time.Minute), Timeout: d(10 * time.Minute)})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("timeout must be greater than time"))
		err = create("shorter", &rolloutv1alpha1.BakeSpec{Time: d(10 * time.Minute), Timeout: d(5 * time.Minute)})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("deadline for the whole bake"))
	})
	It("rejects a timeout that is not greater than minTime", func() {
		err := create("min", &rolloutv1alpha1.BakeSpec{MinTime: d(4 * time.Minute), Timeout: d(4 * time.Minute)})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("timeout must be greater than minTime"))
	})
	It("accepts a timeout greater than time and minTime, or a timeout alone, or a time alone", func() {
		Expect(create("ok", &rolloutv1alpha1.BakeSpec{Time: d(10 * time.Minute), MinTime: d(2 * time.Minute), Timeout: d(11 * time.Minute)})).To(Succeed())
		Expect(create("alone", &rolloutv1alpha1.BakeSpec{Timeout: d(time.Minute)})).To(Succeed())
		Expect(create("time", &rolloutv1alpha1.BakeSpec{Time: d(time.Minute)})).To(Succeed())
	})
	It("a legacy Rollout's deployTimeout maps to bakeTime + deployTimeout, absolute (main's deployTimeout was the time allowed for the bake to start)", func() {
		ro := &rolloutv1alpha1.Rollout{Spec: rolloutv1alpha1.RolloutSpec{BakeTime: d(5 * time.Minute), DeployTimeout: d(7 * time.Minute)}}
		got := bakeSpecFor(ro, &rolloutv1alpha1.HealthCheck{})
		Expect(got.Time.Duration).To(Equal(5 * time.Minute))
		Expect(got.Timeout.Duration).To(Equal(12 * time.Minute))
		Expect(bakeSpecFor(&rolloutv1alpha1.Rollout{Spec: rolloutv1alpha1.RolloutSpec{DeployTimeout: d(7 * time.Minute)}}, &rolloutv1alpha1.HealthCheck{}).Timeout.Duration).To(Equal(7 * time.Minute))
		Expect(bakeSpecFor(&rolloutv1alpha1.Rollout{Spec: rolloutv1alpha1.RolloutSpec{BakeTime: d(time.Minute)}}, &rolloutv1alpha1.HealthCheck{}).Timeout).To(BeNil())
		own := &rolloutv1alpha1.BakeSpec{Time: d(time.Minute), Timeout: d(2 * time.Minute)}
		Expect(bakeSpecFor(ro, &rolloutv1alpha1.HealthCheck{Spec: rolloutv1alpha1.HealthCheckSpec{Bake: own}})).To(BeIdenticalTo(own))
	})
	It("a patch shortens the length, never the timeout", func() {
		spec := &rolloutv1alpha1.BakeSpec{Time: d(40 * time.Minute), Timeout: d(50 * time.Minute)}
		var st rolloutv1alpha1.HealthCheckStatus
		now := time.Now()
		cutoff := now.Add(-time.Minute)
		st.Status = rolloutv1alpha1.HealthStatusPending
		ev := metav1.NewTime(now)
		st.LastEvaluatedTime = &ev
		pct := int32(25)
		res := bake.Evaluate(st, spec, cutoff, &pct, cutoff.Add(50*time.Minute))
		Expect(res.Length).To(Equal(10 * time.Minute))
		Expect(res.Failed).To(BeFalse())
		Expect(bake.Evaluate(st, spec, cutoff, &pct, cutoff.Add(50*time.Minute+time.Second)).Failed).To(BeTrue())
	})
})

var _ = Describe("a bake that did not finish before its deadline is a failure AutoRollback acts on", func() {
	ctx := context.Background()
	var e *arEnv
	setup := func() {
		GinkgoHelper()
		e = newArEnv(ctx, arOpts{class: "kstatus"})
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Spec.Bake = &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 3 * time.Minute}, Timeout: &metav1.Duration{Duration: 18 * time.Minute}}
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		e.deployV2(ctx)
	}
	write := func(edit func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time)) {
		GinkgoHelper()
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		now := metav1.NewTime(e.clock.Now())
		hc.Status.LastChangeTime, hc.Status.LastEvaluatedTime = &now, &now
		edit(&hc.Status, now)
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
	}
	AfterEach(func() { e.cleanup(ctx) })

	It("all pods flapping: Healthy at the deadline with a clock that keeps restarting fails TimedOut, is recorded as NotReady, and AutoRollback starts", func() {
		setup()
		e.clock.Add(18*time.Minute + time.Second)
		write(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			hs, last := metav1.NewTime(now.Add(-10*time.Second)), metav1.NewTime(now.Add(-40*time.Second))
			st.Status, st.HealthySince, st.LastNotHealthyTime = rolloutv1alpha1.HealthStatusHealthy, &hs, &last
			st.Message = k8sptr.To("2 resource(s) healthy")
		})
		e.reconcile(ctx)
		ro := e.get(ctx)
		h := ro.Status.History[1]
		Expect(*h.BakeStatus).To(Equal(rolloutv1alpha1.BakeStatusFailed))
		Expect(*h.BakeStatusMessage).To(MatchRegexp(`^HealthCheck .*/hc did not finish its 3m bake before the 18m timeout\. Its clock restarted, last at \d\d:\d\d:\d\d UTC\.$`))
		Expect(h.FailedHealthChecks).To(HaveLen(1))
		f := h.FailedHealthChecks[0]
		Expect(f.Failures).To(HaveLen(1))
		Expect(f.Failures[0].Kind).To(Equal(rolloutv1alpha1.FailureKindNotReady))
		Expect(f.Failures[0].RollsBack).To(BeTrue())
		Expect(*f.Message).To(Equal(*h.BakeStatusMessage), "Healthy at the deadline: the sentence is the record")
		Expect(ro.Status.History).To(HaveLen(3), "AutoRollback started")
		Expect(ro.Status.History[0].DeployKind).To(Equal(rolloutv1alpha1.DeployKindAutoRollback))
	})

	It("a Deployment at 4/5 at the deadline: the message carries the check's own reason", func() {
		setup()
		e.clock.Add(18*time.Minute + time.Second)
		write(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			last := metav1.NewTime(now.Add(-30 * time.Second))
			st.Status, st.HealthySince, st.LastNotHealthyTime = rolloutv1alpha1.HealthStatusPending, nil, &last
			st.Message = k8sptr.To("Pending resources: demo/api (Deployment api 4/5 ready)")
			st.HealthySince = &last
		})
		e.reconcile(ctx)
		msg := *e.get(ctx).Status.History[1].BakeStatusMessage
		Expect(msg).To(ContainSubstring("did not finish its 3m bake before the 18m timeout."))
		Expect(msg).To(ContainSubstring("(Pending resources: demo/api (Deployment api 4/5 ready))"))
	})

	It("Pending at the deadline (a Deployment at 4/5, nothing running a clock): the same sentence, with the state at the deadline", func() {
		setup()
		e.clock.Add(18*time.Minute + time.Second)
		write(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.HealthySince = rolloutv1alpha1.HealthStatusPending, nil
			st.Message = k8sptr.To("Pending resources: demo/api (Deployment api Available 4/5)")
		})
		e.reconcile(ctx)
		h := e.get(ctx).Status.History[1]
		Expect(*h.BakeStatusMessage).To(Equal("HealthCheck " + e.ns + "/hc did not finish its 3m bake before the 18m timeout. It was Pending: Pending resources: demo/api (Deployment api Available 4/5)."))
		f := h.FailedHealthChecks[0]
		Expect(f.Failures[0].Kind).To(Equal(rolloutv1alpha1.FailureKindNotReady))
		Expect(f.Failures[0].Reason).To(Equal("BakeNotFinished"))
		Expect(f.Failures[0].RollsBack).To(BeTrue())
		Expect(e.get(ctx).Status.History).To(HaveLen(3), "AutoRollback started")
	})

	It("a check with no bake time keeps the old wording", func() {
		setup()
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, e.hcKey, hc)).To(Succeed())
		hc.Spec.Bake = &rolloutv1alpha1.BakeSpec{Timeout: &metav1.Duration{Duration: 18 * time.Minute}}
		Expect(k8sClient.Update(ctx, hc)).To(Succeed())
		e.clock.Add(18*time.Minute + time.Second)
		write(func(st *rolloutv1alpha1.HealthCheckStatus, now metav1.Time) {
			st.Status, st.HealthySince = rolloutv1alpha1.HealthStatusPending, nil
		})
		e.reconcile(ctx)
		Expect(*e.get(ctx).Status.History[1].BakeStatusMessage).To(Equal("HealthCheck " + e.ns + "/hc was not Healthy within its timeout."))
	})
})
