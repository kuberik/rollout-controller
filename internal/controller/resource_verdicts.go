package controller

import (
	"fmt"

	"github.com/fluxcd/cli-utils/pkg/kstatus/status"
	"github.com/fluxcd/cli-utils/pkg/object"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/kuberik/rollout-controller/pkg/healthcheck/observation"
)

// resourceVerdicts collects what kstatus says about a set of objects: the
// kustomization check walks its inventory with it, the kstatus provider walks
// the objects its target selects. Current objects leave no trace.
type resourceVerdicts struct {
	// unhealthy and pending hold one "ns/name (message)" entry per object.
	unhealthy []string
	pending   []string
	// latestErrorTime is the newest failure condition time of the failed objects.
	latestErrorTime *metav1.Time
	// observations has one row per object that is not Current.
	observations []observation.Observation
}

// add records one object's kstatus result.
func (v *resourceVerdicts) add(obj *unstructured.Unstructured, id object.ObjMetadata, result *status.Result, now metav1.Time) {
	failed := func(msg string) {
		v.unhealthy = append(v.unhealthy, fmt.Sprintf("%s/%s (%s)", id.Namespace, id.Name, msg))
		v.observations = append(v.observations, resourceObservation(obj, id, result.Message, true, now))
		if t := getFailureConditionTime(obj); t != nil && (v.latestErrorTime == nil || t.Time.After(v.latestErrorTime.Time)) {
			v.latestErrorTime = t
		}
	}
	// A Kruise Rollout the step gate stalled because the kuberik Rollout itself failed
	// is already explained: the Rollout's own failure is the record. It is no error
	// source, gives no error time and no failure entry, whenever it is read.
	if result.Status == status.FailedStatus && obj.GroupVersionKind().Group == groupKruiseRollout && obj.GetKind() == kindRollout &&
		conditionReason(obj, "Stalled") == reasonRolloutFailed {
		v.pending = append(v.pending, fmt.Sprintf("%s/%s (stalled: the Rollout failed)", id.Namespace, id.Name))
		v.observations = append(v.observations, resourceObservation(obj, id, "stalled because the Rollout failed", false, now))
		return
	}
	switch result.Status {
	case status.CurrentStatus:
		// Resource is healthy
	case status.InProgressStatus:
		v.pending = append(v.pending, fmt.Sprintf("%s/%s (%s)", id.Namespace, id.Name, result.Message))
		v.observations = append(v.observations, resourceObservation(obj, id, result.Message, false, now))
	case status.FailedStatus:
		failed(result.Message)
	case status.TerminatingStatus:
		v.pending = append(v.pending, fmt.Sprintf("%s/%s (terminating)", id.Namespace, id.Name))
		v.observations = append(v.observations, resourceObservation(obj, id, "terminating", false, now))
	default:
		failed(fmt.Sprintf("%s: %s", result.Status, result.Message))
	}
}
