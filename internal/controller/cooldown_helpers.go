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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/internal/releasecatalogue"
)

const (
	// LabelCooldownPolicyName, LabelCooldownPolicyNamespace and
	// LabelCooldownPolicyKind identify the policy that owns a cooldown gate.
	// The namespace label is omitted for a ClusterCooldownPolicy.
	LabelCooldownPolicyName      = "gate.kuberik.com/cooldown-policy-name"
	LabelCooldownPolicyNamespace = "gate.kuberik.com/cooldown-policy-namespace"
	LabelCooldownPolicyKind      = "gate.kuberik.com/cooldown-policy-kind"

	cooldownPolicyKind        = "CooldownPolicy"
	clusterCooldownPolicyKind = "ClusterCooldownPolicy"

	cooldownDefaultPrettyName = "Cooldown"

	cooldownReasonCatalogueUnavailable = "CatalogueUnavailable"
	reasonGatePending                  = "GatePending"

	// maxGateNameLen is the longest metadata.name a RolloutGate may have.
	maxGateNameLen = 63
)

// cooldownTarget is what the shared sync needs to know about a policy,
// whichever kind it is.
type cooldownTarget struct {
	obj  client.Object
	kind string
	// namespace is the policy's namespace; empty for a cluster policy.
	namespace         string
	rolloutSelector   labels.Selector
	namespaceSelector labels.Selector
	minAge            time.Duration
}

func (t *cooldownTarget) cluster() bool { return t.kind == clusterCooldownPolicyKind }

func (t *cooldownTarget) rolloutKey(ns, name string) string {
	if t.cluster() {
		return ns + "/" + name
	}
	return name
}

func (t *cooldownTarget) gateLabels(rolloutName string) map[string]string {
	l := map[string]string{
		LabelCooldownPolicyName: t.obj.GetName(),
		LabelCooldownPolicyKind: t.kind,
		LabelRolloutName:        rolloutName,
	}
	if t.namespace != "" {
		l[LabelCooldownPolicyNamespace] = t.namespace
	}
	return l
}

func (t *cooldownTarget) policyLabels() map[string]string {
	l := t.gateLabels("")
	delete(l, LabelRolloutName)
	return l
}

// cooldownGateName is the deterministic name of the gate a policy writes for a
// Rollout: a readable prefix plus 5 hex characters of a hash of
// kind/namespace/policy/rollout, so two policies never collide and the name
// survives recreation. The prefix is truncated to keep the name valid.
func cooldownGateName(kind, policyNamespace, policy, rollout string) string {
	sum := sha256.Sum256([]byte(kind + "/" + policyNamespace + "/" + policy + "/" + rollout))
	hash := hex.EncodeToString(sum[:])[:5]
	prefix := "cooldown"
	if kind == clusterCooldownPolicyKind {
		prefix = "cluster-cooldown"
	}
	base := prefix + "-" + policy + "-" + rollout
	if max := maxGateNameLen - len(hash) - 1; len(base) > max {
		base = strings.TrimRight(base[:max], "-.")
	}
	return base + "-" + hash
}

func (t *cooldownTarget) gateName(rolloutName string) string {
	return cooldownGateName(t.kind, t.namespace, t.obj.GetName(), rolloutName)
}

// --- the clock and the decision ------------------------------------------

// ageStart is when the release's age starts: its created time when it was in
// the source's first listing, else the later of created and when the
// catalogue first saw it, so a publisher cannot backdate a new release.
func (c *catalogue) ageStart(tag string) time.Time {
	created := c.createdAt[tag].Time
	if c.preexisting[tag] {
		return created
	}
	if fs := c.firstSeen[tag].Time; fs.After(created) {
		return fs
	}
	return created
}

type cooldownDecision struct {
	// allowed is every candidate that is old enough, sorted; never nil.
	allowed []string
	// message describes the newest held release and nextChangeAt is when the
	// earliest held release opens (the requeue time, never written to the API);
	// empty and nil when nothing is held.
	message      string
	nextChangeAt *time.Time
}

// decideCooldown applies minAge to the Rollout's own candidates (the releases
// after the deployed one, or all of them when it has no history).
func decideCooldown(cat *catalogue, status *rolloutv1alpha1.RolloutStatus, now time.Time, minAge time.Duration) cooldownDecision {
	d := cooldownDecision{allowed: []string{}}
	cands, err := cat.candidatesAfter(status)
	if err != nil {
		return d
	}
	type held struct {
		tag          string
		start, opens time.Time
	}
	var pending []held // newest first, only those newer than the newest allowed
	foundAllowed := false
	for _, v := range cands { // newest first
		start := cat.ageStart(v.Tag)
		opens := start.Add(minAge)
		if !opens.After(now) {
			d.allowed = append(d.allowed, v.Tag)
			foundAllowed = true
			continue
		}
		if !foundAllowed {
			pending = append(pending, held{tag: v.Tag, start: start, opens: opens})
		}
	}
	sort.Strings(d.allowed)
	if len(pending) == 0 {
		return d
	}
	earliest := pending[0].opens
	for _, h := range pending[1:] {
		if h.opens.Before(earliest) {
			earliest = h.opens
		}
	}
	// A whole second, never early: the API stores seconds.
	next := earliest.Truncate(time.Second)
	if next.Before(earliest) {
		next = next.Add(time.Second)
	}
	d.nextChangeAt = &next
	newest := pending[0]
	d.message = fmt.Sprintf("%s opens %s (%s cooldown)",
		newest.tag, newest.opens.UTC().Format("Jan 2 15:04 UTC"), hyphenatedMinAge(minAge))
	return d
}

func plural(n int64, unit string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", unit)
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// humanAge rounds an age down to its largest whole unit.
func humanAge(d time.Duration) string {
	switch {
	case d >= 24*time.Hour:
		return plural(int64(d/(24*time.Hour)), "day")
	case d >= time.Hour:
		return plural(int64(d/time.Hour), "hour")
	case d >= time.Minute:
		return plural(int64(d/time.Minute), "minute")
	}
	return "less than a minute"
}

// humanMinAge writes minAge in days or hours when it is a whole number of
// them, else as a Go duration.
func humanMinAge(d time.Duration) string {
	switch {
	case d%(24*time.Hour) == 0:
		return plural(int64(d/(24*time.Hour)), "day")
	case d%time.Hour == 0:
		return plural(int64(d/time.Hour), "hour")
	case d%time.Minute == 0:
		return plural(int64(d/time.Minute), "minute")
	}
	return d.String()
}

// hyphenatedMinAge is humanMinAge as a compound modifier: "7-day", "36-hour";
// a Go duration such as "1m30s" stays as it is.
func hyphenatedMinAge(d time.Duration) string {
	f := strings.Fields(humanMinAge(d))
	if len(f) != 2 {
		return strings.Join(f, " ")
	}
	return f[0] + "-" + strings.TrimSuffix(f[1], "s")
}

// --- reading the catalogue -----------------------------------------------

// cooldownCatalogue tracks whether the release-controller CRDs are served, the
// way RolloutReconciler does: at startup, or since (late registration).
type cooldownCatalogue struct {
	// CatalogueAvailable is set when ReleaseSource and ReleaseSlice are
	// installed at startup (SetupWithManager detects it).
	CatalogueAvailable bool
	// CatalogueDiscoveryInterval is how often discovery is polled when they
	// were not (default 30s).
	CatalogueDiscoveryInterval time.Duration
	lateCatalogue              atomic.Bool
}

func (c *cooldownCatalogue) on() bool { return c.CatalogueAvailable || c.lateCatalogue.Load() }

// loadCatalogue returns the merged catalogue of the Rollout's ReleaseSource;
// ok is false when it cannot be read (not referenced, not served, missing, not
// Ready, or empty).
func loadCatalogue(ctx context.Context, c client.Reader, served bool, ro *rolloutv1alpha1.Rollout) (cat *catalogue, ok bool, err error) {
	if !served || ro.Spec.ReleaseSourceRef == nil || ro.Spec.ReleaseSourceRef.Name == "" {
		return nil, false, nil
	}
	res, err := resolveSource(ctx, c, ro.Namespace, ro.Spec.ReleaseSourceRef)
	if err != nil {
		return nil, false, err
	}
	if res.reason != "" {
		return nil, false, nil
	}
	slices, err := listSlices(ctx, c, ro.Namespace, res.src.kind, ro.Spec.ReleaseSourceRef.Name)
	if err != nil {
		return nil, false, err
	}
	cat = mergeSlices(slices)
	return cat, len(cat.releases) > 0, nil
}

// --- the sync ------------------------------------------------------------

// cooldownSyncResult is what one policy reconcile learned.
type cooldownSyncResult struct {
	matched []string
	// unavailable lists the Rollouts whose catalogue could not be read.
	unavailable []string
	// requeueAfter is the time to the earliest nextChangeAt; 0 for none.
	requeueAfter time.Duration
}

// syncCooldownGates keeps one RolloutGate per (policy, matched Rollout) and
// deletes the policy's gates for Rollouts that no longer match. Failures on one
// Rollout do not stop the others; they are joined into the returned error.
func syncCooldownGates(ctx context.Context, c client.Client, scheme *runtime.Scheme, clock Clock, served bool, t *cooldownTarget) (cooldownSyncResult, error) {
	var res cooldownSyncResult
	rollouts, err := listSelectedRollouts(ctx, c, t.namespace, t.rolloutSelector, t.namespaceSelector)
	if err != nil {
		return res, err
	}
	ownerRef, err := makeOwnerReference(t.obj, scheme)
	if err != nil {
		return res, err
	}

	gateOpts := []client.ListOption{client.MatchingLabels(t.policyLabels())}
	if !t.cluster() {
		gateOpts = append(gateOpts, client.InNamespace(t.namespace))
	}
	gateList := &rolloutv1alpha1.RolloutGateList{}
	if err := c.List(ctx, gateList, gateOpts...); err != nil {
		return res, fmt.Errorf("list cooldown gates: %w", err)
	}
	existing := map[client.ObjectKey]*rolloutv1alpha1.RolloutGate{}
	for i := range gateList.Items {
		g := &gateList.Items[i]
		existing[client.ObjectKeyFromObject(g)] = g
	}

	now := clock.Now()
	var errs []error
	wanted := map[client.ObjectKey]bool{}
	for i := range rollouts {
		ro := &rollouts[i]
		key := client.ObjectKey{Namespace: ro.Namespace, Name: t.gateName(ro.Name)}
		wanted[key] = true
		label := t.rolloutKey(ro.Namespace, ro.Name)
		res.matched = append(res.matched, label)

		cat, ok, err := loadCatalogue(ctx, c, served, ro)
		if err != nil {
			errs = append(errs, fmt.Errorf("rollout %s: %w", label, err))
			continue
		}
		gate := existing[key]
		var dec cooldownDecision
		switch {
		case ok:
			dec = decideCooldown(cat, &ro.Status, now, t.minAge)
		case gate != nil && gate.Spec.AllowedVersions != nil:
			// Keep the last decision: listed releases stay allowed, new ones are
			// not listed and so stay held.
			dec = cooldownDecision{allowed: *gate.Spec.AllowedVersions}
			if d := gate.Annotations[annotationGateDescription]; d != t.idleDescription() {
				dec.message = d
			}
			res.unavailable = append(res.unavailable, label)
		default:
			dec = cooldownDecision{allowed: []string{}}
			res.unavailable = append(res.unavailable, label)
		}
		if ok && dec.nextChangeAt != nil {
			if d := dec.nextChangeAt.Sub(now); res.requeueAfter == 0 || d < res.requeueAfter {
				res.requeueAfter = d
			}
		}
		if err := t.syncGate(ctx, c, ro, ownerRef, key, gate, dec); err != nil {
			errs = append(errs, fmt.Errorf("rollout %s: %w", label, err))
		}
	}

	for key, g := range existing {
		if wanted[key] {
			continue
		}
		if err := c.Delete(ctx, g); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete gate %s/%s: %w", g.Namespace, g.Name, err))
		}
	}

	sort.Strings(res.matched)
	sort.Strings(res.unavailable)
	if res.requeueAfter != 0 && res.requeueAfter < time.Second {
		res.requeueAfter = time.Second
	}
	return res, errors.Join(errs...)
}

// idleDescription is the gate's description while nothing is held: the
// policy's own description annotation, else a static sentence.
func (t *cooldownTarget) idleDescription() string {
	if v, ok := t.obj.GetAnnotations()[annotationGateDescription]; ok && v != "" {
		return v
	}
	return fmt.Sprintf("Holds new releases until they are %s old.", humanMinAge(t.minAge))
}

// syncGate creates or repairs the gate for one Rollout; it writes only when
// something differs, so an unchanged reconcile leaves resourceVersion alone.
func (t *cooldownTarget) syncGate(ctx context.Context, c client.Client, ro *rolloutv1alpha1.Rollout,
	ownerRef metav1.OwnerReference, key client.ObjectKey, gate *rolloutv1alpha1.RolloutGate, dec cooldownDecision) error {

	pretty := cooldownDefaultPrettyName
	if v, ok := t.obj.GetAnnotations()[annotationGatePrettyName]; ok {
		pretty = v
	}
	apply := func(g *rolloutv1alpha1.RolloutGate) {
		if g.Labels == nil {
			g.Labels = map[string]string{}
		}
		for k, v := range t.gateLabels(ro.Name) {
			g.Labels[k] = v
		}
		if g.Annotations == nil {
			g.Annotations = map[string]string{}
		}
		g.Annotations[annotationGatePrettyName] = pretty
		if dec.message != "" {
			g.Annotations[annotationGateDescription] = dec.message
		} else {
			g.Annotations[annotationGateDescription] = t.idleDescription()
		}
		setControllerOwnerRef(g, ownerRef)
		passing := true
		allowed := dec.allowed
		g.Spec.RolloutRef = &corev1.LocalObjectReference{Name: ro.Name}
		g.Spec.Passing = &passing
		g.Spec.AllowedVersions = &allowed
	}

	if gate == nil {
		g := &rolloutv1alpha1.RolloutGate{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
		apply(g)
		if err := c.Create(ctx, g); err != nil {
			if apierrors.IsAlreadyExists(err) {
				// A stale cache did not show the gate yet; the next reconcile sees it.
				return apierrors.NewConflict(schema.GroupResource{Group: "kuberik.com", Resource: "rolloutgates"}, key.Name, err)
			}
			return err
		}
		return nil
	}

	want := gate.DeepCopy()
	apply(want)
	if equality.Semantic.DeepEqual(gate.Labels, want.Labels) &&
		equality.Semantic.DeepEqual(annotationsOrEmpty(gate), annotationsOrEmpty(want)) &&
		equality.Semantic.DeepEqual(gate.OwnerReferences, want.OwnerReferences) &&
		equality.Semantic.DeepEqual(gate.Spec, want.Spec) {
		return nil
	}
	return c.Update(ctx, want)
}

// setCooldownPolicyStatus applies the sync result and reports whether anything
// changed.
func setCooldownPolicyStatus(rollouts *[]string, conditions *[]metav1.Condition, generation int64, res cooldownSyncResult, syncErr error) bool {
	changed := false
	if syncErr == nil && !slices.Equal(*rollouts, res.matched) {
		m := res.matched
		if len(m) == 0 {
			m = nil
		}
		*rollouts = m
		changed = true
	}
	cond := metav1.Condition{
		Type:               approvalReadyCondition,
		Status:             metav1.ConditionTrue,
		Reason:             approvalReasonSynced,
		Message:            fmt.Sprintf("%d rollout(s) matched, gates in sync", len(res.matched)),
		ObservedGeneration: generation,
	}
	switch {
	case syncErr != nil:
		cond.Status = metav1.ConditionFalse
		cond.Reason = "SyncFailed"
		cond.Message = syncErr.Error()
	case len(res.unavailable) > 0:
		cond.Status = metav1.ConditionFalse
		cond.Reason = cooldownReasonCatalogueUnavailable
		cond.Message = fmt.Sprintf("release catalogue cannot be read for %s; their gates keep the last list",
			strings.Join(res.unavailable, ", "))
	}
	before := meta.FindStatusCondition(*conditions, approvalReadyCondition)
	var snapshot metav1.Condition
	if before != nil {
		snapshot = *before
	}
	meta.SetStatusCondition(conditions, cond)
	if after := meta.FindStatusCondition(*conditions, approvalReadyCondition); before == nil || !equality.Semantic.DeepEqual(snapshot, *after) {
		changed = true
	}
	return changed
}

// --- watches -------------------------------------------------------------

// rolloutCooldownInputsChanged lets through what a cooldown gate depends on:
// labels (selection), the release source, and the deployed release.
var rolloutCooldownInputsChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldR, ok1 := e.ObjectOld.(*rolloutv1alpha1.Rollout)
		newR, ok2 := e.ObjectNew.(*rolloutv1alpha1.Rollout)
		if !ok1 || !ok2 {
			return true
		}
		return !mapsEqual(oldR.Labels, newR.Labels) ||
			oldR.DeletionTimestamp.IsZero() != newR.DeletionTimestamp.IsZero() ||
			sourceRefName(oldR) != sourceRefName(newR) ||
			deployedTag(oldR) != deployedTag(newR)
	},
}

func sourceRefName(ro *rolloutv1alpha1.Rollout) string {
	if ro.Spec.ReleaseSourceRef == nil {
		return ""
	}
	return ro.Spec.ReleaseSourceRef.Name
}

func deployedTag(ro *rolloutv1alpha1.Rollout) string {
	if len(ro.Status.History) == 0 {
		return ""
	}
	return ro.Status.History[0].Version.Tag
}

// cooldownPolicyRequests returns a reconcile request for every CooldownPolicy
// in namespace and/or every ClusterCooldownPolicy.
func cooldownPolicyRequests(ctx context.Context, c client.Reader, namespace string, namespaced, cluster bool) []reconcile.Request {
	var reqs []reconcile.Request
	if namespaced {
		list := &rolloutv1alpha1.CooldownPolicyList{}
		if err := c.List(ctx, list, client.InNamespace(namespace)); err == nil {
			for i := range list.Items {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
			}
		}
	}
	if cluster {
		list := &rolloutv1alpha1.ClusterCooldownPolicyList{}
		if err := c.List(ctx, list); err == nil {
			for i := range list.Items {
				reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
			}
		}
	}
	return reqs
}

// sourceReaders maps a ReleaseSource or ReleaseSlice to the policies, only when
// a Rollout in its namespace reads that source.
func sourceReaders(ctx context.Context, c client.Reader, obj client.Object, policies func() []reconcile.Request) []reconcile.Request {
	kind, name := sourceKindAndName(obj)
	if name == "" {
		return nil
	}
	list := &rolloutv1alpha1.RolloutList{}
	if err := c.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	for i := range list.Items {
		if rolloutUsesSource(&list.Items[i], kind, name) {
			return policies()
		}
	}
	return nil
}

// setupCooldownController wires a policy controller: the policy kind, its
// gates, Rollouts, and (when served, now or later) ReleaseSources and
// ReleaseSlices. extra adds kind-specific watches (Namespaces).
func setupCooldownController(mgr ctrl.Manager, name string, r reconcile.Reconciler, cat *cooldownCatalogue,
	forObj client.Object, policiesForRollout, policiesForSource handler.MapFunc,
	listPolicies func(context.Context) ([]client.Object, error),
	extra func(*builder.Builder) *builder.Builder) error {

	cat.CatalogueAvailable = kindServed(mgr.GetRESTMapper(), releasecatalogue.KindReleaseSlice)
	b := ctrl.NewControllerManagedBy(mgr).
		For(forObj).
		Owns(&rolloutv1alpha1.RolloutGate{}).
		Watches(&rolloutv1alpha1.Rollout{}, handler.EnqueueRequestsFromMapFunc(policiesForRollout),
			builder.WithPredicates(rolloutCooldownInputsChanged))
	if extra != nil {
		b = extra(b)
	}
	var pending []string
	for _, kind := range watchedKinds() {
		if kindServed(mgr.GetRESTMapper(), kind) {
			b = b.Watches(watchObject(kind), handler.EnqueueRequestsFromMapFunc(policiesForSource))
		} else {
			pending = append(pending, kind)
		}
	}
	var late chan event.GenericEvent
	if len(pending) > 0 {
		late = make(chan event.GenericEvent)
		b = b.WatchesRawSource(source.Channel(late, handler.EnqueueRequestsFromMapFunc(
			func(_ context.Context, o client.Object) []reconcile.Request {
				return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(o)}}
			})))
	}
	c, err := b.Named(name).Build(r)
	if err != nil {
		return err
	}
	return registerWhenKindsServed(mgr, name, cat.CatalogueDiscoveryInterval, pending, func(ctx context.Context, kind string) error {
		if err := c.Watch(source.Kind[client.Object](mgr.GetCache(), watchObject(kind),
			handler.EnqueueRequestsFromMapFunc(policiesForSource))); err != nil {
			return err
		}
		if kind == releasecatalogue.KindReleaseSlice {
			cat.lateCatalogue.Store(true)
		}
		// Policies that reported the missing kind have no event coming.
		list, err := listPolicies(ctx)
		if err != nil {
			return err
		}
		for _, o := range list {
			select {
			case late <- event.GenericEvent{Object: o}:
			case <-ctx.Done():
				return nil
			}
		}
		return nil
	})
}

// --- GatePending (used by the Rollout reconciler) ------------------------

// pendingCooldownPolicies names the policies that select the Rollout but whose
// gate for it does not exist in gates yet, sorted.
func pendingCooldownPolicies(ctx context.Context, c client.Reader, ro *rolloutv1alpha1.Rollout, gates []rolloutv1alpha1.RolloutGate) ([]string, error) {
	have := make(map[string]bool, len(gates))
	for i := range gates {
		have[gates[i].Name] = true
	}
	var pending []string

	nsList := &rolloutv1alpha1.CooldownPolicyList{}
	if err := c.List(ctx, nsList, client.InNamespace(ro.Namespace)); err != nil {
		return nil, err
	}
	for i := range nsList.Items {
		p := &nsList.Items[i]
		if !p.DeletionTimestamp.IsZero() {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(&p.Spec.RolloutSelector)
		if err != nil || !sel.Matches(labels.Set(ro.Labels)) {
			continue
		}
		if !have[cooldownGateName(cooldownPolicyKind, p.Namespace, p.Name, ro.Name)] {
			pending = append(pending, p.Name)
		}
	}

	clList := &rolloutv1alpha1.ClusterCooldownPolicyList{}
	if err := c.List(ctx, clList); err != nil {
		return nil, err
	}
	var ns *corev1.Namespace
	for i := range clList.Items {
		p := &clList.Items[i]
		if !p.DeletionTimestamp.IsZero() {
			continue
		}
		sel, err := metav1.LabelSelectorAsSelector(&p.Spec.RolloutSelector)
		if err != nil || !sel.Matches(labels.Set(ro.Labels)) {
			continue
		}
		nsSel, err := namespaceSelectorAsSelector(p.Spec.NamespaceSelector)
		if err != nil {
			continue
		}
		if ns == nil {
			ns = &corev1.Namespace{}
			if err := c.Get(ctx, client.ObjectKey{Name: ro.Namespace}, ns); err != nil {
				return nil, client.IgnoreNotFound(err)
			}
		}
		if !nsSel.Matches(labels.Set(ns.Labels)) {
			continue
		}
		if !have[cooldownGateName(clusterCooldownPolicyKind, "", p.Name, ro.Name)] {
			pending = append(pending, p.Name)
		}
	}
	sort.Strings(pending)
	return slices.Compact(pending), nil
}

func gatePendingMessage(names []string) string {
	if len(names) == 1 {
		return fmt.Sprintf("Waiting for cooldown policy %s to write its gate", names[0])
	}
	return fmt.Sprintf("Waiting for cooldown policies %s to write their gates", strings.Join(names, ", "))
}

// rolloutsForCooldownPolicy maps a policy to the Rollouts it may select: those
// in its namespace, or every Rollout for a cluster policy.
func (r *RolloutReconciler) rolloutsForCooldownPolicy(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.rolloutRequests(ctx, obj.GetNamespace())
}

// rolloutsInNamespace maps a Namespace to its Rollouts.
func (r *RolloutReconciler) rolloutsInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.rolloutRequests(ctx, obj.GetName())
}

func (r *RolloutReconciler) rolloutRequests(ctx context.Context, namespace string) []reconcile.Request {
	var opts []client.ListOption
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	list := &rolloutv1alpha1.RolloutList{}
	if err := r.List(ctx, list, opts...); err != nil {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	return reqs
}
