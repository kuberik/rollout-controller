package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/internal/releasecatalogue"
)

// noMatchReader answers every Get as an API server without the CRD does.
type noMatchReader struct{ client.Reader }

func (noMatchReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	gvk := obj.GetObjectKind().GroupVersionKind()
	return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
}

func TestMissingKindCRDMessage(t *testing.T) {
	g := NewWithT(t)
	for _, kind := range []string{"HTTPReleaseSource", "OCIReleaseSource"} {
		res, err := resolveSource(context.Background(), noMatchReader{}, "ns",
			&rolloutv1alpha1.ReleaseSourceReference{Kind: kind, Name: "eks"})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(res.reason).To(Equal(reasonSourceNotFound))
		g.Expect(res.message).To(Equal(fmt.Sprintf("the %s CRD is not installed", kind)))
	}
}

func TestSourceKindDefaultsToOCI(t *testing.T) {
	g := NewWithT(t)
	g.Expect(sourceKindOf(nil)).To(Equal("OCIReleaseSource"))
	g.Expect(sourceKindOf(&rolloutv1alpha1.ReleaseSourceReference{Name: "a"})).To(Equal("OCIReleaseSource"))
	g.Expect(sourceKindOf(&rolloutv1alpha1.ReleaseSourceReference{Kind: "HTTPReleaseSource", Name: "a"})).To(Equal("HTTPReleaseSource"))
}

func TestSliceKindMissingLabelIsReleaseSource(t *testing.T) {
	g := NewWithT(t)
	g.Expect(releasecatalogue.SliceKind(&releasecatalogue.ReleaseSlice{})).To(Equal("ReleaseSource"))
	s := &releasecatalogue.ReleaseSlice{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{releasecatalogue.SourceKindLabel: "HTTPReleaseSource"}}}
	g.Expect(releasecatalogue.SliceKind(s)).To(Equal("HTTPReleaseSource"))
}

var _ = Describe("Release source kinds", func() {
	ctx := context.Background()
	var ns string

	BeforeEach(func() {
		n := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "kinds-"}}
		Expect(k8sClient.Create(ctx, n)).To(Succeed())
		ns = n.Name
	})
	AfterEach(func() {
		Expect(k8sClient.Delete(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
	})

	// source creates a source of kind with the shared status shape.
	source := func(kind, name string, ready, backfilled bool, newest string, count int) {
		u := unstructuredKind(kind)
		u.SetNamespace(ns)
		u.SetName(name)
		if kind == "HTTPReleaseSource" {
			Expect(unstructured.SetNestedField(u.Object, "https://example.com/feed.json", "spec", "url")).To(Succeed())
			Expect(unstructured.SetNestedField(u.Object, "body.releases", "spec", "releases")).To(Succeed())
			Expect(unstructured.SetNestedField(u.Object, "asc", "spec", "policy", "alphabetical", "order")).To(Succeed())
		}
		if kind == "OCIReleaseSource" {
			Expect(unstructured.SetNestedField(u.Object, "ghcr.io/org/app", "spec", "image")).To(Succeed())
			Expect(unstructured.SetNestedField(u.Object, "asc", "spec", "policy", "alphabetical", "order")).To(Succeed())
		}
		if kind == "ReleaseSource" { // the deprecated CRD still requires spec
			Expect(unstructured.SetNestedField(u.Object, "ghcr.io/org/app", "spec", "oci", "image")).To(Succeed())
			Expect(unstructured.SetNestedField(u.Object, "asc", "spec", "oci", "policy", "alphabetical", "order")).To(Succeed())
		}
		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		status := "False"
		if ready {
			status = "True"
		}
		Expect(unstructured.SetNestedField(u.Object, map[string]interface{}{
			"count":            int64(count),
			"backfillComplete": backfilled,
			"newest":           map[string]interface{}{"tag": newest},
			"artifact":         map[string]interface{}{"title": "From " + kind},
			"conditions": []interface{}{map[string]interface{}{
				"type": "Ready", "status": status, "reason": "Test", "message": "test",
				"lastTransitionTime": metav1.Now().UTC().Format(time.RFC3339),
			}},
		}, "status")).To(Succeed())
		Expect(k8sClient.Status().Update(ctx, u)).To(Succeed())
	}
	// slice creates one slice owned by (kind, name); kindLabel "" leaves the label off.
	slice := func(kindLabel, name, sliceName string, tags ...string) {
		s := &releasecatalogue.ReleaseSlice{
			ObjectMeta: metav1.ObjectMeta{Name: sliceName, Namespace: ns,
				Labels: map[string]string{releasecatalogue.SourceLabel: name}},
			Source: name, Releases: []releasecatalogue.Release{},
		}
		if kindLabel != "" {
			s.Labels[releasecatalogue.SourceKindLabel] = kindLabel
		}
		now := time.Now().UTC().Truncate(time.Second)
		for i, t := range tags {
			s.Releases = append(s.Releases, releasecatalogue.Release{Tag: t, Sequence: int64(i + 1),
				Created: metav1.NewTime(now), FirstSeen: metav1.NewTime(now)})
		}
		Expect(k8sClient.Create(ctx, s)).To(Succeed())
	}
	// rollout creates a Rollout on ref that already runs "v1", held by a failing
	// gate so newer releases stay candidates instead of being deployed.
	rollout := func(name string, ref *rolloutv1alpha1.ReleaseSourceReference) {
		ro := &rolloutv1alpha1.Rollout{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: rolloutv1alpha1.RolloutSpec{ReleaseSourceRef: ref}}
		Expect(k8sClient.Create(ctx, ro)).To(Succeed())
		ok := rolloutv1alpha1.BakeStatusSucceeded
		ro.Status.History = []rolloutv1alpha1.DeploymentHistoryEntry{{
			Version: rolloutv1alpha1.VersionInfo{Tag: "v1"}, Timestamp: metav1.Now(), BakeStatus: &ok}}
		Expect(k8sClient.Status().Update(ctx, ro)).To(Succeed())
		no := false
		Expect(k8sClient.Create(ctx, &rolloutv1alpha1.RolloutGate{
			ObjectMeta: metav1.ObjectMeta{Name: "hold-" + name, Namespace: ns},
			Spec: rolloutv1alpha1.RolloutGateSpec{
				RolloutRef: &corev1.LocalObjectReference{Name: name}, Passing: &no},
		})).To(Succeed())
	}
	reconcileRollout := func(name string) *rolloutv1alpha1.Rollout {
		r := &RolloutReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), CatalogueAvailable: true, ReleaseCandidates: 10}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}})
		Expect(err).NotTo(HaveOccurred())
		ro := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, ro)).To(Succeed())
		return ro
	}
	sourceReadyCond := func(ro *rolloutv1alpha1.Rollout) *metav1.Condition {
		return meta.FindStatusCondition(ro.Status.Conditions, rolloutv1alpha1.RolloutReleaseSourceReady)
	}

	It("defaults spec.releaseSourceRef.kind to OCIReleaseSource on stored objects and rejects other kinds", func() {
		u := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "kuberik.com/v1alpha1", "kind": "Rollout",
			"metadata": map[string]interface{}{"name": "old", "namespace": ns},
			"spec":     map[string]interface{}{"releaseSourceRef": map[string]interface{}{"name": "app"}},
		}}
		Expect(k8sClient.Create(ctx, u)).To(Succeed())
		got := &rolloutv1alpha1.Rollout{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: "old", Namespace: ns}, got)).To(Succeed())
		Expect(got.Spec.ReleaseSourceRef).To(Equal(&rolloutv1alpha1.ReleaseSourceReference{Kind: "OCIReleaseSource", Name: "app"}))

		bad := &rolloutv1alpha1.Rollout{ObjectMeta: metav1.ObjectMeta{Name: "bad", Namespace: ns},
			Spec: rolloutv1alpha1.RolloutSpec{ReleaseSourceRef: &rolloutv1alpha1.ReleaseSourceReference{Kind: "Bucket", Name: "app"}}}
		Expect(k8sClient.Create(ctx, bad)).NotTo(Succeed())
	})

	It("reads the source generically: status.releaseSource carries the kind, count, newest and artifact", func() {
		source("HTTPReleaseSource", "eks", true, false, "1.31", 2)
		slice("HTTPReleaseSource", "eks", "eks-h00000", "v1", "1.31")
		rollout("eks-prod", &rolloutv1alpha1.ReleaseSourceReference{Kind: "HTTPReleaseSource", Name: "eks"})
		ro := reconcileRollout("eks-prod")
		Expect(ro.Status.ReleaseSource).To(Equal(&rolloutv1alpha1.ReleaseSourceStatusRef{
			Kind: "HTTPReleaseSource", Name: "eks", Ready: true, Count: 2, Newest: "1.31", ObservedAt: ro.Status.ReleaseSource.ObservedAt}))
		Expect(ro.Status.Title).To(HaveValue(Equal("From HTTPReleaseSource")))
		Expect(tagsOfCandidates(ro.Status.Candidates)).To(Equal([]string{"1.31"}))
		Expect(sourceReadyCond(ro).Message).To(Equal("HTTPReleaseSource eks is ready"))
	})

	It("a Rollout sees only the slices of its own kind when two kinds share a name", func() {
		source("OCIReleaseSource", "api", true, true, "v3", 2)
		source("HTTPReleaseSource", "api", true, true, "h9", 2)
		slice("OCIReleaseSource", "api", "api-o00000", "v1", "v2", "v3")
		slice("HTTPReleaseSource", "api", "api-h00000", "v1", "h8", "h9")
		slice("", "api", "api-00000", "v1", "old1")
		rollout("oci", &rolloutv1alpha1.ReleaseSourceReference{Name: "api"})
		rollout("http", &rolloutv1alpha1.ReleaseSourceReference{Kind: "HTTPReleaseSource", Name: "api"})

		oci := reconcileRollout("oci")
		Expect(oci.Status.ReleaseSource.Kind).To(Equal("OCIReleaseSource"))
		Expect(tagsOfCandidates(oci.Status.Candidates)).To(ConsistOf("v2", "v3"))
		http := reconcileRollout("http")
		Expect(http.Status.ReleaseSource.Kind).To(Equal("HTTPReleaseSource"))
		Expect(tagsOfCandidates(http.Status.Candidates)).To(ConsistOf("h8", "h9"))

		By("source and slice events map to Rollouts by kind and name")
		r := &RolloutReconciler{Client: k8sClient}
		names := func(obj client.Object) []string {
			reqs := r.findRolloutsForReleaseSource(ctx, obj)
			out := make([]string, 0, len(reqs))
			for _, q := range reqs {
				out = append(out, q.Name)
			}
			return out
		}
		httpSrc := unstructuredKind("HTTPReleaseSource")
		httpSrc.SetNamespace(ns)
		httpSrc.SetName("api")
		Expect(names(httpSrc)).To(ConsistOf("http"))
		ociSrc := unstructuredKind("OCIReleaseSource")
		ociSrc.SetNamespace(ns)
		ociSrc.SetName("api")
		Expect(names(ociSrc)).To(ConsistOf("oci"))
		Expect(names(&releasecatalogue.ReleaseSlice{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "api-h00001",
			Labels: map[string]string{releasecatalogue.SourceLabel: "api", releasecatalogue.SourceKindLabel: "HTTPReleaseSource"}}})).To(ConsistOf("http"))
	})

	Describe("migration fallback from ReleaseSource", func() {
		BeforeEach(func() {
			slice("OCIReleaseSource", "api", "api-o00000", "v1", "new1", "new2")
			slice("", "api", "api-00000", "v1", "old1")
			rollout("app", &rolloutv1alpha1.ReleaseSourceReference{Name: "api"})
		})

		It("uses a Ready deprecated ReleaseSource while the OCIReleaseSource is missing", func() {
			source("ReleaseSource", "api", true, true, "old1", 2)
			ro := reconcileRollout("app")
			Expect(ro.Status.ReleaseSource.Kind).To(Equal("ReleaseSource"))
			Expect(tagsOfCandidates(ro.Status.Candidates)).To(Equal([]string{"old1"}), "never mixed with the OCIReleaseSource slices")
			Expect(sourceReadyCond(ro).Status).To(Equal(metav1.ConditionTrue))
			Expect(sourceReadyCond(ro).Message).To(Equal("using deprecated ReleaseSource api; rename it to OCIReleaseSource"))
		})

		It("keeps the deprecated source until the OCIReleaseSource reports backfillComplete, then switches", func() {
			source("ReleaseSource", "api", true, true, "old1", 2)
			source("OCIReleaseSource", "api", true, false, "new2", 3)
			ro := reconcileRollout("app")
			Expect(ro.Status.ReleaseSource.Kind).To(Equal("ReleaseSource"), "Ready but still backfilling")
			Expect(tagsOfCandidates(ro.Status.Candidates)).To(Equal([]string{"old1"}))

			u := unstructuredKind("OCIReleaseSource")
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "api"}, u)).To(Succeed())
			Expect(unstructured.SetNestedField(u.Object, true, "status", "backfillComplete")).To(Succeed())
			Expect(k8sClient.Status().Update(ctx, u)).To(Succeed())
			ro = reconcileRollout("app")
			Expect(ro.Status.ReleaseSource.Kind).To(Equal("OCIReleaseSource"))
			Expect(tagsOfCandidates(ro.Status.Candidates)).To(ConsistOf("new1", "new2"))
			Expect(sourceReadyCond(ro).Message).To(Equal("OCIReleaseSource api is ready"))
		})

		It("holds with ReleaseSourceNotReady when the OCIReleaseSource is still backfilling and there is no fallback", func() {
			source("OCIReleaseSource", "api", true, false, "new2", 3)
			ro := reconcileRollout("app")
			Expect(sourceReadyCond(ro).Status).To(Equal(metav1.ConditionFalse))
			Expect(sourceReadyCond(ro).Reason).To(Equal(reasonSourceNotReady))
			Expect(sourceReadyCond(ro).Message).To(Equal("waiting for OCIReleaseSource " + ns + "/api to finish its first listing"))
			Expect(ro.Status.ReleaseSource.Kind).To(Equal("OCIReleaseSource"))
			Expect(ro.Status.ReleaseSource.Ready).To(BeFalse())
		})

		It("does not fall back to a deprecated source that is not Ready, and never for an HTTPReleaseSource", func() {
			source("ReleaseSource", "api", false, true, "old1", 2)
			ro := reconcileRollout("app")
			Expect(sourceReadyCond(ro).Reason).To(Equal(reasonSourceNotFound))
			Expect(sourceReadyCond(ro).Message).To(ContainSubstring("OCIReleaseSource " + ns + "/api does not exist"))

			By("a source that is not Ready explains itself with its own Ready condition")
			source("OCIReleaseSource", "api", false, false, "new2", 3)
			ro = reconcileRollout("app")
			Expect(sourceReadyCond(ro).Reason).To(Equal(reasonSourceNotReady))
			Expect(sourceReadyCond(ro).Message).To(Equal("OCIReleaseSource " + ns + "/api is not Ready (Test: test)"))

			source("ReleaseSource", "web", true, true, "old1", 2)
			rollout("web", &rolloutv1alpha1.ReleaseSourceReference{Kind: "HTTPReleaseSource", Name: "web"})
			ro = reconcileRollout("web")
			Expect(sourceReadyCond(ro).Reason).To(Equal(reasonSourceNotFound))
			Expect(ro.Status.ReleaseSource.Kind).To(Equal("HTTPReleaseSource"))
		})

		It("wakes a Rollout naming OCIReleaseSource when the deprecated source changes", func() {
			r := &RolloutReconciler{Client: k8sClient}
			old := unstructuredKind("ReleaseSource")
			old.SetNamespace(ns)
			old.SetName("api")
			Expect(r.findRolloutsForReleaseSource(ctx, old)).To(HaveLen(1))
			old.SetName("other")
			Expect(r.findRolloutsForReleaseSource(ctx, old)).To(BeEmpty())
		})
	})

	Describe("dependency controller", func() {
		It("evaluates a consumer over the slices of its resolved kind only", func() {
			slice("OCIReleaseSource", "api", "api-o00000", "v1", "new1")
			slice("HTTPReleaseSource", "api", "api-h00000", "v1", "h1", "h2")
			slice("", "api", "api-00000", "v1", "old1")
			rollout("app", &rolloutv1alpha1.ReleaseSourceReference{Name: "api"})
			dr := &RolloutDependencyReconciler{Client: k8sClient, CatalogueAvailable: true}
			consumer := &rolloutv1alpha1.Rollout{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: "app"}, consumer)).To(Succeed())
			consumer.Spec.ReleaseSourceRef.Kind = "OCIReleaseSource"
			tags := func() []string {
				rels, err := dr.consumerReleases(ctx, consumer)
				Expect(err).NotTo(HaveOccurred())
				out := make([]string, 0, len(rels))
				for _, v := range rels {
					out = append(out, v.Tag)
				}
				return out
			}
			Expect(tags()).To(ConsistOf("new1"))
			consumer.Spec.ReleaseSourceRef.Kind = "HTTPReleaseSource"
			Expect(tags()).To(ConsistOf("h1", "h2"))

			By("the deprecated catalogue is read while the Rollout resolved the fallback")
			consumer.Spec.ReleaseSourceRef.Kind = "OCIReleaseSource"
			consumer.Status.ReleaseSource = &rolloutv1alpha1.ReleaseSourceStatusRef{Kind: "ReleaseSource", Name: "api", Ready: true}
			Expect(tags()).To(ConsistOf("old1"))
			By("a status naming a kind the spec does not allow is ignored")
			consumer.Status.ReleaseSource.Kind = "HTTPReleaseSource"
			Expect(tags()).To(ConsistOf("new1"))
		})

		It("maps a slice to the dependencies of consumers of that kind and name", func() {
			rollout("oci-app", &rolloutv1alpha1.ReleaseSourceReference{Name: "api"})
			rollout("http-app", &rolloutv1alpha1.ReleaseSourceReference{Kind: "HTTPReleaseSource", Name: "api"})
			for _, n := range []string{"oci-app", "http-app"} {
				Expect(k8sClient.Create(ctx, &rolloutv1alpha1.RolloutDependency{
					ObjectMeta: metav1.ObjectMeta{Name: n + "-dep", Namespace: ns},
					Spec: rolloutv1alpha1.RolloutDependencySpec{
						RolloutRef: corev1.LocalObjectReference{Name: n}, ProviderRef: rolloutv1alpha1.ProviderRolloutReference{Name: n}, Contract: ptrTo("c")},
				})).To(Succeed())
			}
			dr := &RolloutDependencyReconciler{Client: k8sClient}
			names := func(kind string) []string {
				labels := map[string]string{releasecatalogue.SourceLabel: "api"}
				if kind != "" {
					labels[releasecatalogue.SourceKindLabel] = kind
				}
				reqs := dr.findDependenciesForReleaseSlice(ctx, &releasecatalogue.ReleaseSlice{
					ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "api-x", Labels: labels}})
				out := make([]string, 0, len(reqs))
				for _, q := range reqs {
					out = append(out, q.Name)
				}
				return out
			}
			Expect(names("HTTPReleaseSource")).To(ConsistOf("http-app-dep"))
			Expect(names("OCIReleaseSource")).To(ConsistOf("oci-app-dep"))
			Expect(names("")).To(ConsistOf("oci-app-dep"), "an unlabelled slice is a ReleaseSource slice: the OCI fallback")
		})
	})
})
