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
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	k8sptr "k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/internal/releasecatalogue"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// annotationTrue is the value of boolean annotations such as unblock-failed.
const annotationTrue = "true"

// Ready condition and event reasons for the end of the bake time.
const (
	reasonBakeTimePassed = "BakeTimePassed"
	reasonBakeTimeFailed = "BakeTimeFailed"
)

type Clock interface {
	Now() time.Time
}

type RealClock struct{}

func (RealClock) Now() time.Time { return time.Now() }

// RolloutReconciler reconciles a Rollout object
type RolloutReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Clock    Clock
	Recorder record.EventRecorder

	// CatalogueAvailable is set when the release-controller ReleaseSlice CRD is
	// installed (SetupWithManager detects it). Without it no Rollout gets
	// releases. Each source kind has its own watch, started when its CRD is
	// served; a Rollout naming a kind that is not installed reports
	// ReleaseSourceNotFound.
	CatalogueAvailable bool
	// SourceReader reads release sources (unstructured). SetupWithManager sets
	// it to the manager's cache; nil means Client.
	SourceReader client.Reader
	// CatalogueDiscoveryInterval is how often, when CRDs were not installed
	// at startup, discovery is polled for them (default 30s).
	CatalogueDiscoveryInterval time.Duration
	// lateCatalogue is set when the CRDs appeared after startup.
	lateCatalogue atomic.Bool
	// ReleaseCandidates is K, the newest candidates kept in status.candidates.
	ReleaseCandidates int
}

// +kubebuilder:rbac:groups=kuberik.com,resources=rollouts,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kuberik.com,resources=rollouts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kuberik.com,resources=rollouts/finalizers,verbs=update
// +kubebuilder:rbac:groups=kuberik.com,resources=rolloutgates,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=rolloutdependencies,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=rolloutapprovals,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=ocireleasesources,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=httpreleasesources,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=cooldownpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=clustercooldownpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=releasesources,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=releaseslices,verbs=get;list;watch
// +kubebuilder:rbac:groups=source.toolkit.fluxcd.io,resources=ocirepositories,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=kustomize.toolkit.fluxcd.io,resources=kustomizations,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *RolloutReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res, err := r.reconcile(ctx, req)
	if err != nil {
		return res, err
	}
	// A failed build whose rollback a dependency stopped is looked at again, so
	// status.autoRollback shows when the rollback becomes safe.
	if res.RequeueAfter == 0 || res.RequeueAfter > blockedRollbackRequeue {
		fresh := &rolloutv1alpha1.Rollout{}
		if r.Get(ctx, req.NamespacedName, fresh) == nil && blockedRollback(fresh) {
			res.RequeueAfter = blockedRollbackRequeue
		}
	}
	return res, nil
}

func (r *RolloutReconciler) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	rollout := rolloutv1alpha1.Rollout{}
	if err := r.Client.Get(ctx, req.NamespacedName, &rollout); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	cat, releases, done, err := r.resolveReleases(ctx, &rollout, log)
	if err != nil || done {
		return ctrl.Result{}, err
	}

	if len(releases) == 0 {
		log.Info("No releases available, skipping deployment")
		return ctrl.Result{}, r.updateRolloutStatusOnError(ctx, &rollout, reasonNoReleases, "No releases available")
	}

	// Calculate release candidates and evaluate gates early so they can be updated in status even when rollout is in progress
	releaseCandidates, sliceGates, err := r.nextReleaseCandidates(ctx, &rollout, cat)
	if err != nil {
		log.Error(err, "Failed to get next release candidates")
		return ctrl.Result{}, r.updateRolloutStatusOnError(ctx, &rollout, "RolloutFailed", err.Error())
	}

	// Evaluate gates early (without updating status yet)
	gatedReleaseCandidates, gatesPassing, err := r.evaluateCandidateGates(ctx, &rollout, cat, sliceGates, releaseCandidates, log)
	if err != nil {
		return ctrl.Result{}, r.updateRolloutStatusOnError(ctx, &rollout, "RolloutFailed", err.Error())
	}

	// Evaluate health checks once and set DeploymentBlocked. Done before the gate
	// early-return so the condition surfaces even when gates also block.
	healthChecksHealthy := true
	var healthCheckMessage string
	if !r.hasManualDeployment(&rollout) {
		var err error
		healthChecksHealthy, healthCheckMessage, err = r.evaluateHealthChecks(ctx, req.Namespace, &rollout)
		if err != nil {
			log.Error(err, "Failed to evaluate health checks")
			return ctrl.Result{}, err
		}
	}
	r.setDeploymentBlockedCondition(&rollout, healthChecksHealthy, healthCheckMessage)

	if !autoRollbackEnabled(&rollout) {
		meta.RemoveStatusCondition(&rollout.Status.Conditions, rolloutv1alpha1.RolloutAutoRollback)
	}
	// The preview is informational: a failed read leaves it as it was and the
	// rest of the reconcile (the bake, the decision) goes on.
	if err := r.refreshRollbackPreview(ctx, &rollout, cat); err != nil {
		log.Error(err, "Failed to evaluate the automatic rollback preview")
	}

	// Update status once with both release candidates and gated release candidates
	if err := r.Client.Status().Update(ctx, &rollout); err != nil {
		log.Error(err, "Failed to update rollout status with release candidates and gated release candidates")
		return ctrl.Result{}, err
	}

	// --- Bake time and health check gating logic (before deployment) ---
	// Always evaluate bake status if there's a deployment history, but don't block deployment if WantedVersion is specified
	if len(rollout.Status.History) > 0 {
		bakeStatus := rollout.Status.History[0].BakeStatus
		if bakeStatus != nil {
			switch *bakeStatus {
			case rolloutv1alpha1.BakeStatusDeploying, rolloutv1alpha1.BakeStatusInProgress:
				result, err := r.handleBakeTime(ctx, req.Namespace, &rollout)
				if err != nil {
					return result, err
				}
				// handleBakeTime refreshed rollout from its own status write, so a
				// Failed here was written by this reconcile: the edge the automatic
				// rollback decision runs on.
				if len(rollout.Status.History) > 0 && rollout.Status.History[0].BakeStatus != nil &&
					*rollout.Status.History[0].BakeStatus == rolloutv1alpha1.BakeStatusFailed {
					rolledBack, wait, err := r.autoRollbackAfterFailedBake(ctx, &rollout, cat)
					if err != nil {
						return ctrl.Result{}, err
					}
					if rolledBack {
						return ctrl.Result{RequeueAfter: time.Second}, nil
					}
					if wait > 0 {
						return ctrl.Result{RequeueAfter: wait}, nil
					}
				}
				// Refetch the rollout to get the updated status after handleBakeTime
				if err := r.Client.Get(ctx, req.NamespacedName, &rollout); err != nil {
					return ctrl.Result{}, err
				}

				// Check if bake status changed to Failed
				if len(rollout.Status.History) > 0 && rollout.Status.History[0].BakeStatus != nil && *rollout.Status.History[0].BakeStatus == rolloutv1alpha1.BakeStatusFailed {
					if !r.hasManualDeployment(&rollout) {
						log.Info("Bake status is now Failed, blocking new deployment")
						return ctrl.Result{}, nil
					}
					// For manual deployments, we still want to requeue to continue monitoring bake time
					// but don't block the deployment
				}

				// For manual deployments, we want to continue monitoring bake time but not block deployment
				// For automatic deployments, block if bake is still pending or in progress
				if !r.hasManualDeployment(&rollout) && len(rollout.Status.History) > 0 && rollout.Status.History[0].BakeStatus != nil {
					currentBakeStatus := *rollout.Status.History[0].BakeStatus
					if currentBakeStatus == rolloutv1alpha1.BakeStatusDeploying || currentBakeStatus == rolloutv1alpha1.BakeStatusInProgress {
						return result, nil
					}
				}

				// If this is a manual deployment and bake is in progress, we should requeue to continue monitoring
				// but allow the deployment to proceed
				if r.hasManualDeployment(&rollout) && len(rollout.Status.History) > 0 && rollout.Status.History[0].BakeStatus != nil && *rollout.Status.History[0].BakeStatus == rolloutv1alpha1.BakeStatusInProgress {
					// Continue with deployment but ensure we requeue for bake time monitoring
					log.Info("Manual deployment proceeding while monitoring bake time")
					// For manual deployments with in-progress bake, we need to ensure we requeue to monitor bake time
					// even if no new deployment is needed - we'll check the specific version later after wantedRelease is determined
				}
			case rolloutv1alpha1.BakeStatusFailed:
				// An automatic rollback decided earlier but not finished (its deploy or
				// status write failed): decide again on fresh state and finish it once.
				// A person's intent in the meantime cancels it inside the decision.
				if pendingAutoRollback(&rollout) {
					fresh := rolloutv1alpha1.Rollout{}
					if err := r.Client.Get(ctx, req.NamespacedName, &fresh); err != nil {
						return ctrl.Result{}, err
					}
					if pendingAutoRollback(&fresh) {
						rolledBack, wait, err := r.autoRollbackAfterFailedBake(ctx, &fresh, cat)
						if err != nil {
							return ctrl.Result{}, err
						}
						if rolledBack {
							return ctrl.Result{RequeueAfter: time.Second}, nil
						}
						if wait > 0 {
							return ctrl.Result{RequeueAfter: wait}, nil
						}
					}
					if err := r.Client.Get(ctx, req.NamespacedName, &rollout); err != nil {
						return ctrl.Result{}, err
					}
				}
				// Check if user has requested to unblock failed deployment via annotation
				unblockRequested := false
				if rollout.Annotations != nil {
					if unblock, exists := rollout.Annotations["rollout.kuberik.com/unblock-failed"]; exists && unblock == annotationTrue {
						unblockRequested = true
						log.Info("User requested to unblock failed deployment via annotation")
					}
				}

				// Block new deployment if no WantedVersion is specified and no unblock annotation
				// But allow status updates to continue (gates, release candidates, etc.)
				if rollout.Spec.WantedVersion == nil && !unblockRequested {
					log.Info("Bake status is Failed, blocking new deployment but continuing status updates")
					// Don't return early - let the reconciliation continue to update status
					// but we'll block the actual deployment later
				}

				// If unblock is requested, log the action and allow deployment to proceed
				if unblockRequested {
					log.Info("Allowing deployment despite failed bake status due to unblock annotation")
				}
			}
		}
	}

	// Gating logic: gates already evaluated at the beginning, check if deployment should be blocked
	// Skip gate blocking on first deploy (empty history) so a rollout always reaches its initial version.
	if !r.hasManualDeployment(&rollout) && len(rollout.Status.History) > 0 {
		if !gatesPassing {
			return ctrl.Result{}, nil // Status already updated at the beginning
		}
		if len(gatedReleaseCandidates) == 0 {
			return ctrl.Result{}, nil // Status already updated at the beginning
		}
	}

	// On first deploy, fall back to raw release candidates if gates filtered them all out.
	if len(rollout.Status.History) == 0 && len(gatedReleaseCandidates) == 0 {
		gatedReleaseCandidates = releaseCandidates
	}

	// Block automatic deploys on unhealthy health checks. Manual deploys bypass; the
	// recovery state for those is captured by setBakeFailureDisabledForNewDeploy.
	// Skip on first deploy (empty history) — nothing is running yet, so health checks
	// will be unhealthy by definition.
	if !r.hasManualDeployment(&rollout) && len(rollout.Status.History) > 0 && !healthChecksHealthy {
		log.Info("Health checks are not healthy, blocking deployment", "message", healthCheckMessage)
		if r.Recorder != nil {
			r.Recorder.Event(&rollout, corev1.EventTypeWarning, "HealthCheckBlocking", healthCheckMessage)
		}
		return ctrl.Result{}, nil
	}

	// Use filteredReleases instead of releases for wantedRelease selection
	wantedRelease, err := r.selectWantedRelease(&rollout, releases, gatedReleaseCandidates)
	if err != nil {
		log.Error(err, "Failed to select wanted release")
		return ctrl.Result{}, errors.Join(err, r.updateRolloutStatusOnError(ctx, &rollout, "RolloutFailed", err.Error()))
	}
	if wantedRelease == nil {
		log.Info("No release candidates found, skipping deployment")
		return ctrl.Result{}, r.updateRolloutStatusOnError(ctx, &rollout, "NoReleaseCandidates", "No release candidates found")
	}

	if len(rollout.Status.History) == 0 || *wantedRelease != rollout.Status.History[0].Version.Tag {
		// Check if deployment should be blocked due to failed bake status
		if len(rollout.Status.History) > 0 && rollout.Status.History[0].BakeStatus != nil && *rollout.Status.History[0].BakeStatus == rolloutv1alpha1.BakeStatusFailed {
			log.Info("Found failed bake status, checking if deployment should be blocked",
				"currentVersion", rollout.Status.History[0].Version.Tag,
				"bakeStatus", *rollout.Status.History[0].BakeStatus,
				"wantedVersion", rollout.Spec.WantedVersion,
				"hasUnblockAnnotation", rollout.Annotations != nil && rollout.Annotations["rollout.kuberik.com/unblock-failed"] == annotationTrue)

			// Check if user has requested to unblock failed deployment via annotation
			unblockRequested := false
			if rollout.Annotations != nil {
				if unblock, exists := rollout.Annotations["rollout.kuberik.com/unblock-failed"]; exists && unblock == annotationTrue {
					unblockRequested = true
				}
			}

			// Block actual deployment if no manual deployment is specified and no unblock annotation
			if !r.hasManualDeployment(&rollout) && !unblockRequested {
				log.Info("Bake status is Failed, blocking deployment but status has been updated")
				return ctrl.Result{}, nil
			} else {
				log.Info("Deployment allowed despite failed bake status",
					"hasManualDeployment", r.hasManualDeployment(&rollout),
					"unblockRequested", unblockRequested)
			}
		}

		if err := r.deployRelease(ctx, &rollout, *wantedRelease, cat); err != nil {
			var writeIssue *deployWriteIssue
			if errors.As(err, &writeIssue) {
				log.Info("Deploy refused", "reason", writeIssue.Reason, "message", writeIssue.Message)
				return ctrl.Result{RequeueAfter: writeConflictRequeueSecs * time.Second}, r.updateRolloutStatusOnError(ctx, &rollout, writeIssue.Reason, writeIssue.Message)
			}
			log.Error(err, "Failed to deploy release")
			return ctrl.Result{}, errors.Join(err, r.updateRolloutStatusOnError(ctx, &rollout, "RolloutFailed", err.Error()))
		}
	} else {
		log.Info("Wanted version already deployed, checking if requeue is needed for bake time monitoring",
			"wantedVersion", *wantedRelease,
			"currentVersion", rollout.Status.History[0].Version,
			"bakeStatus", rollout.Status.History[0].BakeStatus)

		// A force-deploy to the version that is already running has nothing to deploy, so
		// deployRelease never runs and never consumes the one-shot annotations. Clear them
		// here, otherwise the rollout stays in manual mode and skips health checks forever.
		if err := r.clearConsumedForceDeploy(ctx, &rollout, *wantedRelease); err != nil {
			log.Error(err, "Failed to clear force deploy annotations for already deployed version")
			return ctrl.Result{}, err
		}
	}

	// If this is a manual deployment with bake time configuration, ensure we requeue to monitor bake time
	// This covers both cases: when a new deployment was made and when the wanted version is already deployed
	if r.hasManualDeployment(&rollout) && r.hasBakeTimeConfiguration(&rollout) {
		log.Info("Checking if requeue is needed for manual deployment bake time monitoring",
			"hasManualDeployment", r.hasManualDeployment(&rollout),
			"hasBakeTimeConfig", r.hasBakeTimeConfiguration(&rollout))

		// Check if the current deployment is the wanted version and bake is active.
		// Accept both Deploying and InProgress: on the reconcile where handleBakeTime
		// transitions Deploying→InProgress, the refetched rollout may still show
		// Deploying due to informer cache lag — we must still schedule a requeue.
		if len(rollout.Status.History) > 0 &&
			rollout.Status.History[0].Version.Tag == *wantedRelease &&
			rollout.Status.History[0].BakeStatus != nil &&
			(*rollout.Status.History[0].BakeStatus == rolloutv1alpha1.BakeStatusInProgress ||
				*rollout.Status.History[0].BakeStatus == rolloutv1alpha1.BakeStatusDeploying) {
			requeueAfter := r.calculateRequeueTime(&rollout)
			log.Info("Manual deployment bake active, requeuing to monitor", "bakeStatus", *rollout.Status.History[0].BakeStatus, "requeueAfter", requeueAfter)
			return ctrl.Result{RequeueAfter: requeueAfter}, nil
		} else {
			log.Info("No requeue needed for manual deployment",
				"hasHistory", len(rollout.Status.History) > 0,
				"currentVersion", func() string {
					if len(rollout.Status.History) > 0 {
						return rollout.Status.History[0].Version.Tag
					}
					return "none"
				}(),
				"bakeStatus", func() string {
					if len(rollout.Status.History) > 0 && rollout.Status.History[0].BakeStatus != nil {
						return *rollout.Status.History[0].BakeStatus
					}
					return "nil"
				}())
		}
	} else if rollout.Spec.WantedVersion != nil {
		// Even if no bake time configuration, we should still requeue for wanted versions
		// to ensure we're monitoring the deployment status
		log.Info("Wanted version set but no bake time configuration, ensuring proper monitoring")
		// Return a short requeue to ensure we continue monitoring
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *RolloutReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Initialize the EventRecorder
	r.Recorder = mgr.GetEventRecorderFor("rollout-controller") //nolint:staticcheck // SA1019

	// One watch per kind in watchedKinds, each started when its CRD is served.
	// ReleaseSlice served means the catalogue can be read at all; a source kind
	// that is not served only fails Rollouts that name it.
	r.SourceReader = mgr.GetCache()
	var pending []string
	b := ctrl.NewControllerManagedBy(mgr).
		For(&rolloutv1alpha1.Rollout{})
	for _, kind := range watchedKinds() {
		if kindServed(mgr.GetRESTMapper(), kind) {
			b = b.Watches(watchObject(kind), handler.EnqueueRequestsFromMapFunc(r.findRolloutsForReleaseSource))
		} else {
			pending = append(pending, kind)
		}
	}
	r.CatalogueAvailable = kindServed(mgr.GetRESTMapper(), releasecatalogue.KindReleaseSlice)
	// Rollouts to reconcile when a kind appears after startup.
	var late chan event.GenericEvent
	if len(pending) > 0 {
		logf.Log.WithName("rollout").Info("some release-controller CRDs are not installed; Rollouts that need them report "+
			"ReleaseCatalogueUnavailable or ReleaseSourceNotFound until they are served (checked periodically, no restart needed)",
			"missing", pending)
		late = make(chan event.GenericEvent)
		b = b.WatchesRawSource(source.Channel(late, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, o client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(o)}}
			})))
	}
	c, err := b.
		Watches(
			&rolloutv1alpha1.RolloutGate{},
			handler.EnqueueRequestsFromMapFunc(r.findRolloutsForRolloutGate),
		).
		Watches(
			&rolloutv1alpha1.HealthCheck{},
			handler.EnqueueRequestsFromMapFunc(r.findRolloutsForHealthCheck),
		).
		// A policy that selects a Rollout holds its deploys until its gate exists
		// (GatePending); the policy and the namespace labels it selects by wake it.
		Watches(&rolloutv1alpha1.CooldownPolicy{}, handler.EnqueueRequestsFromMapFunc(r.rolloutsForCooldownPolicy)).
		Watches(&rolloutv1alpha1.ClusterCooldownPolicy{}, handler.EnqueueRequestsFromMapFunc(r.rolloutsForCooldownPolicy)).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.rolloutsInNamespace),
			builder.WithPredicates(namespaceLabelsChanged)).
		Named("rollout").
		Build(r)
	if err != nil {
		return err
	}
	return registerWhenKindsServed(mgr, "rollout", r.CatalogueDiscoveryInterval, pending, func(ctx context.Context, kind string) error {
		if err := c.Watch(source.Kind[client.Object](mgr.GetCache(), watchObject(kind),
			handler.EnqueueRequestsFromMapFunc(r.findRolloutsForReleaseSource))); err != nil {
			return err
		}
		if kind == releasecatalogue.KindReleaseSlice {
			r.lateCatalogue.Store(true)
		}
		// Rollouts that reported the missing kind have no event coming.
		list := &rolloutv1alpha1.RolloutList{}
		if err := mgr.GetClient().List(ctx, list); err != nil {
			return err
		}
		for i := range list.Items {
			select {
			case late <- event.GenericEvent{Object: &list.Items[i]}:
			case <-ctx.Done():
				return nil
			}
		}
		return nil
	})
}

// catalogueOn reports whether the catalogue CRDs are served: at startup or since.
func (r *RolloutReconciler) catalogueOn() bool { return r.CatalogueAvailable || r.lateCatalogue.Load() }

func getNextReleaseCandidates(releases []rolloutv1alpha1.VersionInfo, status *rolloutv1alpha1.RolloutStatus) ([]rolloutv1alpha1.VersionInfo, error) {
	// If there are no releases, return an error
	if len(releases) == 0 {
		return nil, fmt.Errorf("no releases available")
	}
	releases = slices.Clone(releases)
	slices.Reverse(releases)
	if len(status.History) > 0 {
		currentRelease := status.History[0].Version.Tag
		if latestReleaseIndex := slices.IndexFunc(releases, func(r rolloutv1alpha1.VersionInfo) bool {
			return r.Tag == currentRelease
		}); latestReleaseIndex != -1 {
			return releases[:latestReleaseIndex], nil
		} else {
			// Current release not found in available releases (e.g., old versions cleaned up)
			// A custom version may be deployed, return empty slice since we don't know how to upgrade
			return []rolloutv1alpha1.VersionInfo{}, nil
		}
	}
	return releases, nil
}

// updateRolloutStatusOnError sets a condition and updates status, returning error for early return.
func (r *RolloutReconciler) updateRolloutStatusOnError(ctx context.Context, rollout *rolloutv1alpha1.Rollout, reason, message string) error {
	meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
		Type:               rolloutv1alpha1.RolloutReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	})

	// Emit event for error
	eventType := corev1.EventTypeWarning
	eventReason := reason
	eventMessage := message
	if r.Recorder != nil {
		r.Recorder.Event(rollout, eventType, eventReason, eventMessage)
	}

	return r.Status().Update(ctx, rollout)
}

// evaluateGates lists and evaluates gates, updates rollout status, and returns filtered candidates and gatesPassing.
func (r *RolloutReconciler) evaluateGates(ctx context.Context, namespace string, rollout *rolloutv1alpha1.Rollout, releaseCandidates []rolloutv1alpha1.VersionInfo) ([]rolloutv1alpha1.VersionInfo, bool, error) {
	gateList := &rolloutv1alpha1.RolloutGateList{}
	if err := r.List(ctx, gateList, client.InNamespace(namespace)); err != nil {
		log := logf.FromContext(ctx)
		log.Error(err, "Failed to list RolloutGates")
		return nil, false, errors.Join(err, r.updateRolloutStatusOnError(ctx, rollout, "GateListFailed", err.Error()))
	}

	gateList.Items = deployGates(gateList.Items)
	requested := gateBypassOf(rollout)
	var gatedReleaseCandidates []rolloutv1alpha1.VersionInfo
	var gatesPassing bool
	var bypass *gateBypass
	rollout.Status.Gates, gatedReleaseCandidates, gatesPassing, bypass = applyGates(
		gateList.Items, rollout.Name, releaseCandidates, requested)
	bypassEnabled := bypass != nil
	if unknown := unknownBypassGates(gateList.Items, rollout.Name, requested); len(unknown) > 0 && r.Recorder != nil {
		r.Recorder.Event(rollout, corev1.EventTypeWarning, "BypassGatesUnknown",
			fmt.Sprintf("bypass-gates-only names gates this rollout does not have: %s", strings.Join(unknown, ", ")))
	}
	if requested != nil {
		log := logf.FromContext(ctx)
		switch {
		case bypassEnabled:
			log.Info("Gate bypass enabled for version", "bypassVersion", requested.version,
				"gates", bypassedGateNames(gateList.Items, rollout.Name, requested))
		case !slices.ContainsFunc(releaseCandidates, func(v rolloutv1alpha1.VersionInfo) bool { return v.Tag == requested.version }):
			log.Info("Gate bypass requested for version not in candidates, ignoring bypass", "bypassVersion", requested.version, "candidates", releaseCandidates)
		default:
			log.Info("Partial gate bypass requested but other gates hold the version", "bypassVersion", requested.version)
		}
	}

	condStatus := metav1.ConditionTrue
	condReason := "AllGatesPassing"
	condMsg := "All gates are passing"
	if len(releaseCandidates) == 0 {
		condMsg = "No release candidates are waiting; nothing to gate"
	}

	if bypassEnabled {
		condReason = "GatesBypassed"
		condMsg = fmt.Sprintf("Gates bypassed for version %s", bypass.version)
		if !bypass.all() {
			condMsg = fmt.Sprintf("Version %s allowed by %s", bypass.version, bypassDescription(gateList.Items, rollout.Name, bypass))
		}
	} else if !gatesPassing && len(releaseCandidates) > 0 {
		// A failing gate (closed schedule, passing: false) only matters while a
		// candidate waits behind it. Idle rollouts keep True/AllGatesPassing.
		condStatus = metav1.ConditionFalse
		condReason = "SomeGatesBlocking"
		condMsg = "Some gates are blocking deployment"
	}

	// Gates only fail a rollout when they hold something back. With no release
	// candidate waiting (the deployed build is already the newest) there is
	// nothing to gate, and an up-to-date rollout must not read GatesPassing=False.
	if len(releaseCandidates) > 0 && len(gatedReleaseCandidates) == 0 && gatesPassing && !bypassEnabled {
		condStatus = metav1.ConditionFalse
		condReason = "NoAllowedVersions"
		condMsg = "No release candidates are allowed by all gates"
	}

	// A cooldown policy selects this Rollout but has not written its gate yet:
	// an automatic deploy would pass an absent gate. First deploys, manual
	// deploys and bypasses are never held.
	if condStatus == metav1.ConditionTrue && !bypassEnabled && len(releaseCandidates) > 0 &&
		len(rollout.Status.History) > 0 && !r.hasManualDeployment(rollout) {
		pending, err := pendingCooldownPolicies(ctx, r.Client, rollout, gateList.Items)
		if err != nil {
			return nil, false, errors.Join(err, r.updateRolloutStatusOnError(ctx, rollout, "GateListFailed", err.Error()))
		}
		if len(pending) > 0 {
			condStatus = metav1.ConditionFalse
			condReason = reasonGatePending
			condMsg = gatePendingMessage(pending)
			gatesPassing = false
		}
	}

	meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
		Type:               rolloutv1alpha1.RolloutGatesPassing,
		Status:             condStatus,
		LastTransitionTime: metav1.Now(),
		Reason:             condReason,
		Message:            condMsg,
	})

	// Emit event for gate evaluation results
	eventType := corev1.EventTypeNormal
	if condStatus == metav1.ConditionFalse {
		eventType = corev1.EventTypeWarning
	}
	if r.Recorder != nil {
		r.Recorder.Event(rollout, eventType, condReason, condMsg)
	}

	return gatedReleaseCandidates, gatesPassing, nil
}

// buildGateSummaries evaluates gates belonging to rolloutName and returns the
// status summaries, the release candidates filtered by allowedVersions, and
// whether all gates are passing.
//
// gates is a snapshot from a List() call against the cache's indexer, which
// walks a Go map and is therefore not stable across calls even when the
// underlying gate set hasn't changed. The returned summaries are always
// sorted by gate name so that an unchanged gate set produces byte-identical
// status regardless of the order gates arrived in — otherwise every
// reconcile would write a status that differs only in order, churning
// resourceVersion and every watcher of the Rollout.
func buildGateSummaries(
	gates []rolloutv1alpha1.RolloutGate,
	rolloutName string,
	releaseCandidates []rolloutv1alpha1.VersionInfo,
	gatedReleaseCandidates []rolloutv1alpha1.VersionInfo,
	bypass *gateBypass,
) ([]rolloutv1alpha1.RolloutGateStatusSummary, []rolloutv1alpha1.VersionInfo, bool) {
	summaries := make([]rolloutv1alpha1.RolloutGateStatusSummary, 0, len(gates))
	gatesPassing := true

	for _, gate := range gates {
		if gate.Spec.RolloutRef == nil || gate.Spec.RolloutRef.Name != rolloutName {
			continue
		}
		summary := rolloutv1alpha1.RolloutGateStatusSummary{
			Name:    gate.Name,
			Passing: gate.Spec.Passing,
		}

		// A bypassed gate is still reported, but neither blocks nor filters.
		bypassed := bypass.skips(gate.Name)
		if bypassed {
			summary.Message = "Gate bypassed for version " + bypass.version
			summary.BypassGates = true
		}

		if gate.Spec.Passing != nil && !*gate.Spec.Passing {
			if !bypassed {
				summary.Message = "Gate is not passing"
				gatesPassing = false
			}
		} else if gate.Spec.AllowedVersions != nil {
			summary.AllowedVersions = *gate.Spec.AllowedVersions

			if !bypassed {
				// Filter gatedReleaseCandidates to only those in allowedVersions
				var filtered []rolloutv1alpha1.VersionInfo
				for _, r := range gatedReleaseCandidates {
					if slices.Contains(*gate.Spec.AllowedVersions, r.Tag) {
						filtered = append(filtered, r)
					}
				}
				gatedReleaseCandidates = filtered

				allowed := false
				for _, r := range releaseCandidates {
					if slices.Contains(*gate.Spec.AllowedVersions, r.Tag) {
						allowed = true
						break
					}
				}
				if !allowed {
					summary.Message = "Gate does not allow any release candidate"
				} else {
					summary.Message = "Gate is passing"
				}
			}
		} else {
			if !bypassed {
				summary.Message = "Gate is passing"
			}
		}
		summaries = append(summaries, summary)
	}

	sort.Slice(summaries, func(i, j int) bool {
		return summaries[i].Name < summaries[j].Name
	})

	return summaries, gatedReleaseCandidates, gatesPassing
}

// listHealthChecks lists all health checks matching the rollout's health check selector.
// Returns the list of health checks and an error if any.
func (r *RolloutReconciler) listHealthChecks(ctx context.Context, namespace string, rollout *rolloutv1alpha1.Rollout) ([]rolloutv1alpha1.HealthCheck, error) {
	log := logf.FromContext(ctx)

	// If no health check selector is configured, return empty list
	if rollout.Spec.HealthCheckSelector == nil || rollout.Spec.HealthCheckSelector.GetSelector() == nil {
		return []rolloutv1alpha1.HealthCheck{}, nil
	}

	selector, err := metav1.LabelSelectorAsSelector(rollout.Spec.HealthCheckSelector.GetSelector())
	if err != nil {
		log.Error(err, "Invalid healthCheckSelector")
		return nil, fmt.Errorf("invalid health check selector: %w", err)
	}

	// Determine which namespaces to search for HealthChecks
	var namespaces []string
	if rollout.Spec.HealthCheckSelector.GetNamespaceSelector() != nil {
		// Use namespace selector to find matching namespaces
		namespaceSelector, err := metav1.LabelSelectorAsSelector(rollout.Spec.HealthCheckSelector.GetNamespaceSelector())
		if err != nil {
			log.Error(err, "Invalid namespaceSelector")
			return nil, fmt.Errorf("invalid namespace selector: %w", err)
		}

		// List all namespaces and filter by selector
		namespaceList := &corev1.NamespaceList{}
		if err := r.List(ctx, namespaceList); err != nil {
			log.Error(err, "Failed to list namespaces")
			return nil, fmt.Errorf("failed to list namespaces: %w", err)
		}

		for _, ns := range namespaceList.Items {
			if namespaceSelector.Matches(labels.Set(ns.Labels)) {
				namespaces = append(namespaces, ns.Name)
			}
		}
	} else {
		// Default to same namespace as rollout
		namespaces = []string{namespace}
	}

	// Collect HealthChecks from all matching namespaces
	var allHealthChecks []rolloutv1alpha1.HealthCheck
	for _, ns := range namespaces {
		hcList := &rolloutv1alpha1.HealthCheckList{}
		if err := r.List(ctx, hcList, client.InNamespace(ns), client.MatchingLabelsSelector{Selector: selector}); err != nil {
			log.Error(err, "Failed to list HealthChecks", "namespace", ns)
			continue
		}
		allHealthChecks = append(allHealthChecks, hcList.Items...)
	}

	return allHealthChecks, nil
}

// snapshotObservations deep-copies a health check's observations so the record
// keeps the values as they were at the moment of failure.
func snapshotObservations(in []rolloutv1alpha1.HealthCheckObservation) []rolloutv1alpha1.HealthCheckObservation {
	if len(in) == 0 {
		return nil
	}
	out := make([]rolloutv1alpha1.HealthCheckObservation, len(in))
	for i := range in {
		in[i].DeepCopyInto(&out[i])
	}
	return out
}

// collectFailedHealthChecks collects all health checks that have failed after the deployment time.
// It returns health checks that have LastErrorTime after deployTime.
func (r *RolloutReconciler) collectFailedHealthChecks(allHealthChecks []rolloutv1alpha1.HealthCheck, deployTime time.Time, threshold rolloutv1alpha1.RollbackSeverity) []rolloutv1alpha1.FailedHealthCheck {
	var failedHealthChecks []rolloutv1alpha1.FailedHealthCheck

	for _, hc := range allHealthChecks {
		if hc.Status.LastErrorTime != nil && !hc.Status.LastErrorTime.Time.Before(deployTime) {
			failedHC := rolloutv1alpha1.FailedHealthCheck{
				Name:         hc.Name,
				Namespace:    hc.Namespace,
				Observations: snapshotObservations(hc.Status.Observations),
			}
			if hc.Status.Message != nil {
				failedHC.Message = hc.Status.Message
			}
			recordVerdicts(&failedHC, &hc, nil, threshold, deployTime)
			failedHealthChecks = append(failedHealthChecks, failedHC)
		}
	}

	return failedHealthChecks
}

// collectUnhealthyHealthChecks collects all health checks that are not healthy or don't meet bake start requirements.
// This is used when deploy timeout occurs before bake can start.
func (r *RolloutReconciler) collectUnhealthyHealthChecks(allHealthChecks []rolloutv1alpha1.HealthCheck, deployTime time.Time, threshold rolloutv1alpha1.RollbackSeverity) []rolloutv1alpha1.FailedHealthCheck {
	var failedHealthChecks []rolloutv1alpha1.FailedHealthCheck

	for _, hc := range allHealthChecks {
		// Check if health check is not healthy
		if hc.Status.Status != rolloutv1alpha1.HealthStatusHealthy {
			failedHC := rolloutv1alpha1.FailedHealthCheck{
				Name:         hc.Name,
				Namespace:    hc.Namespace,
				Observations: snapshotObservations(hc.Status.Observations),
			}
			if hc.Status.Message != nil {
				failedHC.Message = hc.Status.Message
			} else {
				msg := fmt.Sprintf("Status: %s", hc.Status.Status)
				failedHC.Message = &msg
			}
			// A check that is not Healthy at the deadline did not become ready.
			recordVerdicts(&failedHC, &hc, []rolloutv1alpha1.HealthCheckFailure{notReadyEntry(&hc)}, threshold, deployTime)
			failedHealthChecks = append(failedHealthChecks, failedHC)
			continue
		}

		// Check if LastChangeTime is missing or not newer than deployment time
		if hc.Status.LastChangeTime == nil {
			msg := "LastChangeTime is not set"
			failedHC := rolloutv1alpha1.FailedHealthCheck{
				Name:         hc.Name,
				Namespace:    hc.Namespace,
				Message:      &msg,
				Observations: snapshotObservations(hc.Status.Observations),
			}
			failedHealthChecks = append(failedHealthChecks, failedHC)
			continue
		}

		if !hc.Status.LastChangeTime.Time.After(deployTime) {
			msg := fmt.Sprintf("LastChangeTime (%s) is not newer than deployment time", hc.Status.LastChangeTime.Time.Format(time.RFC3339))
			failedHC := rolloutv1alpha1.FailedHealthCheck{
				Name:         hc.Name,
				Namespace:    hc.Namespace,
				Message:      &msg,
				Observations: snapshotObservations(hc.Status.Observations),
			}
			failedHealthChecks = append(failedHealthChecks, failedHC)
		}
	}

	return failedHealthChecks
}

// evaluateHealthChecks checks if health checks are healthy and returns whether deployment should proceed.
func (r *RolloutReconciler) evaluateHealthChecks(ctx context.Context, namespace string, rollout *rolloutv1alpha1.Rollout) (bool, string, error) {
	log := logf.FromContext(ctx)

	allHealthChecks, err := r.listHealthChecks(ctx, namespace, rollout)
	if err != nil {
		return false, "", err
	}

	// If no health checks found, consider them all healthy (empty set is always healthy)
	if len(allHealthChecks) == 0 {
		return true, "", nil
	}

	// Check if any health check is explicitly unhealthy
	// We only block deployment if status is explicitly Unhealthy
	// Pending or empty status is not considered blocking
	for _, hc := range allHealthChecks {
		if hc.Status.Status == rolloutv1alpha1.HealthStatusUnhealthy {
			message := fmt.Sprintf("HealthCheck '%s' in namespace '%s' is not healthy (status: %s)", hc.Name, hc.Namespace, hc.Status.Status)
			if hc.Status.Message != nil {
				message += ": " + *hc.Status.Message
			}
			log.Info("HealthCheck not healthy", "name", hc.Name, "namespace", hc.Namespace, "status", hc.Status.Status)
			return false, message, nil
		}
	}

	return true, "", nil
}

// setBakeFailureDisabledForNewDeploy sets the BakeFailureDisabled condition based on
// state at the moment a new deployment starts. The condition then persists for the
// entry's lifetime (overwritten only when the next deploy starts).
//
// Recovery-mode reasons:
//   - PreviousBakeFailed: the prior entry didn't succeed (e.g. mid-rollback).
//   - DeployedWithUnhealthyHealthChecks: manual deploy issued while any health check
//     was already Unhealthy (deploy-during-incident).
func (r *RolloutReconciler) setBakeFailureDisabledForNewDeploy(ctx context.Context, rollout *rolloutv1alpha1.Rollout, wantedRelease string, log logr.Logger) {
	cond := metav1.Condition{
		Type:               rolloutv1alpha1.RolloutBakeFailureDisabled,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             "Normal",
	}

	if len(rollout.Status.History) > 0 && rollout.Status.History[0].BakeStatus != nil &&
		*rollout.Status.History[0].BakeStatus != rolloutv1alpha1.BakeStatusSucceeded {
		cond.Status = metav1.ConditionTrue
		cond.Reason = "PreviousBakeFailed"
		cond.Message = previousBakeMessage(*rollout.Status.History[0].BakeStatus, wantedRelease)
	} else if r.hasManualDeployment(rollout) {
		hcs, err := r.listHealthChecks(ctx, rollout.Namespace, rollout)
		if err != nil {
			log.Error(err, "Failed to list health checks for recovery-mode evaluation")
		} else {
			for _, hc := range hcs {
				if hc.Status.Status == rolloutv1alpha1.HealthStatusUnhealthy {
					cond.Status = metav1.ConditionTrue
					cond.Reason = "DeployedWithUnhealthyHealthChecks"
					cond.Message = "Deployed during an active incident. Health check failures will not fail this deployment."
					break
				}
			}
		}
	}

	meta.SetStatusCondition(&rollout.Status.Conditions, cond)
}

// previousBakeMessage words the BakeFailureDisabled message for the prior entry. A
// cancelled bake was superseded by this deploy; it did not fail.
func previousBakeMessage(prev, wantedRelease string) string {
	if prev == rolloutv1alpha1.BakeStatusCancelled {
		return fmt.Sprintf("Previous deployment was superseded by version %s. Health check failures will not fail this deployment.", wantedRelease)
	}
	return "Previous deployment failed. Health check failures will not fail this deployment."
}

const readyWaitingForBakeSummary = "Waiting for health checks to become healthy before starting bake"

// refreshReadyMessageOnBakeStart replaces the stale "waiting before starting bake"
// summary in the Ready message once the bake has started.
func refreshReadyMessageOnBakeStart(rollout *rolloutv1alpha1.Rollout) {
	cond := meta.FindStatusCondition(rollout.Status.Conditions, rolloutv1alpha1.RolloutReady)
	if cond == nil || cond.Reason != "RolloutSucceeded" || !strings.HasSuffix(cond.Message, readyWaitingForBakeSummary) {
		return
	}
	cond.Message = strings.TrimSuffix(cond.Message, readyWaitingForBakeSummary) + "Bake started, monitoring for errors"
}

// setDeploymentBlockedCondition sets DeploymentBlocked based on health-check state.
// Independent of gate blocking so both blockers can surface concurrently.
func (r *RolloutReconciler) setDeploymentBlockedCondition(rollout *rolloutv1alpha1.Rollout, healthChecksHealthy bool, healthCheckMessage string) {
	cond := metav1.Condition{
		Type:               rolloutv1alpha1.RolloutDeploymentBlocked,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             "Allowed",
		Message:            "",
	}
	if r.hasManualDeployment(rollout) {
		cond.Reason = "ManualDeployment"
	} else if !healthChecksHealthy {
		cond.Status = metav1.ConditionTrue
		cond.Reason = "UnhealthyHealthChecks"
		cond.Message = healthCheckMessage
	} else {
		cond.Reason = "HealthChecksHealthy"
	}
	meta.SetStatusCondition(&rollout.Status.Conditions, cond)
}

// hasManualDeployment checks if there's a manual deployment requested (WantedVersion or force deploy)
func (r *RolloutReconciler) hasManualDeployment(rollout *rolloutv1alpha1.Rollout) bool {
	// Check for WantedVersion in spec
	if rollout.Spec.WantedVersion != nil {
		return true
	}

	// Check for force-deploy annotation
	if rollout.Annotations != nil {
		if forceDeployVersion, exists := rollout.Annotations["rollout.kuberik.com/force-deploy"]; exists && forceDeployVersion != "" {
			return true
		}
	}

	return false
}

// clearConsumedForceDeploy removes the one-shot force-deploy, deploy-message and deploy-user
// annotations when the force-deploy target equals the given (already deployed) version.
func (r *RolloutReconciler) clearConsumedForceDeploy(ctx context.Context, rollout *rolloutv1alpha1.Rollout, version string) error {
	if rollout.Annotations == nil || rollout.Annotations["rollout.kuberik.com/force-deploy"] != version {
		return nil
	}
	// Optimistic lock: a concurrent user edit of force-deploy must not be silently dropped.
	patch := client.MergeFromWithOptions(rollout.DeepCopy(), client.MergeFromWithOptimisticLock{})
	delete(rollout.Annotations, "rollout.kuberik.com/force-deploy")
	delete(rollout.Annotations, "rollout.kuberik.com/deploy-message")
	delete(rollout.Annotations, "rollout.kuberik.com/deploy-user")
	return r.Client.Patch(ctx, rollout, patch)
}

// selectWantedRelease determines the wanted release based on spec, status, and gated candidates.
func (r *RolloutReconciler) selectWantedRelease(rollout *rolloutv1alpha1.Rollout, releases, gatedReleaseCandidates []rolloutv1alpha1.VersionInfo) (*string, error) {
	// Check for WantedVersion in spec first (highest priority)
	wantedRelease := rollout.Spec.WantedVersion
	if wantedRelease != nil {
		// Allow any wantedVersion to be set - it doesn't need to be in availableReleases
		// This enables users to deploy any tag from the referenced Docker repository
		return wantedRelease, nil
	}

	// Check for force-deploy annotation second
	if rollout.Annotations != nil {
		if forceDeployVersion, exists := rollout.Annotations["rollout.kuberik.com/force-deploy"]; exists && forceDeployVersion != "" {
			// Check if the force deploy version exists in the available releases
			versionExists := false
			for _, release := range releases {
				if release.Tag == forceDeployVersion {
					versionExists = true
					break
				}
			}

			if !versionExists {
				return nil, fmt.Errorf("force deploy version %s is not in available releases", forceDeployVersion)
			}

			return &forceDeployVersion, nil
		}
	}

	// Regular release selection (lowest priority)
	if len(gatedReleaseCandidates) > 0 {
		return &gatedReleaseCandidates[0].Tag, nil
	}
	return nil, nil
}

// deployRelease finds and patches Flux resources with the wanted version.
func (r *RolloutReconciler) deployRelease(ctx context.Context, rollout *rolloutv1alpha1.Rollout, wantedRelease string, cat *catalogue, opts ...deployOpts) error {
	log := logf.FromContext(ctx)
	var opt deployOpts
	if len(opts) > 0 {
		opt = opts[0]
	}
	rollback := opt.rollback != nil

	// Refuse the whole deploy, before any write or in-memory status change, when a
	// HelmRelease, Kustomization or OCIRepository cannot be written (field conflict, bad annotation).
	if err := r.checkHelmReleaseConflicts(ctx, rollout, wantedRelease); err != nil {
		return err
	}
	if err := r.checkKustomizationConflicts(ctx, rollout, wantedRelease); err != nil {
		return err
	}
	if err := r.checkOCIRepositoryConflicts(ctx, rollout, wantedRelease); err != nil {
		return err
	}

	// Check if this deployment was done with gate bypass. A bypass is used only
	// by a deploy of the build it names; see bypassOnDeploy for clearing.
	bypass, bypassUsed, clearBypass := bypassOnDeploy(rollout, wantedRelease)
	if rollback {
		bypassUsed, clearBypass = false, false
	}
	bypassDesc := ""
	if bypassUsed {
		bypassDesc = "gate bypass"
		gates := &rolloutv1alpha1.RolloutGateList{}
		if err := r.List(ctx, gates, client.InNamespace(rollout.Namespace)); err != nil {
			log.Error(err, "Failed to list RolloutGates for the bypass record")
		} else {
			bypassDesc = bypassDescription(deployGates(gates.Items), rollout.Name, bypass)
		}
		log.Info("Deployment using gate bypass", "bypassVersion", bypass.version, "bypass", bypassDesc)
	}

	// Check if this deployment was done with force deploy
	forceDeployUsed := false
	if !rollback && rollout.Annotations != nil {
		if forceDeploy, exists := rollout.Annotations["rollout.kuberik.com/force-deploy"]; exists && forceDeploy != "" {
			// Only consider force deploy as "used" if the deployed version matches the force deploy version
			if forceDeploy == wantedRelease {
				forceDeployUsed = true
				log.Info("Deployment using force deploy", "forceDeployVersion", forceDeploy)
			}
		}
	}

	// Check if this deployment was done with failed bake unblock
	unblockUsed := false
	if !rollback && rollout.Annotations != nil {
		if unblock, exists := rollout.Annotations["rollout.kuberik.com/unblock-failed"]; exists && unblock == annotationTrue {
			unblockUsed = true
			log.Info("Deployment using failed bake unblock")
		}
	}

	// Cancel any existing pending or in-progress bake before starting new deployment
	if len(rollout.Status.History) > 0 && rollout.Status.History[0].BakeStatus != nil {
		currentBakeStatus := *rollout.Status.History[0].BakeStatus
		if currentBakeStatus == rolloutv1alpha1.BakeStatusDeploying || currentBakeStatus == rolloutv1alpha1.BakeStatusInProgress {
			log.Info("Cancelling existing bake due to new deployment", "previousVersion", rollout.Status.History[0].Version, "previousStatus", currentBakeStatus)
			rollout.Status.History[0].BakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusCancelled)
			rollout.Status.History[0].BakeStatusMessage = k8sptr.To("Bake cancelled due to new deployment.")
			rollout.Status.History[0].BakeEndTime = &metav1.Time{Time: r.now()}
			// Update the message to reflect the cancellation
			cancelledMessage := fmt.Sprintf("Deployment cancelled due to new deployment of version %s", wantedRelease)
			rollout.Status.History[0].Message = &cancelledMessage

			// Emit event for bake time cancellation
			if r.Recorder != nil {
				r.Recorder.Event(rollout, corev1.EventTypeNormal, "BakeTimeCancelled", fmt.Sprintf("Bake time cancelled due to new deployment of version %s", wantedRelease))
			}
		}
	}

	// Find and patch OCIRepositories
	if err := r.patchOCIRepositories(ctx, rollout, wantedRelease); err != nil {
		log.Error(err, "Failed to patch OCIRepositories")
		return err
	}

	// Find and patch Kustomizations
	if err := r.patchKustomizations(ctx, rollout, wantedRelease); err != nil {
		log.Error(err, "Failed to patch Kustomizations")
		return err
	}

	// Find and patch HelmReleases
	if err := r.patchHelmReleases(ctx, rollout, wantedRelease); err != nil {
		log.Error(err, "Failed to patch HelmReleases")
		return err
	}

	// Clear the bypass annotations after deployment
	if clearBypass {
		if rollout.Annotations == nil {
			rollout.Annotations = make(map[string]string)
		}
		clearGateBypass(rollout)
		log.Info("Cleared gate bypass annotations after deployment")
	}

	// Always set bake status and start time
	var bakeStatus, bakeStatusMsg *string

	// Determine initial bake status based on configuration
	if !r.hasBakeTimeConfiguration(rollout) {
		// No bake time configuration - mark as succeeded immediately
		bakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusSucceeded)
		bakeStatusMsg = k8sptr.To("No bake time configured, deployment completed immediately.")
	} else {
		// Bake time configured - initially set to Deploying until healthchecks are healthy
		// BakeStartTime will be set later when healthchecks become healthy and bake actually starts
		bakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusDeploying)
		bakeStatusMsg = k8sptr.To("Waiting for health checks to become healthy before starting bake.")

		// Emit event for bake time start
		if r.Recorder != nil {
			r.Recorder.Event(rollout, corev1.EventTypeNormal, "BakeTimeDeploying", "Bake time deploying, waiting for health checks to become healthy before starting bake.")
		}
	}

	// Generate deployment message
	deploymentMessage := r.generateDeploymentMessage(rollout, bypassDesc, forceDeployUsed, unblockUsed)

	// Extract triggered by information
	triggeredBy := r.extractTriggeredByInfo(rollout, r.hasManualDeployment(rollout))
	deployKind := deployKindOf(rollback, rollout.Spec.WantedVersion != nil, forceDeployUsed, unblockUsed, bypassUsed)
	var rollbackOf *int64
	if rollback {
		deploymentMessage = rollbackMessage(opt.rollback)
		triggeredBy = &rolloutv1alpha1.TriggeredByInfo{Kind: "System", Name: "rollout-controller"}
		rollbackOf = k8sptr.To(opt.rollback.failedID)
	}

	// Version info for the wanted release: catalogue, then history, else the bare tag.
	versionInfo := r.versionInfoForDeploy(rollout, cat, wantedRelease)

	// Set BakeFailureDisabled before creating the new entry so it can read the current
	// (about-to-become-previous) entry's BakeStatus. Persists for the entry's lifetime.
	r.setBakeFailureDisabledForNewDeploy(ctx, rollout, wantedRelease, log)

	// A partial bypass (bypass-gates-only) leaves the other gates, approval
	// gates included, in force, so their approval is still recorded.
	var approval *rolloutv1alpha1.ApprovalRecord
	if !rollback {
		approval = r.approvalRecordForDeploy(ctx, rollout, wantedRelease, bypassUsed && bypass.all())
	}

	nextID := r.getNextHistoryID(rollout)
	now := metav1.Time{Time: r.now()}
	rollout.Status.History = append([]rolloutv1alpha1.DeploymentHistoryEntry{{
		ID:                k8sptr.To(nextID),
		Version:           versionInfo,
		Timestamp:         now,
		Message:           &deploymentMessage,
		TriggeredBy:       triggeredBy,
		Approval:          approval,
		DeployKind:        deployKind,
		RollbackOf:        rollbackOf,
		AutoRollback:      rollbackSelectionOf(opt.rollback),
		BakeStatus:        bakeStatus,
		BakeStatusMessage: bakeStatusMsg,
		BakeStartTime:     nil, // Will be set when healthchecks become healthy
		BakeEndTime:       nil, // Will be set when bake completes (succeeds, fails, or times out)
	}}, rollout.Status.History...)
	// A new deploy ends the evaluation made for the build before it.
	rollout.Status.AutoRollback = nil
	// Limit history size if specified
	versionHistoryLimit := int32(10) // default value
	if rollout.Spec.VersionHistoryLimit != nil {
		versionHistoryLimit = *rollout.Spec.VersionHistoryLimit
	}
	rollout.Status.History = trimHistory(rollout.Status.History, int(versionHistoryLimit))

	// Update the condition message to reflect if gates were bypassed
	conditionMessage := fmt.Sprintf("Release deployed successfully. %s", r.getBakeStatusSummary(rollout))
	if bypassUsed {
		conditionMessage = fmt.Sprintf("Release deployed successfully with %s. %s", bypassDesc, r.getBakeStatusSummary(rollout))
	}
	if unblockUsed {
		conditionMessage = fmt.Sprintf("Release deployed successfully with failed bake unblock. %s", r.getBakeStatusSummary(rollout))
	}
	// If both were used, combine the messages
	if bypassUsed && unblockUsed {
		conditionMessage = fmt.Sprintf("Release deployed successfully with %s and failed bake unblock. %s", bypassDesc, r.getBakeStatusSummary(rollout))
	}

	meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
		Type:               rolloutv1alpha1.RolloutReady,
		Status:             metav1.ConditionTrue,
		LastTransitionTime: metav1.Now(),
		Reason:             "RolloutSucceeded",
		Message:            conditionMessage,
	})

	// A deploy ends the decision about the previous failed build; a rollback
	// records its own.
	if rollback {
		r.recordRollback(rollout, opt.rollback, wantedRelease)
	} else {
		meta.RemoveStatusCondition(&rollout.Status.Conditions, rolloutv1alpha1.RolloutAutoRollback)
	}

	// Emit event for successful deployment
	eventType := corev1.EventTypeNormal
	eventReason := "DeploymentSucceeded"
	eventMessage := fmt.Sprintf("Successfully deployed version %s", wantedRelease)
	if bypassUsed {
		eventMessage += " (with " + bypassDesc + ")"
	}
	if unblockUsed {
		eventMessage += " (with failed bake unblock)"
	}
	if r.Recorder != nil {
		r.Recorder.Event(rollout, eventType, eventReason, eventMessage)
	}

	if err := r.refreshCandidatesAfterDeploy(ctx, rollout, cat); err != nil {
		return err
	}

	// Update the status first
	if err := r.Status().Update(ctx, rollout); err != nil {
		return err
	}

	// Clear the bypass annotations on the object too
	if clearBypass {
		// Create a patch to only update the annotations
		patch := client.MergeFrom(rollout.DeepCopy())
		rollout.Annotations[annotationBypassGates] = ""
		clearGateBypass(rollout)

		if err := r.Client.Patch(ctx, rollout, patch); err != nil {
			log.Error(err, "Failed to patch rollout to clear bypass annotation")
			return err
		}
	}

	// If unblock was used, also update the metadata to clear the annotation
	if unblockUsed {
		// Create a patch to only update the annotations
		patch := client.MergeFrom(rollout.DeepCopy())
		delete(rollout.Annotations, "rollout.kuberik.com/unblock-failed")

		if err := r.Client.Patch(ctx, rollout, patch); err != nil {
			log.Error(err, "Failed to patch rollout to clear unblock annotation")
			return err
		}
	}

	// Clear annotations based on deployment type
	if forceDeployUsed {
		// Clear both force-deploy, deploy-message, and deploy-user annotations when force deploy was used
		// Optimistic lock: a concurrent user edit of force-deploy must not be silently dropped.
		// On conflict the reconcile requeues and the already-deployed branch clears it.
		patch := client.MergeFromWithOptions(rollout.DeepCopy(), client.MergeFromWithOptimisticLock{})
		delete(rollout.Annotations, "rollout.kuberik.com/force-deploy")
		delete(rollout.Annotations, "rollout.kuberik.com/deploy-message")
		delete(rollout.Annotations, "rollout.kuberik.com/deploy-user")

		if err := r.Client.Patch(ctx, rollout, patch); err != nil {
			log.Error(err, "Failed to patch rollout to clear force deploy annotations")
			return err
		}
	} else if rollout.Annotations != nil {
		// Clear the one-shot deploy-message/deploy-user intent annotations after any
		// deployment, not just manual ones. They are consumed by this deployment; an
		// automatic deploy only runs when no manual intent (WantedVersion/force-deploy)
		// exists, so any deploy-user/deploy-message still set at that point is stale
		// (e.g. left over from clearing a version pin). Leaving them set would
		// misattribute or mislabel subsequent automatic deployments.
		_, hasMessage := rollout.Annotations["rollout.kuberik.com/deploy-message"]
		_, hasUser := rollout.Annotations["rollout.kuberik.com/deploy-user"]
		if hasMessage || hasUser {
			patch := client.MergeFrom(rollout.DeepCopy())
			delete(rollout.Annotations, "rollout.kuberik.com/deploy-message")
			delete(rollout.Annotations, "rollout.kuberik.com/deploy-user")

			if err := r.Client.Patch(ctx, rollout, patch); err != nil {
				log.Error(err, "Failed to patch rollout to clear deploy-message and deploy-user annotations")
				return err
			}
		}
	}

	return nil
}

// holdForDeferredFailures keeps the bake as it is while the RolloutTests of hc
// get time to report, and says so on the history entry and the AutoRollback
// condition. The wait is anchored on that condition's transition time, which
// does not move while the hold lasts (a stale one from before errorCutoff is
// dropped), and is only used with automatic rollback on: without it the
// verdicts decide nothing. It reports whether it is holding, and writes only on
// a change.
func (r *RolloutReconciler) holdForDeferredFailures(ctx context.Context, rollout *rolloutv1alpha1.Rollout, hc *rolloutv1alpha1.HealthCheck, errorCutoff, now time.Time) (bool, ctrl.Result, error) {
	c := meta.FindStatusCondition(rollout.Status.Conditions, rolloutv1alpha1.RolloutAutoRollback)
	waiting := c != nil && c.Reason == autoRollbackWaiting
	if waiting && c.LastTransitionTime.Time.Before(errorCutoff) {
		meta.RemoveStatusCondition(&rollout.Status.Conditions, rolloutv1alpha1.RolloutAutoRollback)
		waiting = false
	}
	started := now
	if waiting {
		started = c.LastTransitionTime.Time
	}
	left := started.Add(deferredFailureGrace).Sub(now)
	if left <= 0 {
		return false, ctrl.Result{}, nil
	}

	msg := deferredFailureWaitMessage(hc)
	entry := &rollout.Status.History[0]
	changed := !waiting
	if entry.BakeStatusMessage == nil || *entry.BakeStatusMessage != msg {
		entry.BakeStatusMessage = &msg
		changed = true
	}
	if !waiting {
		meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
			Type: rolloutv1alpha1.RolloutAutoRollback, Status: metav1.ConditionUnknown, Reason: autoRollbackWaiting,
			LastTransitionTime: metav1.NewTime(now),
			Message:            "Waiting for the RolloutTests of HealthCheck " + hc.Namespace + "/" + hc.Name + " to report before deciding whether to roll back.",
		})
	}
	if changed {
		if err := r.Status().Update(ctx, rollout); err != nil {
			return true, ctrl.Result{}, err
		}
	}
	return true, ctrl.Result{RequeueAfter: min(max(left, time.Second), deferredFailureRequeue)}, nil
}

func (r *RolloutReconciler) handleBakeTime(ctx context.Context, namespace string, rollout *rolloutv1alpha1.Rollout) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	now := r.now()

	if len(rollout.Status.History) == 0 {
		return ctrl.Result{}, fmt.Errorf("no deployment history found")
	}

	currentEntry := &rollout.Status.History[0]
	// Handle both Deploying and InProgress statuses
	if currentEntry.BakeStatus == nil {
		return ctrl.Result{}, nil
	}
	bakeStatus := *currentEntry.BakeStatus
	if bakeStatus != rolloutv1alpha1.BakeStatusDeploying && bakeStatus != rolloutv1alpha1.BakeStatusInProgress {
		return ctrl.Result{}, nil
	}

	deployTime := currentEntry.Timestamp.Time

	// errorCutoff is the later of the deployment time and any retry timestamp.
	// Health check LastErrorTime values are now actual condition timestamps, so comparing
	// against the retry time (not just deploy time) correctly ignores pre-retry failures.
	errorCutoff := deployTime
	if currentEntry.LastRetryTimestamp != nil && currentEntry.LastRetryTimestamp.Time.After(errorCutoff) {
		errorCutoff = currentEntry.LastRetryTimestamp.Time
	}

	// Check health checks to determine if bake can start
	allHealthChecks, err := r.listHealthChecks(ctx, namespace, rollout)
	if err != nil {
		log.Error(err, "Failed to list health checks")
		return ctrl.Result{}, r.updateRolloutStatusOnError(ctx, rollout, "HealthCheckListFailed", err.Error())
	}

	// Check deployTimeout - if bake hasn't started within deployTimeout, mark as failed
	// But only if the previous entry was successful (or doesn't exist)
	if rollout.Spec.DeployTimeout != nil && currentEntry.BakeStartTime == nil {
		// Bake hasn't started yet - check if deployTimeout has been exceeded.
		// Use errorCutoff (max of deployTime and lastRetryTimestamp) so a retry
		// gets a fresh timeout window instead of inheriting the original deadline.
		if now.After(errorCutoff.Add(rollout.Spec.DeployTimeout.Duration)) {
			// Recovery mode (BakeFailureDisabled=True, set at deploy start) suppresses failure.
			shouldFail := !meta.IsStatusConditionTrue(rollout.Status.Conditions, rolloutv1alpha1.RolloutBakeFailureDisabled)
			if !shouldFail {
				log.Info("Rollout is in recovery mode (BakeFailureDisabled=True); not failing despite deploy timeout")
			}

			if shouldFail {
				log.Info("Deploy timeout reached before bake could start, marking rollout as failed")
				currentEntry.BakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusFailed)
				currentEntry.BakeStatusMessage = k8sptr.To("Deploy timeout reached before bake could start (health checks did not become healthy in time).")
				currentEntry.BakeEndTime = &metav1.Time{Time: now}

				// Collect unhealthy health checks that prevented bake from starting.
				// errorCutoff excludes pre-retry stale failures from the record.
				currentEntry.FailedHealthChecks = r.collectUnhealthyHealthChecks(allHealthChecks, errorCutoff, rollbackThreshold(rollout))

				meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
					Type:               rolloutv1alpha1.RolloutReady,
					Status:             metav1.ConditionFalse,
					LastTransitionTime: metav1.Now(),
					Reason:             reasonBakeTimeFailed,
					Message:            "Deploy timeout reached before bake could start (health checks did not become healthy in time).",
				})

				// Emit event for deploy timeout
				if r.Recorder != nil {
					r.Recorder.Event(rollout, corev1.EventTypeWarning, reasonBakeTimeFailed, "Deploy timeout reached before bake could start (health checks did not become healthy in time).")
				}

				return ctrl.Result{}, r.Status().Update(ctx, rollout)
			}
		}
	}

	// Check if any health check has reported an error after the error cutoff.
	// LastErrorTime carries the actual failure condition timestamp, so comparing against
	// errorCutoff (max of deployTime and retryTime) naturally ignores pre-retry failures.
	healthCheckError := false
	if len(allHealthChecks) > 0 {
		for _, hc := range allHealthChecks {
			if hc.Status.LastErrorTime != nil && !hc.Status.LastErrorTime.Time.Before(errorCutoff) {
				healthCheckError = true
				log.Info("HealthCheck error detected after deployment", "name", hc.Name, "namespace", hc.Namespace, "lastErrorTime", hc.Status.LastErrorTime, "errorCutoff", errorCutoff)
				break
			}
		}
	}

	// If a health check error is detected, mark as failed unless the rollout is in
	// recovery mode (BakeFailureDisabled=True, set at deploy start).
	if healthCheckError {
		shouldFail := !meta.IsStatusConditionTrue(rollout.Status.Conditions, rolloutv1alpha1.RolloutBakeFailureDisabled)
		if !shouldFail {
			log.Info("Rollout is in recovery mode (BakeFailureDisabled=True); not failing despite health check error")
		}

		// A check that is Unhealthy only because its failures are left to the
		// RolloutTests gets a short grace for them to report: the record is frozen
		// at the first failed pass, and without their entries the tests' rollback
		// switch could not decide.
		if shouldFail && autoRollbackEnabled(rollout) {
			if hc := deferredFailureCheck(allHealthChecks, errorCutoff); hc != nil {
				if hold, res, err := r.holdForDeferredFailures(ctx, rollout, hc, errorCutoff, now); hold || err != nil {
					return res, err
				}
			}
		}

		if shouldFail {
			log.Info("Health check error detected, marking rollout as failed")
			currentEntry.BakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusFailed)
			errorMsg := "A HealthCheck reported an error after deployment."
			if currentEntry.BakeStartTime != nil {
				errorMsg = "A HealthCheck reported an error after bake started."
			}
			currentEntry.BakeStatusMessage = &errorMsg
			currentEntry.BakeEndTime = &metav1.Time{Time: now}

			// Collect all failed health checks with their messages
			currentEntry.FailedHealthChecks = r.collectFailedHealthChecks(allHealthChecks, errorCutoff, rollbackThreshold(rollout))

			meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
				Type:               rolloutv1alpha1.RolloutReady,
				Status:             metav1.ConditionFalse,
				LastTransitionTime: metav1.Now(),
				Reason:             reasonBakeTimeFailed,
				Message:            errorMsg,
			})

			// Emit event for bake time failure
			if r.Recorder != nil {
				r.Recorder.Event(rollout, corev1.EventTypeWarning, reasonBakeTimeFailed, errorMsg)
			}

			err := r.Status().Update(ctx, rollout)
			if err != nil {
				log.Error(err, "Failed to update rollout status")
				return ctrl.Result{}, err
			}
			return ctrl.Result{}, nil
		}
	}

	if c := meta.FindStatusCondition(rollout.Status.Conditions, rolloutv1alpha1.RolloutAutoRollback); c != nil && c.Reason == autoRollbackWaiting {
		meta.RemoveStatusCondition(&rollout.Status.Conditions, rolloutv1alpha1.RolloutAutoRollback)
		if err := r.Status().Update(ctx, rollout); err != nil {
			return ctrl.Result{}, err
		}
		currentEntry = &rollout.Status.History[0]
	}

	// Check if all healthchecks are healthy and LastChangeTime is newer than deployment time
	canStartBake := true

	if len(allHealthChecks) > 0 {
		for _, hc := range allHealthChecks {
			// Check if health check is healthy
			if hc.Status.Status != rolloutv1alpha1.HealthStatusHealthy {
				canStartBake = false
				log.Info("HealthCheck not healthy", "name", hc.Name, "namespace", hc.Namespace, "status", hc.Status.Status)
				break
			}

			// Check if LastChangeTime is newer than deployment time
			if hc.Status.LastChangeTime == nil {
				canStartBake = false
				log.Info("HealthCheck has no LastChangeTime", "name", hc.Name, "namespace", hc.Namespace)
				break
			}

			if hc.Status.LastChangeTime.Time.Before(errorCutoff) {
				canStartBake = false
				log.Info("HealthCheck LastChangeTime is not newer than error cutoff", "name", hc.Name, "namespace", hc.Namespace, "lastChangeTime", hc.Status.LastChangeTime.Time, "errorCutoff", errorCutoff)
				break
			}
		}
	} else {
		// If no health checks found, consider them healthy (empty set is always healthy)
		canStartBake = true
	}

	// If bake hasn't started yet, try to start it if conditions are met
	if currentEntry.BakeStartTime == nil {
		if canStartBake {
			// All healthchecks are healthy and LastChangeTime is newer than deployment time - start bake
			log.Info("All health checks are healthy, starting bake")
			currentEntry.BakeStartTime = &metav1.Time{Time: now}
			// Transition from Deploying to InProgress when bake actually starts
			currentEntry.BakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusInProgress)
			bakeStartMsg := "Bake started, monitoring for errors."
			currentEntry.BakeStatusMessage = &bakeStartMsg

			// Emit event for bake time start
			if r.Recorder != nil {
				r.Recorder.Event(rollout, corev1.EventTypeNormal, "BakeTimeStarted", "Bake time started, monitoring for errors.")
			}

			// Update status and continue to check bake completion
			if err := r.Status().Update(ctx, rollout); err != nil {
				log.Error(err, "Failed to update rollout status")
				return ctrl.Result{}, err
			}
			// The update refreshed rollout from the server response; re-point at the live entry.
			currentEntry = &rollout.Status.History[0]
		} else {
			log.Info("Waiting for health checks to become healthy before starting bake")
			// Calculate requeue time based on deployTimeout if set
			var requeueAfter time.Duration
			if rollout.Spec.DeployTimeout != nil {
				deployTime := currentEntry.Timestamp.Time
				requeueAfter = deployTime.Add(rollout.Spec.DeployTimeout.Duration).Sub(now)
				if requeueAfter <= 0 {
					requeueAfter = 1 * time.Second
				}
			} else {
				requeueAfter = 10 * time.Second
			}
			return ctrl.Result{RequeueAfter: requeueAfter}, nil
		}
	}

	// Bake has started. The bake succeeds only when every selected health check
	// is Healthy at the end; the bake clock does not run while any check is not Healthy.
	var notHealthy *rolloutv1alpha1.HealthCheck
	for i := range allHealthChecks {
		if allHealthChecks[i].Status.Status != rolloutv1alpha1.HealthStatusHealthy {
			notHealthy = &allHealthChecks[i]
			break
		}
	}

	if notHealthy != nil {
		holdMsg := fmt.Sprintf("Bake paused: waiting for health check %s/%s to be Healthy (%s).",
			notHealthy.Namespace, notHealthy.Name, notHealthy.Status.Status)
		changed := false
		if currentEntry.BakeHoldStartTime == nil {
			currentEntry.BakeHoldStartTime = &metav1.Time{Time: now}
			changed = true
		}
		if currentEntry.BakeStatusMessage == nil || *currentEntry.BakeStatusMessage != holdMsg {
			currentEntry.BakeStatusMessage = &holdMsg
			changed = true
		}

		// deployTimeout bounds how long the bake clock may stay stopped.
		if rollout.Spec.DeployTimeout != nil {
			deadline := currentEntry.BakeHoldStartTime.Time.Add(rollout.Spec.DeployTimeout.Duration)
			if !now.Before(deadline) {
				if meta.IsStatusConditionTrue(rollout.Status.Conditions, rolloutv1alpha1.RolloutBakeFailureDisabled) {
					log.Info("Rollout is in recovery mode (BakeFailureDisabled=True); not failing despite bake hold exceeding deploy timeout")
				} else {
					log.Info("Health checks not Healthy within deployTimeout during bake, marking rollout as failed")
					failMsg := "Health checks were not Healthy within deployTimeout during bake."
					currentEntry.BakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusFailed)
					currentEntry.BakeStatusMessage = &failMsg
					currentEntry.BakeEndTime = &metav1.Time{Time: now}
					currentEntry.FailedHealthChecks = r.collectUnhealthyHealthChecks(allHealthChecks, errorCutoff, rollbackThreshold(rollout))
					meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
						Type:               rolloutv1alpha1.RolloutReady,
						Status:             metav1.ConditionFalse,
						LastTransitionTime: metav1.Now(),
						Reason:             reasonBakeTimeFailed,
						Message:            failMsg,
					})
					if r.Recorder != nil {
						r.Recorder.Event(rollout, corev1.EventTypeWarning, reasonBakeTimeFailed, failMsg)
					}
					return ctrl.Result{}, r.Status().Update(ctx, rollout)
				}
			}
		}

		if changed {
			if err := r.Status().Update(ctx, rollout); err != nil {
				log.Error(err, "Failed to update rollout status")
				return ctrl.Result{}, err
			}
		}
		requeueAfter := r.calculateRequeueTime(rollout)
		log.Info("Bake paused, waiting for health checks to be Healthy", "requeueAfter", requeueAfter)
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}

	// All selected checks are Healthy: resume the clock if it was stopped.
	if currentEntry.BakeHoldStartTime != nil {
		held := now.Sub(currentEntry.BakeHoldStartTime.Time)
		if held < 0 {
			held = 0
		}
		total := held
		if currentEntry.BakeHeldDuration != nil {
			total += currentEntry.BakeHeldDuration.Duration
		}
		currentEntry.BakeHeldDuration = &metav1.Duration{Duration: total}
		currentEntry.BakeHoldStartTime = nil
		resumeMsg := "Bake started, monitoring for errors."
		currentEntry.BakeStatusMessage = &resumeMsg
		if err := r.Status().Update(ctx, rollout); err != nil {
			log.Error(err, "Failed to update rollout status")
			return ctrl.Result{}, err
		}
		// The update refreshed rollout from the server response; re-point at the live entry.
		currentEntry = &rollout.Status.History[0]
	}

	// Check if bake time has elapsed without errors
	if rollout.Spec.BakeTime != nil {
		if effectiveBakeElapsed(currentEntry, now) >= rollout.Spec.BakeTime.Duration {
			// Bake time completed without errors - mark as succeeded
			log.Info("Bake time completed successfully")
			currentEntry.BakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusSucceeded)
			currentEntry.BakeStatusMessage = k8sptr.To("Bake time completed successfully (no errors within bake time).")
			currentEntry.BakeEndTime = &metav1.Time{Time: now}

			meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
				Type:               rolloutv1alpha1.RolloutReady,
				Status:             metav1.ConditionTrue,
				LastTransitionTime: metav1.Now(),
				Reason:             reasonBakeTimePassed,
				Message:            "Bake time completed successfully (no errors within bake time).",
			})

			// Emit event for successful bake time
			if r.Recorder != nil {
				r.Recorder.Event(rollout, corev1.EventTypeNormal, reasonBakeTimePassed, "Bake time completed successfully (no errors within bake time).")
			}

			return ctrl.Result{}, r.Status().Update(ctx, rollout)
		}
	} else {
		// No bake time configured - all checks are Healthy, so mark as succeeded
		log.Info("No bake time configured, marking as succeeded")
		currentEntry.BakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusSucceeded)
		currentEntry.BakeStatusMessage = k8sptr.To("Bake completed (no bake time configured).")
		currentEntry.BakeEndTime = &metav1.Time{Time: now}

		meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
			Type:               rolloutv1alpha1.RolloutReady,
			Status:             metav1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
			Reason:             reasonBakeTimePassed,
			Message:            "Bake completed (no bake time configured).",
		})

		return ctrl.Result{}, r.Status().Update(ctx, rollout)
	}

	// Still waiting for bake time to complete - calculate requeue time
	requeueAfter := r.calculateRequeueTime(rollout)

	log.Info("Bake time in progress, waiting", "requeueAfter", requeueAfter)
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// effectiveBakeElapsed is the time the bake clock has actually run: elapsed since
// the bake started minus every period it was held (including a hold in progress).
func effectiveBakeElapsed(entry *rolloutv1alpha1.DeploymentHistoryEntry, now time.Time) time.Duration {
	if entry.BakeStartTime == nil {
		return 0
	}
	elapsed := now.Sub(entry.BakeStartTime.Time)
	if entry.BakeHeldDuration != nil {
		elapsed -= entry.BakeHeldDuration.Duration
	}
	if entry.BakeHoldStartTime != nil {
		elapsed -= now.Sub(entry.BakeHoldStartTime.Time)
	}
	return elapsed
}

// calculateRequeueTime calculates the appropriate requeue time based on bake time configuration
func (r *RolloutReconciler) calculateRequeueTime(rollout *rolloutv1alpha1.Rollout) time.Duration {
	if len(rollout.Status.History) == 0 {
		// Fallback to default requeue interval
		return 10 * time.Second
	}

	currentEntry := &rollout.Status.History[0]
	now := r.now()

	// If bake hasn't started yet, calculate based on deployTimeout
	if currentEntry.BakeStartTime == nil {
		if rollout.Spec.DeployTimeout != nil {
			requeueAfter := currentEntry.Timestamp.Time.Add(rollout.Spec.DeployTimeout.Duration).Sub(now) / 10
			if requeueAfter <= 0 {
				return 1 * time.Second
			}
			return requeueAfter
		}
		return 10 * time.Second
	}

	// Bake is held: poll for recovery, but wake in time for the deployTimeout deadline.
	if currentEntry.BakeHoldStartTime != nil {
		requeueAfter := 10 * time.Second
		if rollout.Spec.DeployTimeout != nil {
			untilDeadline := currentEntry.BakeHoldStartTime.Time.Add(rollout.Spec.DeployTimeout.Duration).Sub(now)
			if untilDeadline < requeueAfter {
				requeueAfter = untilDeadline
			}
		}
		if requeueAfter <= 0 {
			// Past the deadline in recovery mode: failure is suppressed, so poll slowly.
			if meta.IsStatusConditionTrue(rollout.Status.Conditions, rolloutv1alpha1.RolloutBakeFailureDisabled) {
				return 30 * time.Second
			}
			return 1 * time.Second
		}
		return requeueAfter
	}

	// Bake has started - calculate based on the remaining effective bake time
	if rollout.Spec.BakeTime != nil {
		requeueAfter := rollout.Spec.BakeTime.Duration - effectiveBakeElapsed(currentEntry, now)
		if requeueAfter <= 0 {
			return 1 * time.Second
		}
		return requeueAfter
	}

	// Default requeue interval
	return 10 * time.Second
}

func (r *RolloutReconciler) now() time.Time {
	if r.Clock != nil {
		return r.Clock.Now()
	}
	return time.Now()
}

// handleRetryAnnotation processes the rollout.kuberik.com/retry annotation.
// It resets the most recent history entry from Failed back to Deploying, records
// LastRetryTimestamp so downstream controllers (health checks, kruise step gates)
// can distinguish stale from fresh failures, and clears the annotation.
// The annotation value is opaque — domain-specific retry directives (e.g. skip
// failed RolloutTests) live as separate annotations owned by their respective
// controllers and keyed off LastRetryTimestamp.
// No-op unless BakeStatus is Failed and the annotation is present — double-retry
// attempts during an in-flight retry are therefore idempotent.
func (r *RolloutReconciler) handleRetryAnnotation(ctx context.Context, rollout *rolloutv1alpha1.Rollout, log logr.Logger) error {
	if rollout.Annotations == nil {
		return nil
	}
	if _, hasAnnotation := rollout.Annotations[rolloutv1alpha1.RetryAnnotation]; !hasAnnotation {
		return nil
	}

	clearAnnotation := func() error {
		patchBase := rollout.DeepCopy()
		delete(rollout.Annotations, rolloutv1alpha1.RetryAnnotation)
		return r.Client.Patch(ctx, rollout, client.MergeFrom(patchBase))
	}

	if len(rollout.Status.History) == 0 {
		return clearAnnotation()
	}

	current := &rollout.Status.History[0]
	if current.BakeStatus == nil || *current.BakeStatus != rolloutv1alpha1.BakeStatusFailed {
		log.Info("Retry annotation ignored; BakeStatus not Failed",
			"bakeStatus", k8sptr.Deref(current.BakeStatus, ""))
		return clearAnnotation()
	}

	now := metav1.Time{Time: r.now()}
	deploying := rolloutv1alpha1.BakeStatusDeploying
	current.LastRetryTimestamp = &now
	current.BakeStatus = &deploying
	current.BakeStatusMessage = nil
	current.BakeStartTime = nil
	current.BakeHoldStartTime = nil
	current.BakeHeldDuration = nil
	current.BakeEndTime = nil
	current.FailedHealthChecks = nil

	if err := r.Client.Status().Update(ctx, rollout); err != nil {
		return fmt.Errorf("failed to reset bake status for retry: %w", err)
	}

	if err := clearAnnotation(); err != nil {
		return fmt.Errorf("failed to clear retry annotation: %w", err)
	}

	if r.Recorder != nil {
		r.Recorder.Event(rollout, corev1.EventTypeNormal, "RetryRequested",
			fmt.Sprintf("Retry requested; bake status reset at %s", now.Format(time.RFC3339)))
	}
	log.Info("Processed retry annotation; bake status reset to Deploying",
		"lastRetryTimestamp", now.Format(time.RFC3339))
	return nil
}

// hasBakeTimeConfiguration checks if the rollout has any bake time related configuration
func (r *RolloutReconciler) hasBakeTimeConfiguration(rollout *rolloutv1alpha1.Rollout) bool {
	return rollout.Spec.BakeTime != nil ||
		rollout.Spec.DeployTimeout != nil ||
		rollout.Spec.HealthCheckSelector != nil
}

// getNextHistoryID calculates the next auto-incrementing ID for a new history entry
// It checks the most recent entry (index 0) and increments its ID, or returns 1 if there's no history or no ID
func (r *RolloutReconciler) getNextHistoryID(rollout *rolloutv1alpha1.Rollout) int64 {
	if len(rollout.Status.History) == 0 {
		return 1
	}
	// History is ordered with newest first, so check the first entry
	lastEntry := rollout.Status.History[0]
	if lastEntry.ID != nil {
		return *lastEntry.ID + 1
	}
	return 1
}

// approvalRecordForDeploy returns the record of the RolloutApproval that let the
// deployed tag through an approval gate, or nil. It is nil when gates were bypassed,
// when no gate on the Rollout is owned by an ApprovalPolicy or ClusterApprovalPolicy,
// and when no approval exists. With several approvals for the tag, the oldest wins
// (creationTimestamp, then name). Lookup failures are logged and leave the record
// empty: history must not block a deploy.
func (r *RolloutReconciler) approvalRecordForDeploy(ctx context.Context, rollout *rolloutv1alpha1.Rollout, tag string, bypassUsed bool) *rolloutv1alpha1.ApprovalRecord {
	if bypassUsed {
		return nil
	}
	log := logf.FromContext(ctx)
	gates := &rolloutv1alpha1.RolloutGateList{}
	if err := r.List(ctx, gates, client.InNamespace(rollout.Namespace)); err != nil {
		log.Error(err, "Failed to list RolloutGates for approval record")
		return nil
	}
	policyOwned := false
	for i := range gates.Items {
		g := &gates.Items[i]
		if g.Spec.RolloutRef == nil || g.Spec.RolloutRef.Name != rollout.Name {
			continue
		}
		for _, o := range g.OwnerReferences {
			if (o.Kind == "ApprovalPolicy" || o.Kind == "ClusterApprovalPolicy") && o.APIVersion == rolloutv1alpha1.GroupVersion.String() {
				policyOwned = true
			}
		}
	}
	if !policyOwned {
		return nil
	}
	approvals := &rolloutv1alpha1.RolloutApprovalList{}
	if err := r.List(ctx, approvals, client.InNamespace(rollout.Namespace)); err != nil {
		log.Error(err, "Failed to list RolloutApprovals for approval record")
		return nil
	}
	var oldest *rolloutv1alpha1.RolloutApproval
	for i := range approvals.Items {
		a := &approvals.Items[i]
		if a.Spec.RolloutRef.Name != rollout.Name || a.Spec.Version != tag {
			continue
		}
		if oldest == nil || a.CreationTimestamp.Before(&oldest.CreationTimestamp) ||
			(a.CreationTimestamp.Equal(&oldest.CreationTimestamp) && a.Name < oldest.Name) {
			oldest = a
		}
	}
	if oldest == nil {
		return nil
	}
	return &rolloutv1alpha1.ApprovalRecord{Name: oldest.Name, By: oldest.Annotations["approval.kuberik.com/by"]}
}

// extractTriggeredByInfo extracts triggered by information from annotations.
// A deployment is only attributed to a User when it is an actual manual deployment
// (WantedVersion or force-deploy). The deploy-user annotation is a one-shot intent
// set by the dashboard; it can linger after non-deploying actions such as clearing a
// version pin. Reading it unconditionally previously misattributed subsequent
// automatic deployments to whoever last set the annotation, so automatic deployments
// are always reported as System regardless of any stale deploy-user annotation.
func (r *RolloutReconciler) extractTriggeredByInfo(rollout *rolloutv1alpha1.Rollout, isManualDeployment bool) *rolloutv1alpha1.TriggeredByInfo {
	if isManualDeployment && rollout.Annotations != nil {
		if userName, exists := rollout.Annotations["rollout.kuberik.com/deploy-user"]; exists && userName != "" {
			return &rolloutv1alpha1.TriggeredByInfo{
				Kind: "User",
				Name: userName,
			}
		}
	}

	// Automatic deployment (or no user annotation) - system-triggered.
	return &rolloutv1alpha1.TriggeredByInfo{
		Kind: "System",
		Name: "rollout-controller",
	}
}

// generateDeploymentMessage creates a descriptive message for a deployment history entry
// bypassDesc is the bypassDescription of a used bypass, empty when none was used.
func (r *RolloutReconciler) generateDeploymentMessage(rollout *rolloutv1alpha1.Rollout, bypassDesc string, forceDeployUsed, unblockUsed bool) string {
	var messageParts []string

	// Determine deployment type
	if r.hasManualDeployment(rollout) {
		// Check if user provided a custom message via annotation
		if rollout.Annotations != nil {
			if customMessage, exists := rollout.Annotations["rollout.kuberik.com/deploy-message"]; exists && customMessage != "" {
				return customMessage
			}
		}
		messageParts = append(messageParts, "Manual deployment")
	} else {
		messageParts = append(messageParts, "Automatic deployment")
	}

	// Add force deploy information
	if forceDeployUsed {
		messageParts = append(messageParts, "with force deploy")
	}

	// Add gate bypass information
	if bypassDesc != "" {
		messageParts = append(messageParts, "with "+bypassDesc)
	}

	// Add failed bake unblock information
	if unblockUsed {
		messageParts = append(messageParts, "with failed bake unblock")
	}

	return strings.Join(messageParts, ", ")
}

// ... existing code ...
func (r *RolloutReconciler) getBakeStatusSummary(rollout *rolloutv1alpha1.Rollout) string {
	if len(rollout.Status.History) == 0 {
		return "No deployment history"
	}

	entry := rollout.Status.History[0]
	if entry.BakeStatus == nil {
		return "No bake status"
	}

	switch *entry.BakeStatus {
	case rolloutv1alpha1.BakeStatusDeploying:
		return readyWaitingForBakeSummary
	case rolloutv1alpha1.BakeStatusInProgress:
		if entry.BakeStartTime != nil {
			if entry.BakeHoldStartTime != nil {
				return "Bake paused, waiting for health checks to be Healthy"
			}
			elapsed := effectiveBakeElapsed(&entry, time.Now())
			if rollout.Spec.BakeTime != nil {
				remaining := rollout.Spec.BakeTime.Duration - elapsed
				if remaining > 0 {
					return fmt.Sprintf("Baking in progress, %v remaining", remaining.Round(time.Second))
				}
			}
			return "Baking in progress, monitoring for errors"
		}
		panic("BakeStartTime should be set for InProgress status")
	case rolloutv1alpha1.BakeStatusSucceeded:
		return "Bake completed successfully"
	case rolloutv1alpha1.BakeStatusFailed:
		if entry.BakeStatusMessage != nil {
			return fmt.Sprintf("Bake failed: %s", *entry.BakeStatusMessage)
		}
		return "Bake failed"
	case rolloutv1alpha1.BakeStatusCancelled:
		if entry.BakeStatusMessage != nil {
			return fmt.Sprintf("Bake cancelled: %s", *entry.BakeStatusMessage)
		}
		return "Bake cancelled"
	default:
		return fmt.Sprintf("Unknown bake status: %s", *entry.BakeStatus)
	}
}

// resetFailedBakeStatus resets the bake status of a failed rollout to allow retry
func (r *RolloutReconciler) resetFailedBakeStatus(ctx context.Context, rollout *rolloutv1alpha1.Rollout) error {
	if len(rollout.Status.History) == 0 {
		return fmt.Errorf("no deployment history found")
	}

	currentEntry := &rollout.Status.History[0]
	if currentEntry.BakeStatus == nil || *currentEntry.BakeStatus != rolloutv1alpha1.BakeStatusFailed {
		return nil // Nothing to reset
	}

	// Reset to in progress and update start time
	currentEntry.BakeStatus = k8sptr.To(rolloutv1alpha1.BakeStatusInProgress)
	currentEntry.BakeStatusMessage = k8sptr.To("Bake time reset, retrying deployment.")
	currentEntry.BakeStartTime = &metav1.Time{Time: r.now()}
	currentEntry.BakeHoldStartTime = nil
	currentEntry.BakeHeldDuration = nil
	currentEntry.BakeEndTime = nil

	meta.SetStatusCondition(&rollout.Status.Conditions, metav1.Condition{
		Type:               rolloutv1alpha1.RolloutReady,
		Status:             metav1.ConditionFalse,
		LastTransitionTime: metav1.Now(),
		Reason:             "BakeTimeRetrying",
		Message:            "Bake time reset, retrying deployment.",
	})

	return r.Status().Update(ctx, rollout)
}

// findRolloutsForRolloutGate finds all rollouts that reference the given RolloutGate.
func (r *RolloutReconciler) findRolloutsForRolloutGate(ctx context.Context, obj client.Object) []reconcile.Request {
	rolloutGate, ok := obj.(*rolloutv1alpha1.RolloutGate)
	if !ok {
		return nil
	}

	// If the gate doesn't have a rollout reference, return empty
	if rolloutGate.Spec.RolloutRef == nil {
		return nil
	}

	// Return a single request for the referenced rollout
	return []reconcile.Request{
		{
			NamespacedName: client.ObjectKey{
				Namespace: rolloutGate.Namespace,
				Name:      rolloutGate.Spec.RolloutRef.Name,
			},
		},
	}
}

// findRolloutsForHealthCheck finds all rollouts that reference the given HealthCheck.
func (r *RolloutReconciler) findRolloutsForHealthCheck(ctx context.Context, obj client.Object) []reconcile.Request {
	healthCheck, ok := obj.(*rolloutv1alpha1.HealthCheck)
	if !ok {
		return nil
	}

	// List all rollouts in all namespaces to check for HealthCheck selectors
	rolloutList := &rolloutv1alpha1.RolloutList{}
	if err := r.List(ctx, rolloutList); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for _, rollout := range rolloutList.Items {
		// Check if this rollout references the HealthCheck via label selector
		if rollout.Spec.HealthCheckSelector != nil && rollout.Spec.HealthCheckSelector.GetSelector() != nil && (rollout.Spec.BakeTime != nil || rollout.Spec.DeployTimeout != nil) {
			selector, err := metav1.LabelSelectorAsSelector(rollout.Spec.HealthCheckSelector.GetSelector())
			if err != nil {
				continue // Skip invalid selectors
			}

			// Check if the HealthCheck matches the selector
			if selector.Matches(labels.Set(healthCheck.Labels)) {
				// Check if the HealthCheck's namespace matches the namespace selector
				var namespaceMatches bool
				if rollout.Spec.HealthCheckSelector.GetNamespaceSelector() != nil {
					namespaceSelector, err := metav1.LabelSelectorAsSelector(rollout.Spec.HealthCheckSelector.GetNamespaceSelector())
					if err != nil {
						continue // Skip invalid namespace selectors
					}

					// Get the namespace object to check its labels
					namespace := &corev1.Namespace{}
					if err := r.Get(ctx, client.ObjectKey{Name: healthCheck.Namespace}, namespace); err != nil {
						continue // Skip if namespace not found
					}

					namespaceMatches = namespaceSelector.Matches(labels.Set(namespace.Labels))
				} else {
					// No namespace selector specified, only match if in same namespace
					namespaceMatches = (rollout.Namespace == healthCheck.Namespace)
				}

				if namespaceMatches {
					requests = append(requests, reconcile.Request{
						NamespacedName: client.ObjectKey{
							Namespace: rollout.Namespace,
							Name:      rollout.Name,
						},
					})
				}
			}
		}
	}

	return requests
}
