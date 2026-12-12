package controller

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/internal/releasecatalogue"
)

// Release sources are read through the source contract: the object is fetched
// as unstructured by kuberik.com/v1alpha1 + kind + name and only the shared
// status fields are decoded (releasecatalogue.StatusOf). The controller never
// imports a source's types, so a new kind is one more enum value, one RBAC
// line and one watch.

// watchedKinds are the kinds the controllers watch, each started when its CRD
// is served: the slice kind, the source kinds a Rollout may name and the
// deprecated ReleaseSource (read as a fallback for OCIReleaseSource).
func watchedKinds() []string {
	out := []string{releasecatalogue.KindReleaseSlice}
	out = append(out, releasecatalogue.SourceKinds...)
	return append(out, releasecatalogue.KindReleaseSource)
}

// sourceKindOf returns the kind a Rollout's releaseSourceRef names; a ref
// without kind means OCIReleaseSource (the default exists for Rollouts stored
// before the field did).
func sourceKindOf(ref *rolloutv1alpha1.ReleaseSourceReference) string {
	if ref == nil || ref.Kind == "" {
		return releasecatalogue.KindOCIReleaseSource
	}
	return ref.Kind
}

// rolloutUsesSource reports whether an event for the source (kind, name) can
// change what ro reads. A Rollout naming OCIReleaseSource also depends on the
// deprecated ReleaseSource of the same name while it is the fallback.
func rolloutUsesSource(ro *rolloutv1alpha1.Rollout, kind, name string) bool {
	ref := ro.Spec.ReleaseSourceRef
	if ref == nil || ref.Name != name {
		return false
	}
	want := sourceKindOf(ref)
	return want == kind ||
		(want == releasecatalogue.KindOCIReleaseSource && kind == releasecatalogue.KindReleaseSource)
}

// unstructuredKind returns an empty unstructured object of a kuberik.com kind,
// for reads and watches.
func unstructuredKind(kind string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(releasecatalogue.GroupVersion.WithKind(kind))
	return u
}

// watchObject returns the object to watch for a kind: typed for slices,
// unstructured for sources.
func watchObject(kind string) client.Object {
	if kind == releasecatalogue.KindReleaseSlice {
		return &releasecatalogue.ReleaseSlice{}
	}
	return unstructuredKind(kind)
}

// sourceKindAndName returns the source an event object belongs to: a source
// itself, or the owner named by a slice's labels.
func sourceKindAndName(obj client.Object) (kind, name string) {
	switch o := obj.(type) {
	case *releasecatalogue.ReleaseSlice:
		return releasecatalogue.SliceKind(o), releasecatalogue.SliceSource(o)
	case *unstructured.Unstructured:
		return o.GetKind(), o.GetName()
	}
	return "", ""
}

// sliceMatches reports whether a slice belongs to the source (kind, name).
func sliceMatches(s *releasecatalogue.ReleaseSlice, kind, name string) bool {
	return releasecatalogue.SliceSource(s) == name && releasecatalogue.SliceKind(s) == kind
}

// listSlices returns the slices owned by the source (kind, name). The name
// label selects, the kind is filtered in memory: a missing kind label means
// the deprecated ReleaseSource, which a label selector cannot express.
func listSlices(ctx context.Context, c client.Reader, namespace, kind, name string) ([]releasecatalogue.ReleaseSlice, error) {
	list := &releasecatalogue.ReleaseSliceList{}
	if err := c.List(ctx, list, client.InNamespace(namespace),
		client.MatchingLabels{releasecatalogue.SourceLabel: name}); err != nil {
		return nil, err
	}
	out := make([]releasecatalogue.ReleaseSlice, 0, len(list.Items))
	for i := range list.Items {
		if releasecatalogue.SliceKind(&list.Items[i]) == kind {
			out = append(out, list.Items[i])
		}
	}
	return out, nil
}

// sourceRead is what a consumer takes from one source.
type sourceRead struct {
	kind   string
	status releasecatalogue.SourceStatus
	ready  bool
}

// readSource gets the source (kind, name) and decodes its status. found is
// false when it does not exist; notInstalled is true when the kind's CRD is
// not served at all.
func readSource(ctx context.Context, c client.Reader, namespace, kind, name string) (src sourceRead, found, notInstalled bool, err error) {
	u := unstructuredKind(kind)
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, u); err != nil {
		switch {
		case meta.IsNoMatchError(err):
			return src, false, true, nil
		case errors.IsNotFound(err):
			return src, false, false, nil
		}
		return src, false, false, err
	}
	st, err := releasecatalogue.StatusOf(u)
	if err != nil {
		return src, false, false, err
	}
	return sourceRead{kind: kind, status: st, ready: meta.IsStatusConditionTrue(st.Conditions, "Ready")}, true, false, nil
}

// resolvedSource is the source a Rollout reads this reconcile, or why it has none.
type resolvedSource struct {
	src sourceRead
	// deprecated is set when the deprecated ReleaseSource stands in for an
	// OCIReleaseSource that cannot serve yet.
	deprecated bool
	// reason and message are set when no source can be read.
	reason, message string
}

// resolveSource picks the source a Rollout reads.
//
// Kind OCIReleaseSource uses the OCIReleaseSource once it is Ready and its
// backfill is complete (a source is Ready while its backfill still runs, and a
// catalogue that does not hold the deployed tag yet yields no candidates).
// Until then a Ready ReleaseSource of the same name is used, if any. The two
// catalogues are never mixed: slices are read from the resolved kind alone.
//
// The backfill gate is for OCIReleaseSource only: it exists to choose between
// the new kind and the deprecated fallback, and HTTPReleaseSource has no
// fallback to choose against, so a Ready HTTP source is used as it is.
func resolveSource(ctx context.Context, c client.Reader, namespace string, ref *rolloutv1alpha1.ReleaseSourceReference) (resolvedSource, error) {
	kind, name := sourceKindOf(ref), ref.Name
	src, found, notInstalled, err := readSource(ctx, c, namespace, kind, name)
	if err != nil {
		return resolvedSource{}, err
	}
	var res resolvedSource
	switch {
	case notInstalled:
		res = resolvedSource{reason: reasonSourceNotFound, message: fmt.Sprintf("the %s CRD is not installed", kind)}
	case !found:
		res = resolvedSource{reason: reasonSourceNotFound, message: fmt.Sprintf(
			"%s %s/%s does not exist; create it or fix spec.releaseSourceRef", kind, namespace, name)}
	case !src.ready:
		res = resolvedSource{reason: reasonSourceNotReady, message: fmt.Sprintf(
			"%s %s/%s is not Ready%s", kind, namespace, name, readyDetail(src.status.Conditions))}
	case kind == releasecatalogue.KindOCIReleaseSource && !src.status.BackfillComplete:
		res = resolvedSource{reason: reasonSourceNotReady, message: fmt.Sprintf(
			"waiting for %s %s/%s to finish its first listing", kind, namespace, name)}
	default:
		return resolvedSource{src: src}, nil
	}
	if kind != releasecatalogue.KindOCIReleaseSource {
		return res, nil
	}
	old, oldFound, _, err := readSource(ctx, c, namespace, releasecatalogue.KindReleaseSource, name)
	if err != nil {
		return resolvedSource{}, err
	}
	if oldFound && old.ready {
		return resolvedSource{src: old, deprecated: true}, nil
	}
	return res, nil
}

// readyDetail renders the source's own Ready condition as " (Reason: message)",
// so a pause explains itself whatever the source reports. Without a Ready
// condition it points at the status.
func readyDetail(conds []metav1.Condition) string {
	c := meta.FindStatusCondition(conds, "Ready")
	switch {
	case c == nil:
		return "; it has no Ready condition yet"
	case c.Message == "":
		return fmt.Sprintf(" (%s)", c.Reason)
	case c.Reason == "":
		return fmt.Sprintf(" (%s)", c.Message)
	}
	return fmt.Sprintf(" (%s: %s)", c.Reason, c.Message)
}
