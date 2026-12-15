package controller

import (
	"context"
	"time"

	"k8s.io/client-go/discovery"
	ctrl "sigs.k8s.io/controller-runtime"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/kuberik/rollout-controller/internal/releasecatalogue"
)

// DefaultCatalogueDiscoveryInterval is how often a controller that started
// without the release-controller CRDs asks the API server whether they are
// served now.
const DefaultCatalogueDiscoveryInterval = 30 * time.Second

// servedKinds returns the kuberik.com/v1alpha1 kinds the API server serves.
func servedKinds(dc discovery.ServerResourcesInterface) map[string]bool {
	found := map[string]bool{}
	list, err := dc.ServerResourcesForGroupVersion(releasecatalogue.GroupVersion.String())
	if err != nil || list == nil {
		return found
	}
	for _, r := range list.APIResources {
		found[r.Kind] = true
	}
	return found
}

// registerWhenKindsServed adds a runnable that polls discovery every interval
// and calls register for each of the pending kinds as soon as its CRD is served
// (a failed register is retried on the next poll; a kind registers once). It
// returns when every pending kind is registered. It is how a controller that
// started before a CRD was installed (release-controller, or one source kind
// of it) picks the kind up without a restart: each source kind has its own
// informer, started when its CRD appears. Until then a Rollout reports
// ReleaseCatalogueUnavailable (no slices) or ReleaseSourceNotFound naming the
// missing CRD.
func registerWhenKindsServed(mgr ctrl.Manager, name string, interval time.Duration, pending []string, register func(ctx context.Context, kind string) error) error {
	if len(pending) == 0 {
		return nil
	}
	if interval <= 0 {
		interval = DefaultCatalogueDiscoveryInterval
	}
	dc, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		return err
	}
	log := logf.Log.WithName(name)
	return mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		t := time.NewTicker(interval)
		defer t.Stop()
		watches := newWatchSet()
		for {
			served := servedKinds(dc)
			left := pending[:0:0]
			for _, kind := range pending {
				if !served[kind] {
					left = append(left, kind)
					continue
				}
				if err := watches.ensure(kind, func() error { return register(ctx, kind) }); err != nil {
					log.Error(err, "kuberik.com kind is served but its watch could not be registered; will retry", "kind", kind)
					left = append(left, kind)
					continue
				}
				log.Info("kuberik.com kind is now served; watch registered", "kind", kind)
			}
			pending = left
			if len(pending) == 0 {
				return nil
			}
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
			}
		}
	}))
}

// watchSet remembers which watches are already registered, so a retry after a
// partial failure registers only the missing ones (a second Watch on the same
// kind would deliver every event twice).
type watchSet struct{ done map[string]bool }

func newWatchSet() *watchSet { return &watchSet{done: map[string]bool{}} }

// ensure runs add unless name was already registered successfully.
func (w *watchSet) ensure(name string, add func() error) error {
	if w.done[name] {
		return nil
	}
	if err := add(); err != nil {
		return err
	}
	w.done[name] = true
	return nil
}
