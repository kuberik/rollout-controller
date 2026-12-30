package controller

import (
	k8sptr "k8s.io/utils/ptr"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

// readerOf is who the Rollout is when it judges a check: its identity and the attempt it
// is in. history[0].attempt rises in deployRelease (every deploy: automatic, wanted, pinned, forced,
// AutoRollback, recovery mode) and in handleRetryAnnotation (every retry), in the same update as the
// entry, and nowhere else starts an attempt. The Rollout writes nothing on the checks: the generic
// HealthCheckReconciler resets them for it.
func readerOf(rollout *rolloutv1alpha1.Rollout) *bake.Reader {
	if len(rollout.Status.History) == 0 {
		return nil
	}
	h := rollout.Status.History[0]
	return &bake.Reader{Namespace: rollout.Namespace, Name: rollout.Name, DeploymentID: k8sptr.Deref(h.ID, 0), Attempt: h.Attempt}
}
