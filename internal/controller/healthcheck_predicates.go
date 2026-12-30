package controller

import (
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// ignoreLastEvaluatedOnly drops HealthCheck updates in which nothing but
// status.lastEvaluatedTime changed: such an update carries no new information
// for any watcher of the HealthCheck, or for the provider itself.
var ignoreLastEvaluatedOnly = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldHC, ok1 := e.ObjectOld.(*rolloutv1alpha1.HealthCheck)
		newHC, ok2 := e.ObjectNew.(*rolloutv1alpha1.HealthCheck)
		if !ok1 || !ok2 {
			return true
		}
		return !onlyLastEvaluatedChanged(oldHC, newHC)
	},
}

// healthCheckChanges is the option for builders that watch HealthChecks.
func healthCheckChanges() builder.Predicates {
	return builder.WithPredicates(ignoreLastEvaluatedOnly)
}

func onlyLastEvaluatedChanged(oldHC, newHC *rolloutv1alpha1.HealthCheck) bool {
	o, n := oldHC.DeepCopy(), newHC.DeepCopy()
	o.Status.LastEvaluatedTime, n.Status.LastEvaluatedTime = nil, nil
	// Everything but the resource version and managed fields, which move with every write.
	o.ResourceVersion, n.ResourceVersion = "", ""
	o.ManagedFields, n.ManagedFields = nil, nil
	return equality.Semantic.DeepEqual(o, n)
}
