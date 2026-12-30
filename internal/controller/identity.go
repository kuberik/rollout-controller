package controller

// What a check observes: the identity members each provider hands to
// bake.Observe. A change that adds a member restarts the bake clock when the check is
// Healthy again; one that only removes a member does not.
//
//   - A Pod: its UID and the sum of its containers' restart counts (init containers
//     included). A restart is a real change: the pod ran again.
//   - A workload (anything with spec.template: Deployment, StatefulSet, DaemonSet,
//     ReplicaSet, a Kruise CloneSet): its UID and a hash of spec.template. A scale
//     (spec.replicas, which moves metadata.generation) is not a change; a new template
//     (what runs) is.
//   - Any other kind: its UID and metadata.generation.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// podRestarts is the sum of restartCount over the containers and init containers.
func podRestarts(pod *unstructured.Unstructured) int64 {
	var n int64
	for _, field := range []string{fieldContainerStatuses, fieldInitContainerStatuses} {
		cs, _, _ := unstructured.NestedSlice(pod.Object, "status", field)
		for _, c := range cs {
			m, _ := c.(map[string]interface{})
			r, _, _ := unstructured.NestedInt64(m, "restartCount")
			n += r
		}
	}
	return n
}

// templateHash is a short hash of spec.template; ok is false for an object without one.
func templateHash(u *unstructured.Unstructured) (string, bool) {
	t, found, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "template")
	if !found {
		return "", false
	}
	b, err := json.Marshal(t) // map keys are sorted: deterministic
	if err != nil {
		return "", false
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:6]), true
}

// objectIdentity is the member a selected or walked object contributes.
func objectIdentity(u *unstructured.Unstructured) string {
	id := string(u.GetUID())
	gk := u.GroupVersionKind().GroupKind()
	switch {
	case gk.Group == "" && gk.Kind == kindPod:
		return id + "/r" + strconv.FormatInt(podRestarts(u), 10)
	}
	if h, ok := templateHash(u); ok {
		return id + "/t" + h
	}
	return id + "/g" + strconv.FormatInt(u.GetGeneration(), 10)
}

// workloadIdentity is the member a walked inventory object contributes: only workloads
// (an object with spec.template). Other kinds are not in the Kustomization's identity: a
// Kruise Rollout's generation moves when the step gate lets a step go.
func workloadIdentity(u *unstructured.Unstructured) (string, bool) {
	h, ok := templateHash(u)
	if !ok {
		return "", false
	}
	return string(u.GetUID()) + "/t" + h, true
}

// idCollector gathers the identities of the objects the Kustomization walk reads. It is
// incomplete when any object could not be read, in which case the check passes no
// identity for that write (a transient error must not look like a leave and a join).
type idCollector struct {
	members    []string
	incomplete bool
	ready      readyTimes // when the walked objects became ready (readytime.go)
	notReady   bool       // the walk read the objects and an inventory object is not ready
}

type collectorCtxKey struct{}

func withCollector(ctx context.Context, c *idCollector) context.Context {
	return context.WithValue(ctx, collectorCtxKey{}, c)
}

func collectorFrom(ctx context.Context) *idCollector {
	c, _ := ctx.Value(collectorCtxKey{}).(*idCollector)
	return c
}

// Names the health providers match on.
const (
	kindPod                    = "Pod"
	kindDeployment             = "Deployment"
	kindRollout                = "Rollout"
	groupApps                  = "apps"
	condTrue                   = "True"
	phasePending               = "Pending"
	fieldContainerStatuses     = "containerStatuses"
	fieldInitContainerStatuses = "initContainerStatuses"
)
