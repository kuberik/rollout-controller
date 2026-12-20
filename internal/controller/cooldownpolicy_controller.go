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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kuberikcomv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// CooldownPolicyReconciler reconciles a CooldownPolicy object
type CooldownPolicyReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Clock  Clock
	cooldownCatalogue
}

// +kubebuilder:rbac:groups=kuberik.com,resources=cooldownpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=cooldownpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kuberik.com,resources=cooldownpolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups=kuberik.com,resources=rolloutgates,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kuberik.com,resources=rollouts,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=releasesources,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=ocireleasesources,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=httpreleasesources,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=releaseslices,verbs=get;list;watch

// Reconcile keeps one RolloutGate per Rollout the policy selects. The gate's
// allow list is every release newer than the deployed one that is at least
// minAge old, and its gate.kuberik.com/description annotation says which release still waits.
func (r *CooldownPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)

	policy := &kuberikcomv1alpha1.CooldownPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !policy.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	selector, err := metav1.LabelSelectorAsSelector(&policy.Spec.RolloutSelector)
	if err != nil {
		logger.Error(err, "Invalid rollout selector")
		if invalidSelectorStatus(&policy.Status.Conditions, policy.Generation, err) {
			if err := r.Status().Update(ctx, policy); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
		}
		return ctrl.Result{}, nil
	}

	res, syncErr := syncCooldownGates(ctx, r.Client, r.Scheme, r.clock(), r.on(), &cooldownTarget{
		obj:             policy,
		kind:            cooldownPolicyKind,
		namespace:       policy.Namespace,
		rolloutSelector: selector,
		minAge:          policy.Spec.MinAge.Duration,
	})
	if onlyConflicts(syncErr) {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	if setCooldownPolicyStatus(&policy.Status.Rollouts, &policy.Status.Conditions, policy.Generation, res, syncErr) {
		if err := r.Status().Update(ctx, policy); err != nil {
			if apierrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: res.requeueAfter}, syncErr
}

func (r *CooldownPolicyReconciler) clock() Clock {
	if r.Clock == nil {
		return RealClock{}
	}
	return r.Clock
}

// SetupWithManager sets up the controller with the Manager.
func (r *CooldownPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return setupCooldownController(mgr, "cooldownpolicy", r, &r.cooldownCatalogue,
		&kuberikcomv1alpha1.CooldownPolicy{},
		r.policiesInNamespace, r.policiesReadingSource,
		func(ctx context.Context) ([]client.Object, error) {
			list := &kuberikcomv1alpha1.CooldownPolicyList{}
			if err := r.List(ctx, list); err != nil {
				return nil, err
			}
			out := make([]client.Object, 0, len(list.Items))
			for i := range list.Items {
				out = append(out, &list.Items[i])
			}
			return out, nil
		},
		func(b *builder.Builder) *builder.Builder { return b })
}

func (r *CooldownPolicyReconciler) policiesInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	return cooldownPolicyRequests(ctx, r.Client, obj.GetNamespace(), true, false)
}

func (r *CooldownPolicyReconciler) policiesReadingSource(ctx context.Context, obj client.Object) []reconcile.Request {
	return sourceReaders(ctx, r.Client, obj, func() []reconcile.Request {
		return cooldownPolicyRequests(ctx, r.Client, obj.GetNamespace(), true, false)
	})
}
