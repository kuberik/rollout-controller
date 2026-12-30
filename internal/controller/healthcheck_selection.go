package controller

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// healthCheckSelection is what a Rollout's healthCheckSelector selects: HealthChecks whose labels
// match labels, in the Rollout's own namespace, or in the namespaces whose labels match namespaces
// when that is set. It is the one definition both the Rollout (which checks it judges) and the
// generic HealthCheckReconciler (which checks it resets) use.
type healthCheckSelection struct {
	labels     labels.Selector
	namespaces labels.Selector // nil: the Rollout's own namespace
}

// selectionOf parses the Rollout's healthCheckSelector. A Rollout without a selector, or whose
// selector has no label selector, selects nothing: the result is nil. A selector that does not
// parse is an error and selects nothing.
func selectionOf(rollout *rolloutv1alpha1.Rollout) (*healthCheckSelection, error) {
	cfg := rollout.Spec.HealthCheckSelector
	if cfg == nil || cfg.GetSelector() == nil {
		return nil, nil
	}
	sel := &healthCheckSelection{}
	var err error
	if sel.labels, err = metav1.LabelSelectorAsSelector(cfg.GetSelector()); err != nil {
		return nil, err
	}
	if ns := cfg.GetNamespaceSelector(); ns != nil {
		if sel.namespaces, err = metav1.LabelSelectorAsSelector(ns); err != nil {
			return nil, err
		}
	}
	return sel, nil
}

// selects says whether the selection includes the check. An error is a failed read of the check's
// Namespace, never a statement about the selector.
func (s *healthCheckSelection) selects(ctx context.Context, c client.Reader, rollout *rolloutv1alpha1.Rollout, hc *rolloutv1alpha1.HealthCheck) (bool, error) {
	if s.namespaces == nil {
		if hc.Namespace != rollout.Namespace {
			return false, nil
		}
	} else {
		ns := &corev1.Namespace{}
		if err := c.Get(ctx, types.NamespacedName{Name: hc.Namespace}, ns); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if !s.namespaces.Matches(labels.Set(ns.Labels)) {
			return false, nil
		}
	}
	return s.labels.Matches(labels.Set(hc.Labels)), nil
}

// healthCheckMatchesRollout says whether the Rollout selects the check. A Rollout with no selector,
// or one that does not parse, selects nothing.
func healthCheckMatchesRollout(ctx context.Context, c client.Reader, healthCheck *rolloutv1alpha1.HealthCheck, rollout *rolloutv1alpha1.Rollout) (bool, error) {
	sel, err := selectionOf(rollout)
	if err != nil || sel == nil {
		return false, nil
	}
	return sel.selects(ctx, c, rollout, healthCheck)
}
