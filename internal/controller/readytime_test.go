package controller

// "Ready time": healthySince comes from the objects' own ready time.

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	fluxmeta "github.com/fluxcd/pkg/apis/meta"
	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

func rtObj(apiVersion, kind string, conds ...map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": apiVersion, "kind": kind, "metadata": map[string]interface{}{"name": "x"}}}
	cs := make([]interface{}, 0, len(conds))
	for _, c := range conds {
		cs = append(cs, c)
	}
	_ = unstructured.SetNestedSlice(u.Object, cs, "status", "conditions")
	return u
}

func rtCond(typ, status, reason, transition, update string) map[string]interface{} {
	m := map[string]interface{}{"type": typ, "status": status, "reason": reason}
	if transition != "" {
		m["lastTransitionTime"] = transition
	}
	if update != "" {
		m["lastUpdateTime"] = update
	}
	return m
}

var _ = Describe("readyTimeOf: the per-kind sources", func() {
	const t1, t2 = "2026-12-26T18:31:37Z", "2026-12-26T18:31:40Z"
	want := func(u *unstructured.Unstructured, ts string, ok bool) {
		GinkgoHelper()
		got, has := readyTimeOf(u)
		Expect(has).To(Equal(ok))
		if ok {
			Expect(got.UTC().Format(time.RFC3339)).To(Equal(ts))
		}
	}
	It("a pod: the Ready condition's transition time while True", func() {
		want(rtObj("v1", "Pod", rtCond("Ready", "True", "", t1, "")), t1, true)
		want(rtObj("v1", "Pod", rtCond("Ready", "False", "", t1, "")), "", false)
		want(rtObj("v1", "Pod", rtCond("Ready", "True", "", "", "")), "", false)
	})
	It("a Deployment: the later of Available's transition and a completed rollout's Progressing update", func() {
		want(rtObj("apps/v1", "Deployment", rtCond("Available", "True", "MinimumReplicasAvailable", t1, t1), rtCond("Progressing", "True", "NewReplicaSetAvailable", t1, t2)), t2, true)
		want(rtObj("apps/v1", "Deployment", rtCond("Available", "True", "MinimumReplicasAvailable", t2, t2), rtCond("Progressing", "True", "NewReplicaSetAvailable", t1, t1)), t2, true)
		// a paused or still progressing Deployment: Progressing is not a completed rollout
		want(rtObj("apps/v1", "Deployment", rtCond("Available", "True", "MinimumReplicasAvailable", t1, t1), rtCond("Progressing", "True", "ReplicaSetUpdated", t1, t2)), t1, true)
		want(rtObj("apps/v1", "Deployment", rtCond("Available", "False", "MinimumReplicasUnavailable", t2, t2)), "", false)
	})
	It("any other object: Ready or Available, the later; Flux's own objects never (they move Ready at every reconcile)", func() {
		want(rtObj("apps.kruise.io/v1alpha1", "CloneSet", rtCond("Available", "True", "", t1, "")), t1, true)
		want(rtObj("example.com/v1", "Thing", rtCond("Ready", "True", "", t1, ""), rtCond("Available", "True", "", t2, "")), t2, true)
		want(rtObj("kustomize.toolkit.fluxcd.io/v1", "Kustomization", rtCond("Ready", "True", "ReconciliationSucceeded", t2, "")), "", false)
		want(rtObj("helm.toolkit.fluxcd.io/v2", "HelmRelease", rtCond("Ready", "True", "", t2, "")), "", false)
		want(rtObj("apps/v1", "StatefulSet"), "", false)
		want(rtObj("v1", "ConfigMap"), "", false)
	})
})

var _ = Describe("ready time: the kstatus provider", func() {
	ctx := context.Background()
	var (
		ns    string
		clock *FakeClock
		rec   *KStatusHealthReconciler
	)
	lbl := map[string]string{"app": "rt"}
	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "readytime-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
		clock = &FakeClock{now: metav1.NewTime(time.Now().Truncate(time.Second))}
		rec = &KStatusHealthReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), Clock: clock}
	})
	check := func(target rolloutv1alpha1.ResourceTarget) types.NamespacedName {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &rolloutv1alpha1.ResourceHealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "chk", Namespace: ns}, Spec: rolloutv1alpha1.ResourceHealthCheckSpec{Target: target}})).To(Succeed())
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
		GinkgoHelper()
		_, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		Expect(err).NotTo(HaveOccurred())
		hc := &rolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key, hc)).To(Succeed())
		clock.Add(30 * time.Second)
		return hc
	}
	hsOf := func(hc *rolloutv1alpha1.HealthCheck) time.Time {
		GinkgoHelper()
		Expect(hc.Status.HealthySince).NotTo(BeNil())
		return hc.Status.HealthySince.Time
	}
	ago := func(d time.Duration) time.Time { return clock.Now().Add(-d).Truncate(time.Second) }

	mkPod := func(name string, readyAt time.Time) {
		GinkgoHelper()
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: lbl},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(readyAt)}}
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
	}
	podReadyAt := func(name string, t time.Time) {
		GinkgoHelper()
		var p corev1.Pod
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &p)).To(Succeed())
		p.Status.Conditions[0].LastTransitionTime = metav1.NewTime(t)
		Expect(k8sClient.Status().Update(ctx, &p)).To(Succeed())
	}
	podTarget := rolloutv1alpha1.ResourceTarget{Kind: "Pod", Selector: &metav1.LabelSelector{MatchLabels: lbl}}

	It("a pod ready 20s before the first reading counts from its own time: no overcount, no undercount", func() {
		ready := ago(20 * time.Second)
		mkPod("p1", ready)
		got := eval(check(podTarget))
		Expect(hsOf(got)).To(Equal(ready), "the reading is 20s later; the pod was ready then")
		Expect(*got.Status.Message).To(ContainSubstring("pod p1 became ready at " + ready.UTC().Format(time.RFC3339)))
	})

	It("a readiness flap between two readings restarts the clock though no reading saw it", func() {
		mkPod("p1", ago(10*time.Minute))
		key := check(podTarget)
		first := hsOf(eval(key))
		Expect(first).To(Equal(ago(10*time.Minute+30*time.Second)), "ready long before: its own time")
		flap := ago(10 * time.Second)
		podReadyAt("p1", flap) // Ready False and True again since the last look
		again := eval(key)
		Expect(again.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy), "both readings are Healthy: nothing was ever Pending")
		Expect(hsOf(again)).To(Equal(flap))
		res := bake.Evaluate(again.Status, &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}}, first.Add(-time.Minute), nil, again.Status.LastEvaluatedTime.Time)
		Expect(res.Baked).To(BeFalse(), "not Baked on the clock from before the flap")
	})

	It("a pod time that reads 80s early (clock skew with the kubelet) cannot end the bake early beyond one reading interval", func() {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: ns, Labels: lbl},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		p.Status.Phase = corev1.PodRunning
		p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(ago(time.Minute))}}
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		key := check(podTarget)
		pending := clock.Now() // our reading: the pod is not ready
		Expect(eval(key).Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		// It becomes ready 10s later by the truth, and the kubelet's clock is 90s behind: it writes truth-90s.
		skewed := pending.Add(10*time.Second - 90*time.Second).Truncate(time.Second)
		podReadyAt("p1", skewed)
		p.Status.Conditions[0].Status = corev1.ConditionTrue
		Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "p1"}, p)).To(Succeed())
		p.Status.Conditions[0].Status = corev1.ConditionTrue
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
		got := eval(key)
		Expect(got.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		Expect(hsOf(got)).To(Equal(pending.Truncate(time.Second)), "not the skewed time, which is before our last Pending reading")
		spec := &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}}
		cutoff := pending.Add(-time.Minute)
		Expect(bake.Evaluate(got.Status, spec, cutoff, nil, pending.Add(4*time.Minute)).Baked).To(BeFalse(), "on the skewed time it would be Baked at +4m")
		Expect(bake.Evaluate(got.Status, spec, cutoff, nil, pending.Add(5*time.Minute+30*time.Second)).Baked).To(BeTrue())
	})

	It("a pod time in the future is clock skew: the clock starts at the reading", func() {
		mkPod("p1", clock.Now().Add(time.Hour))
		got := eval(check(podTarget))
		Expect(hsOf(got)).To(BeTemporally("<=", got.Status.LastEvaluatedTime.Time), "never after the reading")
		Expect(hsOf(got)).To(BeTemporally(">", ago(time.Minute)))
	})

	Describe("a Deployment", func() {
		target := rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "Deployment", Name: "web"}
		mkDep := func(replicas int32, availableAt, progressedAt time.Time) {
			GinkgoHelper()
			d := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns},
				Spec: appsv1.DeploymentSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
					Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "web"}},
						Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}},
			}
			Expect(k8sClient.Create(ctx, d)).To(Succeed())
			setDepConds(ctx, d, replicas, availableAt, progressedAt)
		}
		It("fails and recovers between two readings: the clock restarts at the new Available time", func() {
			mkDep(2, ago(10*time.Minute), ago(10*time.Minute))
			key := check(target)
			first := hsOf(eval(key))
			Expect(first).To(Equal(ago(10*time.Minute + 30*time.Second)))
			var d appsv1.Deployment
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &d)).To(Succeed())
			dip := ago(10 * time.Second)
			setDepConds(ctx, &d, 2, dip, ago(10*time.Minute)) // Available False then True again at dip
			again := eval(key)
			Expect(again.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
			Expect(hsOf(again)).To(Equal(dip))
		})
		It("a completed rollout restarts it, the Progressing update being later than Available", func() {
			mkDep(2, ago(10*time.Minute), ago(10*time.Minute))
			key := check(target)
			hsOf(eval(key))
			var d appsv1.Deployment
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &d)).To(Succeed())
			done := ago(5 * time.Second)
			setDepConds(ctx, &d, 2, ago(10*time.Minute), done)
			Expect(hsOf(eval(key))).To(Equal(done))
		})
		It("an HPA scale, which touches neither condition time, does not restart it", func() {
			mkDep(2, ago(10*time.Minute), ago(10*time.Minute))
			key := check(target)
			first := hsOf(eval(key))
			var d appsv1.Deployment
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &d)).To(Succeed())
			three := int32(3)
			d.Spec.Replicas = &three
			Expect(k8sClient.Update(ctx, &d)).To(Succeed())
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "web"}, &d)).To(Succeed())
			d.Status.ObservedGeneration, d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.ReadyReplicas, d.Status.AvailableReplicas = d.Generation, 3, 3, 3, 3
			Expect(k8sClient.Status().Update(ctx, &d)).To(Succeed())
			Expect(hsOf(eval(key))).To(Equal(first))
		})
	})

	It("an object with no ready time (a StatefulSet) keeps the observation rule: the clock starts at the first reading", func() {
		replicas := int32(1)
		s := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: ns},
			Spec: appsv1.StatefulSetSpec{Replicas: &replicas, ServiceName: "db", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "db"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		s.Status = appsv1.StatefulSetStatus{ObservedGeneration: s.Generation, Replicas: 1, ReadyReplicas: 1, CurrentReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "r", UpdateRevision: "r"}
		Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
		key := check(rolloutv1alpha1.ResourceTarget{Group: "apps", Kind: "StatefulSet", Name: "db"})
		at := clock.Now()
		got := eval(key)
		Expect(hsOf(got)).To(BeTemporally("~", at, 2*time.Second))
		Expect(*got.Status.Message).NotTo(ContainSubstring("became ready"))
		Expect(hsOf(eval(key))).To(Equal(hsOf(got)))
	})
})

// setDepConds writes a Deployment status whose Available condition last transitioned at
// availableAt and whose Progressing (NewReplicaSetAvailable) was last updated at progressedAt.
func setDepConds(ctx context.Context, d *appsv1.Deployment, n int32, availableAt, progressedAt time.Time) {
	GinkgoHelper()
	Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(d), d)).To(Succeed())
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n,
		Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue, Reason: "MinimumReplicasAvailable",
				LastTransitionTime: metav1.NewTime(availableAt), LastUpdateTime: metav1.NewTime(availableAt)},
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "NewReplicaSetAvailable",
				LastTransitionTime: metav1.NewTime(progressedAt), LastUpdateTime: metav1.NewTime(progressedAt)}}}
	Expect(k8sClient.Status().Update(ctx, d)).To(Succeed())
}

var _ = Describe("ready time: the Kustomization check", func() {
	ctx := context.Background()
	var (
		e      *arEnv
		ks     *kustomizev1.Kustomization
		health *KustomizationHealthReconciler
		inv    *unstructured.Unstructured
		dep    *appsv1.Deployment
	)
	applied := func(rev string, gen int64) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(ks), ks)).To(Succeed())
		ks.Status.LastAppliedRevision, ks.Status.LastAttemptedRevision = rev, rev
		ks.Status.ObservedGeneration = gen
		ks.Status.Inventory = inventoryOf(inv)
		// Flux moves Ready's transition time at every periodic reconcile
		ks.Status.Conditions = []metav1.Condition{{Type: fluxmeta.ReadyCondition, Status: metav1.ConditionTrue, Reason: "ReconciliationSucceeded",
			Message: "applied", ObservedGeneration: gen, LastTransitionTime: metav1.NewTime(e.clock.Now())}}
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
	ago := func(d time.Duration) time.Time { return e.clock.Now().Add(-d).Truncate(time.Second) }

	BeforeEach(func() {
		e = newArEnv(ctx, arOpts{disabled: true, hcAnnotations: map[string]string{"healthcheck.kuberik.com/kustomization": "app-ks"}})
		e.clock.now = metav1.NewTime(e.clock.Now().Truncate(time.Second))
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
	})
	AfterEach(func() { e.cleanup(ctx) })

	It("the Kustomization check's clock is the Deployment's rollout completing, not Flux's Ready time, and a periodic reconcile does not move it", func() {
		available, completed := ago(20*time.Minute), ago(19*time.Minute)
		setDepConds(ctx, dep, 1, available, completed)
		applied("r1", 1)
		first := read()
		Expect(first.Status.HealthySince.Time).To(Equal(completed), "the later of Available and the completed rollout, minutes before the reading")
		Expect(*first.Status.Message).To(ContainSubstring("deployment web became ready at"))
		for i := 0; i < 3; i++ {
			applied("r1", 1) // Flux: Ready's transition time is new every interval
			Expect(read().Status.HealthySince.Time).To(Equal(completed))
		}
	})

	It("a Kruise canary: the clock starts when the Deployment's rollout completes (Available comes back at the last step, Progressing completes after it)", func() {
		applied("r1", 1)
		setDepConds(ctx, dep, 1, ago(30*time.Minute), ago(30*time.Minute))
		old := read().Status.HealthySince.Time
		By("a new revision: the Deployment is held and below its minimum while Kruise scales it")
		applied("r2", 1)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(dep), dep)).To(Succeed())
		dep.Status.Conditions = []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse, Reason: "MinimumReplicasUnavailable", LastTransitionTime: metav1.NewTime(ago(40 * time.Second))},
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionUnknown, Reason: "DeploymentPaused", LastTransitionTime: metav1.NewTime(ago(5 * time.Minute))}}
		dep.Status.AvailableReplicas, dep.Status.ReadyReplicas = 0, 0
		Expect(k8sClient.Status().Update(ctx, dep)).To(Succeed())
		held := read()
		Expect(held.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusPending))
		By("Kruise finalises: Available is back, then the rollout completes")
		completed := e.clock.Now().Add(40 * time.Second) // after our Pending reading, before the next read
		setDepConds(ctx, dep, 1, completed.Add(-15*time.Second), completed)
		done := read()
		Expect(done.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		Expect(done.Status.HealthySince.Time).To(Equal(completed), "when the rollout completed")
		Expect(done.Status.HealthySince.Time).To(BeTemporally(">", old))
	})

	It("a Deployment that fails and recovers between two readings is not Baked on the old clock", func() {
		setDepConds(ctx, dep, 1, ago(20*time.Minute), ago(20*time.Minute))
		applied("r1", 1)
		first := read()
		dip := ago(15 * time.Second)
		setDepConds(ctx, dep, 1, dip, ago(20*time.Minute)) // Available went False and came back since the last look
		again := read()
		Expect(again.Status.Status).To(Equal(rolloutv1alpha1.HealthStatusHealthy))
		Expect(again.Status.HealthySince.Time).To(Equal(dip))
		res := bake.Evaluate(again.Status, &rolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 5 * time.Minute}}, first.Status.HealthySince.Time.Add(-time.Minute), nil, again.Status.LastEvaluatedTime.Time)
		Expect(res.Baked).To(BeFalse())
	})

	It("a StatefulSet in the inventory has no ready time: the observation rule", func() {
		replicas := int32(1)
		s := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: e.ns},
			Spec: appsv1.StatefulSetSpec{Replicas: &replicas, ServiceName: "db", Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "db"}},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "db"}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}},
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
		s.Status = appsv1.StatefulSetStatus{ObservedGeneration: s.Generation, Replicas: 1, ReadyReplicas: 1, CurrentReplicas: 1, UpdatedReplicas: 1, CurrentRevision: "r", UpdateRevision: "r"}
		Expect(k8sClient.Status().Update(ctx, s)).To(Succeed())
		inv = &unstructured.Unstructured{}
		inv.SetAPIVersion("apps/v1")
		inv.SetKind("StatefulSet")
		inv.SetNamespace(e.ns)
		inv.SetName("db")
		applied("r1", 1)
		at := e.clock.Now().Add(time.Minute)
		got := read()
		Expect(got.Status.HealthySince.Time).To(BeTemporally("~", at, 2*time.Second))
		Expect(read().Status.HealthySince.Time).To(Equal(got.Status.HealthySince.Time))
	})
})
