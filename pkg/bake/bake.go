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

// Package bake decides whether one HealthCheck has baked, from its status alone.
// A bake is time since the check last turned Healthy about what it observes;
// nothing is stored anywhere but the check's own status. A Pending reading does not
// stop the clock; an error fails the check; a real change in what the check
// observes (a new object, a new generation or revision) restarts it. The Rollout reconciler, the Kruise step gate and the dashboard all
// ask this one function (the dashboard has a TypeScript mirror with the same table
// tests).
package bake

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// Reasons of a Failed result.
const (
	ReasonUnhealthy = "Unhealthy"
	ReasonTimedOut  = "TimedOut"
	// ReasonNothingSelected is the reason of a NotApplicable result.
	ReasonNothingSelected = "NothingSelected"
)

// Result is what Evaluate says about one check.
type Result struct {
	// Baked: fresh, Healthy, and Healthy for the whole length.
	Baked bool
	// Failed: the check reported an error after the cutoff, or stayed not
	// Healthy at the attempt's start + timeout (the deadline for the whole bake). The caller decides what a failure means (recovery mode ignores it).
	Failed bool
	// Reason is the reason of a failure, or "Pending" or "Baking" otherwise.
	Reason string
	// Remaining is how long until the next thing happens by the clock alone: the
	// end of the bake while it runs, the timeout deadline while it
	// waits. Zero when only an event can change the result.
	Remaining time.Duration
	// Length is the bake length after patch scaling and the minTime floor.
	Length time.Duration
	// NotApplicable: the check observes nothing (a label selector that selects no object,
	// read after the cutoff): there is nothing to bake and nothing that can fail, so a Rollout
	// takes it as satisfied and skips it. Reason is ReasonNothingSelected. A check that names
	// an object, or is applied by a Flux object, is never NotApplicable: a missing expected
	// object is Pending. The step gate does not take it as satisfied for the current step: the
	// pods of a step may not be labelled yet.
	NotApplicable bool
	// FailedAt is the time the failure is attributed to, for a Failed result: the
	// check's error time (Unhealthy), or the timeout deadline (TimedOut). A consumer
	// that records the failure for others (the step gate stalling a Kruise Rollout)
	// stamps it with this time and never with the clock, so a reader comparing it with
	// a later attempt's cutoff sees when the evidence happened, not when it was noticed.
	FailedAt time.Time
}

// Length is the bake length of spec: time, scaled by percent (1 to 99) when percent
// is set, but never below one second when it is scaled at all and never below
// minTime. No spec, or no time: zero.
func Length(spec *rolloutv1alpha1.BakeSpec, percent *int32) time.Duration {
	if spec == nil || spec.Time == nil || spec.Time.Duration <= 0 {
		return 0
	}
	d := spec.Time.Duration
	if percent != nil && *percent > 0 && *percent < 100 {
		d = d * time.Duration(*percent) / 100
		if d < time.Second {
			d = time.Second
		}
	}
	if spec.MinTime != nil && d < spec.MinTime.Duration {
		d = spec.MinTime.Duration
	}
	return d
}

// DefaultUnhealthyTimeout is the timeout of a check that has none while it is
// Unhealthy since before the cutoff (an ongoing alert or a failing condition keeps
// its old error time). Same as a Deployment's default progressDeadlineSeconds.
const DefaultUnhealthyTimeout = 10 * time.Minute

// MaxObservedMembers is how many members of what a check observes are kept to tell
// a change that only removes members (not a change) from one that adds.
const MaxObservedMembers = 64

// Observed is the identity of what a check observes: one string per observed thing
// (see the providers: a pod's UID; a non-pod's UID and generation; an applied
// revision; a reconciled generation). Providers whose subject cannot change pass nil.
type Observed struct {
	Members []string
	// Noun names what the members are in the check's message ("pods", "objects"); optional.
	Noun string
	// ReadySince is the latest time, among the objects the check counts, at which an
	// object became ready, read from the objects themselves (a pod's Ready condition, a
	// Deployment's Available and completed rollout, any Ready or Available condition): never
	// the time the provider looked. nil when no counted object has a usable time. A Healthy
	// reading sets healthySince from it (see Observe).
	ReadySince *time.Time
	// ReadyBy names the object whose time ReadySince is ("pod api-x"), for the message.
	ReadyBy string
	// Untimed is true when some counted object has no usable ready time (a StatefulSet, a
	// ConfigMap): healthySince then also respects the observation rule for it.
	Untimed bool
	// NotReady: the provider read the objects and at least one counted object is
	// not ready (an observed-not-ready Pending). Such a Pending reading clears healthySince;
	// a blind Pending (the provider could not read its source) does not, and neither does a
	// check without objects (an alert). Only meaningful on a Pending verdict.
	NotReady bool
}

func short(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:6])
}

func (o *Observed) digest() *rolloutv1alpha1.HealthCheckObserved {
	m := make([]string, 0, len(o.Members))
	for _, x := range o.Members {
		m = append(m, short(x))
	}
	sort.Strings(m)
	h := sha256.Sum256([]byte(joinStrings(m)))
	out := &rolloutv1alpha1.HealthCheckObserved{Hash: hex.EncodeToString(h[:8]), Count: int32(len(m))}
	if len(m) <= MaxObservedMembers {
		out.Members = m
	}
	return out
}

func joinStrings(m []string) string {
	n := 0
	for _, x := range m {
		n += len(x) + 1
	}
	b := make([]byte, 0, n)
	for _, x := range m {
		b = append(b, x...)
		b = append(b, ',')
	}
	return string(b)
}

// joinedCount is how many members the new identity has that the stored one does not.
// When either was too large to keep its members, any change counts (a restart is never
// earlier than the truth) and the count is the growth, at least 1.
func joinedCount(prev, next *rolloutv1alpha1.HealthCheckObserved) int {
	if prev.Hash == next.Hash {
		return 0
	}
	if prev.Count > MaxObservedMembers || next.Count > MaxObservedMembers {
		if n := int(next.Count - prev.Count); n > 0 {
			return n
		}
		return 1
	}
	have := make(map[string]bool, len(prev.Members))
	for _, x := range prev.Members {
		have[x] = true
	}
	n := 0
	for _, x := range next.Members {
		if !have[x] {
			n++
		}
	}
	return n
}

// Observe keeps the health history of st when the provider writes a new status:
// next is the provider's own verdict (an Unhealthy one is passed as Unhealthy even when
// the status stored for it is Pending because it carries no error time: no error time is
// invented, but a real failure still ends the run of health), observed what the check
// observes now (nil when it cannot change), now the time of the write, created the check's
// own metadata.creationTimestamp (zero when unknown: now is used). Call it before
// storing the status in st.Status. It returns how many members joined (0 when the set did
// not gain any).
//
// healthySince is the time since what the check watches has been healthy: set at the
// first Healthy reading when unset, cleared by Unhealthy, and cleared when what the
// check observes gained something (a new member, a moved generation or revision) and
// set again at the next Healthy reading, which may be this one. A member leaving is
// not a change. A plain Pending leaves it alone. A status that has a healthySince but no
// stored identity (written before the identity existed) is a join when the provider passes
// one.
func Observe(st *rolloutv1alpha1.HealthCheckStatus, next rolloutv1alpha1.HealthStatus, observed *Observed, now, created time.Time) int {
	t := metav1.NewTime(now)
	added := 0
	if observed != nil {
		cur := observed.digest()
		cur.Since = t
		if st.Observed != nil && st.Observed.Hash != cur.Hash {
			if n := joinedCount(st.Observed, cur); n > 0 {
				st.HealthySince = nil
				added = n
			}
		}
		if st.Observed == nil && st.HealthySince != nil {
			// A status written by an older build: its healthySince says nothing about what is
			// observed now (the selection may have been empty since, a pod may be starting).
			// Everything observed is new: the clock restarts at the next Healthy reading.
			st.HealthySince = nil
			added = int(cur.Count)
		}
		wasEmpty := st.Observed != nil && st.Observed.Count == 0
		if st.Observed == nil || st.Observed.Hash != cur.Hash {
			cur.Joined = int32(added)
			if st.Observed != nil {
				cur.FilledAt = st.Observed.FilledAt
			}
			st.Observed = cur
		}
		if st.Observed.FilledAt == nil && st.Observed.Count > 0 {
			if wasEmpty {
				// From nothing to look at to something, the first time (the reset clears it when
				// the set is empty at a new attempt): the deadline starts here and never moves
				// again, however often the set empties and refills.
				st.Observed.FilledAt = &t
			} else {
				// Filled from the first reading, or from before it: its objects were there at least
				// since the check existed, so that is the time it records. A check created before an
				// attempt starts leaves the deadline at the attempt's start; one created during an
				// attempt counts its deadline from its creation. creationTimestamp is the API server's
				// clock and now is ours: when the creation time would be later than this reading (skew),
				// the reading is the earlier evidence and is used. A later emptying and refilling is
				// not taken for a first fill.
				f := now
				if !created.IsZero() && created.Before(now) {
					f = created
				}
				e := metav1.NewTime(f)
				st.Observed.FilledAt = &e
			}
		}
	}
	switch next {
	case rolloutv1alpha1.HealthStatusHealthy:
		start := now
		if rs := readySince(observed, now); rs != nil {
			// The objects' own time: a dip nobody read still moved it forward, and a pod that
			// was ready before the first reading counts from then. It is written by another
			// clock, so it is bounded below by our own evidence: never earlier than the last
			// reading that was not Healthy, nor than the time a member joined (skew can then
			// only matter inside one reading interval).
			floor := floorOf(st)
			bounded := func() time.Time {
				if rs.Before(floor) {
					return floor
				}
				return *rs
			}
			switch {
			case st.HealthySince == nil:
				if !observed.Untimed {
					start = bounded()
				}
				m := metav1.NewTime(start)
				st.HealthySince = &m
			case rs.After(st.HealthySince.Time):
				// Only forward within one Healthy run: an earlier time than stored changes nothing.
				if b := bounded(); b.After(st.HealthySince.Time) {
					m := metav1.NewTime(b)
					st.HealthySince = &m
				}
			}
		} else if st.HealthySince == nil {
			st.HealthySince = &t
		}
	case rolloutv1alpha1.HealthStatusUnhealthy:
		st.HealthySince = nil
		st.LastNotHealthyTime = &t
	default:
		if observed != nil && observed.NotReady {
			// The objects were read and one is not ready: what ran together is
			// not healthy any more, the clock starts again at the next Healthy reading.
			st.HealthySince = nil
		}
		st.LastNotHealthyTime = &t
	}
	return added
}

// floorOf is the earliest time an object-derived healthySince may take: the last reading
// that was not Healthy and the time of the last join (a change of what is observed that
// added a member), both on our own clock. The zero time when neither is known.
func floorOf(st *rolloutv1alpha1.HealthCheckStatus) time.Time {
	var f time.Time
	if st.LastNotHealthyTime != nil {
		f = st.LastNotHealthyTime.Time
	}
	if o := st.Observed; o != nil && o.Joined > 0 && o.Since.Time.After(f) {
		f = o.Since.Time
	}
	return f
}

// readySince is observed.ReadySince clamped to now (an object's time in the future is clock
// skew) and cut to whole seconds like every stored time; nil without one.
func readySince(observed *Observed, now time.Time) *time.Time {
	if observed == nil || observed.ReadySince == nil {
		return nil
	}
	rs := observed.ReadySince.Truncate(time.Second)
	if rs.After(now) {
		rs = now.Truncate(time.Second)
	}
	return &rs
}

// Evaluate judges one check for one attempt. cutoff is when the attempt began
// (the deploy, or the retry that followed it, or for the step gate the step's start);
// percent is spec.patches.bakePercent when the deployed release is a patch, else nil.
// Everything is strict: a reading counts only when it is taken after the cutoff, an
// error only when it is after it. A missing time is never filled in with now.
//
// A bake is time without an error: Unhealthy fails it, Pending does not stop it.
// Baked is: Healthy now with a fresh reading, and now - max(healthySince, cutoff) at
// least the length. healthySince restarts when what the check observes changes (see
// Observe), so the clock measures how long the current subject has been healthy.
func Evaluate(st rolloutv1alpha1.HealthCheckStatus, spec *rolloutv1alpha1.BakeSpec, cutoff time.Time, percent *int32, now time.Time) Result {
	return EvaluateFor(st, spec, cutoff, nil, percent, now)
}

// EvaluateFor is Evaluate for a reader that is a Rollout (reader; nil for callers that have none). A reading is fresh for it when the check was reset for exactly its current
// attempt and the status is a provider's verdict (Reader.Fresh: an integer comparison), or when it was
// taken after the cutoff (a real change after the start also proves freshness).
func EvaluateFor(st rolloutv1alpha1.HealthCheckStatus, spec *rolloutv1alpha1.BakeSpec, cutoff time.Time, reader *Reader, percent *int32, now time.Time) Result {
	res := Result{Length: Length(spec, percent), Reason: "Pending"}

	// Unhealthy always fails, and the witness survives recovery: an error after the
	// cutoff is a failure of this attempt whatever the check says now.
	if st.LastErrorTime != nil && st.LastErrorTime.Time.After(cutoff) {
		res.Failed, res.Reason, res.FailedAt = true, ReasonUnhealthy, st.LastErrorTime.Time
		return res
	}

	// The reading is fresh when it was taken after the cutoff: lastEvaluatedTime,
	// or lastChangeTime for a provider that does not write the former.
	reading := st.LastEvaluatedTime
	if reading == nil {
		reading = st.LastChangeTime
	}
	fresh := reading != nil && reading.Time.After(cutoff)
	if reader.Fresh(st) {
		fresh = true // reset for this attempt, then a provider's verdict
	}

	// Nothing is observed: a label selector that selects no object, read after the cutoff.
	// Nothing to bake, nothing to fail: not applicable (a stale reading says nothing yet).
	if fresh && st.Observed != nil && st.Observed.Count == 0 && st.Status != rolloutv1alpha1.HealthStatusHealthy &&
		st.Status != rolloutv1alpha1.HealthStatusUnhealthy {
		res.NotApplicable, res.Reason = true, ReasonNothingSelected
		return res
	}
	healthyNow := st.Status == rolloutv1alpha1.HealthStatusHealthy && fresh

	var timeout time.Duration
	if spec != nil && spec.Timeout != nil {
		timeout = spec.Timeout.Duration
	}

	// One rule: the bake must finish in time. Not Baked after cutoff + timeout
	// (absolute, not added to the length) fails with TimedOut, whatever the check was doing meanwhile (not Healthy, or
	// Healthy again and again restarted). Without a timeout the check waits, except an
	// Unhealthy one read after the cutoff (its error is older than the cutoff, else it
	// would have failed above): it gets DefaultUnhealthyTimeout from the cutoff.
	var deadline time.Time
	hasDeadline := false
	switch {
	case timeout > 0:
		// The deadline runs while the check has something to look at: from the later of the
		// attempt's start and the time its set of observed objects went from empty to filled
		// (a step check has no pods before its step starts).
		start := cutoff
		if o := st.Observed; o != nil && o.FilledAt != nil && o.FilledAt.Time.After(start) {
			start = o.FilledAt.Time
		}
		deadline, hasDeadline = start.Add(timeout), true
	case !healthyNow && st.Status == rolloutv1alpha1.HealthStatusUnhealthy && fresh:
		deadline, hasDeadline = cutoff.Add(DefaultUnhealthyTimeout), true
	}
	timedOut := func() bool {
		if hasDeadline && now.After(deadline) {
			res.Failed, res.Reason, res.FailedAt = true, ReasonTimedOut, deadline
			return true
		}
		return false
	}

	if !healthyNow {
		if timedOut() {
			return res
		}
		if hasDeadline {
			res.Remaining = deadline.Sub(now)
		}
		return res
	}

	// Healthy now, fresh: time since the clock started.
	hs := st.HealthySince
	if hs == nil {
		hs = st.LastChangeTime // a provider that does not write healthySince
	}
	start := cutoff
	if hs != nil && hs.Time.After(start) {
		start = hs.Time
	}
	if start.After(now) {
		start = now // a clock written ahead of the reading counts nothing yet
	}
	bakedAt := start.Add(res.Length)
	// A bake that cannot end by the deadline is TimedOut once the deadline has passed, and stays
	// so: it was not Baked in time, whatever the clock says later.
	if hasDeadline && bakedAt.After(deadline) {
		if timedOut() {
			return res
		}
		res.Reason, res.Remaining = "Baking", deadline.Sub(now)
		return res
	}
	if !now.Before(bakedAt) {
		res.Baked, res.Reason = true, "Baked"
		return res
	}
	res.Reason = "Baking"
	res.Remaining = bakedAt.Sub(now)
	return res
}
