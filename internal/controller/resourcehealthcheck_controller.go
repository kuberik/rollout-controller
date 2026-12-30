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
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/producer"
)

const kustomizationRefAnnotation = "healthcheck.kuberik.com/kustomization"

// ResourceHealthCheckReconciler generates one HealthCheck per ResourceHealthCheck,
// with the same name and namespace. The HealthCheck is evaluated by the provider
// of its class: kustomization or helmrelease when the target is appliedBy a Flux
// object, kstatus otherwise.
type ResourceHealthCheckReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=kuberik.com,resources=resourcehealthchecks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kuberik.com,resources=resourcehealthchecks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kuberik.com,resources=resourcehealthchecks/finalizers,verbs=update
// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks,verbs=get;list;watch;create;update;patch;delete

// Reconcile creates or updates the HealthCheck generated for one ResourceHealthCheck.
func (r *ResourceHealthCheckReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	rhc := &rolloutv1alpha1.ResourceHealthCheck{}
	if err := r.Get(ctx, req.NamespacedName, rhc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	hc := &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: rhc.Name, Namespace: rhc.Namespace}}
	// A HealthCheck of that name that something else owns is not ours to rewrite.
	if err := r.Get(ctx, client.ObjectKeyFromObject(hc), hc); err == nil {
		if !metav1.IsControlledBy(hc, rhc) {
			log.Info("HealthCheck exists and is not controlled by this ResourceHealthCheck", "healthCheck", hc.Name)
			return ctrl.Result{}, r.setReady(ctx, rhc, metav1.ConditionFalse, "NameConflict",
				fmt.Sprintf("HealthCheck %s exists and is not controlled by this ResourceHealthCheck", hc.Name), "")
		}
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	hc = &rolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: rhc.Name, Namespace: rhc.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, hc, func() error {
		if err := controllerutil.SetControllerReference(rhc, hc, r.Scheme); err != nil {
			return err
		}
		desired := desiredHealthCheck(rhc)
		// Labels and annotations are the producer's, wholesale: a label removed
		// from the ResourceHealthCheck leaves the HealthCheck.
		hc.Labels = desired.Labels
		hc.Annotations = desired.Annotations
		hc.Spec = desired.Spec
		return nil
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.setReady(ctx, rhc, metav1.ConditionTrue, "HealthCheckReady",
		fmt.Sprintf("HealthCheck %s matches the spec", hc.Name), hc.Name)
}

// desiredHealthCheck is the HealthCheck a ResourceHealthCheck stands for, without
// its owner reference.
func desiredHealthCheck(rhc *rolloutv1alpha1.ResourceHealthCheck) *rolloutv1alpha1.HealthCheck {
	labels, annotations := producer.Metadata(rhc.Labels, rhc.Annotations)

	// The target's kind, for consumers that select checks by what they watch.
	if k := rhc.Spec.Target.Kind; k != "" {
		labels[rolloutv1alpha1.ResourceTargetKindLabel] = k
	}
	if sel := rhc.Spec.Target.Selector; sel != nil && sel.MatchLabels[rolloutv1alpha1.KruiseBatchIDLabel] != "" {
		labels[rolloutv1alpha1.ResourceTargetBatchLabel] = sel.MatchLabels[rolloutv1alpha1.KruiseBatchIDLabel]
	}

	class := healthCheckClassKStatus
	if ab := rhc.Spec.Target.AppliedBy; ab != nil {
		ns := ab.Namespace
		if ns == "" {
			ns = rhc.Namespace
		}
		switch ab.Kind {
		case rolloutv1alpha1.AppliedByKustomization:
			class = healthCheckClassKustomization
			annotations[kustomizationRefAnnotation] = ns + "/" + ab.Name
		case rolloutv1alpha1.AppliedByHelmRelease:
			class = healthCheckClassHelmRelease
			annotations[helmReleaseRefAnnotation] = ns + "/" + ab.Name
		}
	}
	if len(labels) == 0 {
		labels = nil
	}
	if len(annotations) == 0 {
		annotations = nil
	}
	hc := &rolloutv1alpha1.HealthCheck{}
	hc.Labels, hc.Annotations = labels, annotations
	hc.Spec.Class = &class
	hc.Spec.SourceRef = &rolloutv1alpha1.HealthCheckSourceRef{
		APIVersion: rolloutv1alpha1.GroupVersion.String(), Kind: "ResourceHealthCheck", Name: rhc.Name,
	}
	hc.Spec.Bake = rhc.Spec.Bake.DeepCopy()
	return hc
}

func (r *ResourceHealthCheckReconciler) setReady(ctx context.Context, rhc *rolloutv1alpha1.ResourceHealthCheck, status metav1.ConditionStatus, reason, msg, hcName string) error {
	before := rhc.Status.DeepCopy()
	rhc.Status.HealthCheckName = hcName
	meta.SetStatusCondition(&rhc.Status.Conditions, metav1.Condition{
		Type: approvalReadyCondition, Status: status, Reason: reason, Message: msg, ObservedGeneration: rhc.Generation,
	})
	if equality.Semantic.DeepEqual(before, &rhc.Status) {
		return nil
	}
	return r.Status().Update(ctx, rhc)
}

// SetupWithManager sets up the controller with the Manager.
func (r *ResourceHealthCheckReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&rolloutv1alpha1.ResourceHealthCheck{}).
		Owns(&rolloutv1alpha1.HealthCheck{}, healthCheckChanges()).
		Named("resourcehealthcheck").
		Complete(r)
}
