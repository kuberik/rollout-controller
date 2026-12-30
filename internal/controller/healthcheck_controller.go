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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// HealthCheckReconciler reconciles a HealthCheck object
type HealthCheckReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	Clock  Clock
}

// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks/finalizers,verbs=update
// +kubebuilder:rbac:groups=kuberik.com,resources=rollouts,verbs=get;list;watch

// healthCheckClassKustomization is the HealthCheck class handled by KustomizationHealthReconciler.
const healthCheckClassKustomization = "kustomization"

// healthCheckClassHelmRelease is the HealthCheck class handled by HelmReleaseHealthReconciler.
const healthCheckClassHelmRelease = "helmrelease"

// healthCheckClassKStatus is the HealthCheck class handled by KStatusHealthReconciler.
const healthCheckClassKStatus = "kstatus"

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// This controller handles generic HealthCheck logic and delegates specific
// health checking to specialized controllers based on the class.
func (r *HealthCheckReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Fetch the HealthCheck resource
	var healthCheck rolloutv1alpha1.HealthCheck
	if err := r.Get(ctx, req.NamespacedName, &healthCheck); err != nil {
		// If not found, ignore not-found errors
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Reset the check for the attempts of the Rollouts that select it, whatever the class: the
	// provider implements nothing.
	if err := r.recordAttempts(ctx, &healthCheck); err != nil {
		return ctrl.Result{}, err
	}

	// Delegate to specialized controllers based on class
	if healthCheck.Spec.Class != nil {
		switch *healthCheck.Spec.Class {
		case healthCheckClassKustomization, healthCheckClassHelmRelease, healthCheckClassKStatus:
			// The class's provider (KustomizationHealth, HelmReleaseHealth, KStatusHealth) handles this
			// This controller just ensures the resource exists and is properly structured
			return ctrl.Result{}, nil
		default:
			log.Info("Unknown HealthCheck class", "class", *healthCheck.Spec.Class)
			return ctrl.Result{}, nil
		}
	}

	// No class specified, this is likely an error
	log.Info("HealthCheck has no class specified")
	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *HealthCheckReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&rolloutv1alpha1.HealthCheck{}, healthCheckChanges()).
		Watches(&rolloutv1alpha1.Rollout{}, handler.EnqueueRequestsFromMapFunc(r.findHealthChecksForRollout), builder.WithPredicates(attemptChanges)).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.findHealthChecksInNamespace), builder.WithPredicates(namespaceLabelChanges)).
		Named("healthcheck").
		Complete(r)
}

// isHealthCheckForRollout says whether the Rollout selects the health check.
func (r *HealthCheckReconciler) isHealthCheckForRollout(healthCheck *rolloutv1alpha1.HealthCheck, rollout *rolloutv1alpha1.Rollout) bool {
	ok, _ := healthCheckMatchesRollout(context.Background(), r.Client, healthCheck, rollout)
	return ok
}
