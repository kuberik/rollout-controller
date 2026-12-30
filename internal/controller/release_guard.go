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
	"fmt"

	kustomizev1 "github.com/fluxcd/kustomize-controller/api/v1"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// The release guard: a Rollout completes only when its own Flux write target (the
// Kustomization or HelmRelease it patches) has applied the release and everything
// it manages is Healthy right now. It is read from the objects each time, so it
// needs no state, and it holds the Rollout while any controller keeps the
// workload back (a progressive rollout leaves the Deployment partly updated, and
// the inventory walk says Pending), without knowing which one.

// annotatedKustomizations are the Kustomizations in the Rollout's namespace that
// carry one of its substitute variables.
func annotatedKustomizations(ctx context.Context, c client.Reader, rollout *rolloutv1alpha1.Rollout) ([]kustomizev1.Kustomization, error) {
	var list kustomizev1.KustomizationList
	if err := c.List(ctx, &list, client.InNamespace(rollout.Namespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []kustomizev1.Kustomization
	for _, ks := range list.Items {
		for annot, v := range ks.Annotations {
			if v == rollout.Name && kustomizationSubstituteAnnotPattern.MatchString(annot) {
				out = append(out, ks)
				break
			}
		}
	}
	return out, nil
}

// releaseApplied is whether the deployed release has reached what Flux applies:
// the Rollout's annotated OCIRepositories and the sources of its annotated
// Kustomizations have been applied at the release (the source-revision guard),
// and every annotated Kustomization has applied the revision its source offers.
func releaseApplied(ctx context.Context, c client.Reader, rollout *rolloutv1alpha1.Rollout) (bool, string, error) {
	var repos sourcev1.OCIRepositoryList
	if err := c.List(ctx, &repos, client.InNamespace(rollout.Namespace)); err != nil && !meta.IsNoMatchError(err) {
		return false, "", err
	}
	for _, repo := range repos.Items {
		if repo.Annotations["rollout.kuberik.com/rollout"] != rollout.Name {
			continue
		}
		pending, why, err := sourceRevisionPending(ctx, c, client.ObjectKeyFromObject(&repo))
		if err != nil || pending {
			return false, why, err
		}
	}
	kss, err := annotatedKustomizations(ctx, c, rollout)
	if err != nil {
		return false, "", err
	}
	for _, ks := range kss {
		if why := kustomizationNotReconciled(&ks); why != "" {
			return false, "Kustomization " + ks.Name + ": " + why, nil
		}
		ref := ks.Spec.SourceRef
		ns := ref.Namespace
		if ns == "" {
			ns = ks.Namespace
		}
		key := types.NamespacedName{Namespace: ns, Name: ref.Name}
		if ref.Kind == sourcev1.OCIRepositoryKind {
			pending, why, err := sourceRevisionPending(ctx, c, key, ks.Status.LastAttemptedRevision)
			if err != nil || pending {
				return false, "Kustomization " + ks.Name + ": " + why, err
			}
		}
		if why := sourceRevisionNotApplied(ctx, c, &ks, ref.Kind, key); why != "" {
			return false, "Kustomization " + ks.Name + ": " + why, nil
		}
	}
	return true, "", nil
}

// releaseOutVia is releaseOut reading through c (the live client at the decision that
// writes Succeeded).
func (r *RolloutReconciler) releaseOutVia(ctx context.Context, c client.Client, rollout *rolloutv1alpha1.Rollout) (bool, string, error) {
	applied, why, err := releaseApplied(ctx, c, rollout)
	if err != nil || !applied {
		return false, why, err
	}
	now := metav1.NewTime(r.now())
	kss, err := annotatedKustomizations(ctx, c, rollout)
	if err != nil {
		return false, "", err
	}
	kh := &KustomizationHealthReconciler{Client: c, Scheme: r.Scheme, Clock: r.Clock}
	for i := range kss {
		h, msg, _, _ := kh.checkKustomizationHealth(ctx, &kss[i], now)
		if h != rolloutv1alpha1.HealthStatusHealthy {
			return false, fmt.Sprintf("Kustomization %s/%s is %s: %s", kss[i].Namespace, kss[i].Name, h, msg), nil
		}
	}
	hrs, err := listHelmReleases(ctx, c, rollout.Namespace)
	if err != nil {
		return false, "", err
	}
	for i := range hrs {
		annots := hrs[i].GetAnnotations()
		owned := annots[helmReleaseChartVersionAnnot] == rollout.Name
		for k, v := range annots {
			if v == rollout.Name && helmValuesAnnotPattern.MatchString(k) {
				owned = true
			}
		}
		if !owned {
			continue
		}
		if h, msg, _ := evaluateHelmRelease(&hrs[i]); h != rolloutv1alpha1.HealthStatusHealthy {
			return false, fmt.Sprintf("HelmRelease %s/%s is %s: %s", hrs[i].GetNamespace(), hrs[i].GetName(), h, msg), nil
		}
	}
	return true, "", nil
}
