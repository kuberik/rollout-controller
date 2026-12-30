package bake

// Generated-history tests: sequences of provider readings are driven through the
// real Observe (the way the HealthCheck provider writes status) and the real
// Evaluate is asked at every instant. Its answer is compared with refJudge, a
// deliberately simple reference that never looks at the status fields: it keeps the
// whole list of readings and answers from the rules below.
//
// The rules the reference is written from (the bake rules):
//
//  1. A reading is (time, Healthy|Pending|Unhealthy, error time, identity). The
//     status in force at an instant is the newest reading taken at or before it. An
//     Unhealthy reading that carries no error time (the inputs have none yet) is
//     stored as Pending: an error is never stamped with the clock. The identity is
//     what the check observes: a set of members. A member joining (one the previous
//     reading did not have) is a change; a member leaving is not.
//  2. Failed(Unhealthy): some Unhealthy reading carries an error time strictly after
//     the cutoff. The error time is a witness: it fails the attempt whatever the
//     check says now, and an error at or before the cutoff never does.
//  3. A reading is fresh when it was taken strictly after the cutoff. The check is
//     "Healthy now" when its newest reading is Healthy and fresh.
//  4. The clock starts at the first Healthy reading at or after the last reading that
//     reset it: an Unhealthy reading (the provider's verdict, also one that is stored as
//     Pending because it carries no error time), or a reading at which a member joined. (The
//     first reading of all is no reset: nothing was running, unless it follows a status
//     an older build wrote, which has a healthySince and no identity: then everything
//     observed is new and the first reading is one too.) A Pending reading does
//     not reset it and nothing is subtracted for it. Healthy time is now - max(clock
//     start, cutoff).
//  5. Baked: Healthy now and Healthy time >= the bake length. Otherwise Healthy now is
//     Baking, with Remaining = length - Healthy time.
//  6. The bake must finish in time. With a timeout T, a check that is not Baked
//     fails TimedOut when now is strictly after cutoff + T, whatever the readings
//     were (not Healthy, or Healthy again and again restarted); until then Pending has
//     Remaining = deadline - now and Baking has the smaller of the end of the bake and
//     that. Without a timeout the check waits, except a check whose newest reading is
//     Unhealthy and fresh (its error is older than the cutoff, else rule 2 hit): its
//     deadline is cutoff + 10 minutes.
// 10. The deadline of rule 6 counts from the later of the cutoff and the reading at which
//     what the check observes first went from nothing to something (a step check has no pods before
//     its step starts; a refill does not move it); a first reading that is already filled records the check's creation time, which this model puts before every cutoff.
//  8. Nothing observed: when the newest reading is fresh, Pending, and observes no member
//     (a label selector that selects nothing), the check is not applicable: nothing to
//     bake, nothing that can fail (and no error after the cutoff, rule 2, is checked
//     before). A check that observes a member, or is not fresh, is judged by the rules
//     above.
//  9. The objects' own time: when the objects the check counts say when they became ready
//     (the newest of them, per reading), the clock of rule 4 starts at the latest of the
//     first Healthy reading's object time (its own reading time when its objects have
//     none) and the object times of the later Healthy readings of the same run. It never
//     moves back, a time after the reading is the reading's, and a reset (rule 4) starts
//     a new run. The objects' time is written by other clocks and is bounded below by our
//     own evidence: never earlier than the newest earlier reading that was not Healthy,
//     nor than the reading at which the last change of what is observed joined a member
//     (a leave after it is no join and lifts that bound; the first reading of all is no
//     join). The bound applies when the clock is set and when an object time moves it
//     forward, never to a steady reading.
//  7. A failure is attributed to a time: the newest error time (Unhealthy), or
//     begin + T, the deadline (TimedOut). Never the clock.
//
// Invariants checked on the real Evaluate on top of the reference: Baked only when
// Healthy now with the Healthy time; a result never moves backwards while no
// reading arrives (Baked stays Baked, Failed stays Failed, Baking never becomes
// Pending or Failed, Pending never becomes Baking or Baked); Remaining is exact (at
// now+Remaining a Baking check is Baked, a Pending one with a timeout is still
// Pending at the deadline and TimedOut a nanosecond later); a later cutoff never
// fails a check for an error the earlier cutoff did not already fail it for, and a
// check Baked from a later cutoff is Baked or Failed from an earlier one.
//
// Bounds are in BAKE_GEN_TICKS (default 3, enough for the normal test run);
// BAKE_GEN_SHARD=0..N runs only that option of the first tick, so a long run can be
// split.

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

const half = 30 * time.Second

// identity operation of a reading.
const (
	idNone  = iota // the same members as before
	idJoin         // a new member joins
	idLeave        // the oldest member leaves (nothing when there is none)
)

// entry operation of a reading.
const (
	entKeep  = iota // the entry stays as it was
	entMatch        // the entry equals the reader's pair
	entOther        // an entry of another pair
)

// the reader of the generated histories is the Rollout n/r at (deployment 7, attempt 2).
var genReader = Reader{Namespace: "n", Name: "r", DeploymentID: 7, Attempt: 2}

func entryMatches(rs []reading) bool {
	m := false
	for _, r := range rs {
		switch r.ent {
		case entMatch:
			m = true
		case entOther:
			m = false
		}
	}
	return m
}

// ready-time operation of a reading.
const (
	rdyNone   = iota // the objects have no usable time
	rdyBack          // the newest object became ready 10s before the reading
	rdyOld           // an hour before it
	rdyFuture        // after it (clock skew): taken as the reading's time
	rdySkew          // 45s before the reading: a clock that reads early by more than a reading interval
)

// readyAt is the objects' ready time of a reading as the provider reads it, clamped
// to the reading like Observe does (the reference's own copy of that rule).
func (r reading) readyAt() (time.Duration, bool) {
	switch r.rdy {
	case rdyBack:
		return r.at - 10*time.Second, true
	case rdyOld:
		return r.at - time.Hour, true
	case rdyFuture:
		return r.at, true
	case rdySkew:
		return r.at - 45*time.Second, true
	}
	return 0, false
}

// reading is what a provider saw at a time: at is the offset from t0, err the error
// time from the inputs (Unhealthy only), id what happened to the observed members.
type reading struct {
	at  time.Duration
	st  rolloutv1alpha1.HealthStatus
	err *time.Duration
	id  int
	// rdy is when the objects say they became ready (Observed.ReadySince), for the
	// provider's reading: none (the objects carry no time), just before the reading,
	// long before it, or in the future (clock skew)
	rdy int
	// ent: what the generic reconciler left in status.observedRollouts for the reader before this reading
	// Nothing new, the entry equal to the reader's pair, or an entry of another pair (a stale view)
	ent int
	// nr: a Pending reading the provider made after reading the objects, one of which is not
	// ready (an observed-not-ready Pending): it clears the clock, a blind Pending does not
	nr bool
	// legacy: the history starts from a status an older build wrote (healthySince set, no
	// identity stored); only the first reading carries it
	legacy bool
}

func (r reading) String() string {
	s := fmt.Sprintf("%v %s", r.at, string(r.st)[:1])
	if r.err != nil {
		s += fmt.Sprintf("(err %v)", *r.err)
	}
	switch r.id {
	case idJoin:
		s += "+"
	case idLeave:
		s += "-"
	}
	if r.nr {
		s += "!"
	}
	switch r.ent {
	case entMatch:
		s += "E"
	case entOther:
		s += "e"
	}
	switch r.rdy {
	case rdyBack:
		s += "~"
	case rdyOld:
		s += "^"
	case rdyFuture:
		s += ">"
	case rdySkew:
		s += "s"
	}
	return s
}

func histString(rs []reading) string {
	p := make([]string, 0, len(rs))
	for _, r := range rs {
		p = append(p, r.String())
	}
	return "[" + strings.Join(p, ", ") + "]"
}

// effective applies rule 1.
func effective(r reading) reading {
	if r.st == uu && r.err == nil {
		r.st = pp
	}
	return r
}

// sim is a check being written by a provider.
type sim struct {
	st   rolloutv1alpha1.HealthCheckStatus
	set  []int // the observed members
	next int   // the next member to join
}

func (x sim) clone() sim {
	x.st = *x.st.DeepCopy()
	x.set = append([]int(nil), x.set...)
	return x
}

// write is the provider's status write for one reading (kustomizationhealth_controller
// writeHealthCheckStatusOnce, minus the lastEvaluatedTime thinning and the failure
// list): the real Observe does the history.
func (x *sim) write(r reading) {
	orig := r
	if r.legacy {
		x.st.HealthySince = tp(-time.Minute)
	}
	r = effective(r)
	switch r.id {
	case idJoin:
		x.set = append(x.set, x.next)
		x.next++
	case idLeave:
		if len(x.set) > 0 {
			x.set = x.set[1:]
		}
	}
	o := &Observed{NotReady: orig.nr && orig.st == pp}
	for _, m := range x.set {
		o.Members = append(o.Members, "m"+strconv.Itoa(m))
	}
	switch orig.rdy {
	case rdyBack:
		rt := at(r.at - 10*time.Second)
		o.ReadySince = &rt
	case rdyOld:
		rt := at(r.at - time.Hour)
		o.ReadySince = &rt
	case rdyFuture:
		rt := at(r.at + half)
		o.ReadySince = &rt
	case rdySkew:
		rt := at(r.at - 45*time.Second)
		o.ReadySince = &rt
	}
	if o.ReadySince != nil {
		o.ReadyBy = "pod x"
	}
	st := &x.st
	switch orig.ent {
	case entMatch:
		st.ObservedRollouts = []rolloutv1alpha1.ObservedRollout{{Namespace: "n", Name: "r", DeploymentID: 7, Attempt: 2}}
	case entOther:
		st.ObservedRollouts = []rolloutv1alpha1.ObservedRollout{{Namespace: "n", Name: "r", DeploymentID: 7, Attempt: 1}}
	}
	now := at(r.at)
	changed := st.Status != r.st
	st.Status = r.st
	if changed {
		st.LastChangeTime = tp(r.at)
	}
	Observe(st, orig.st, o, now, at(-time.Hour))
	if r.st == uu && r.err != nil && (st.LastErrorTime == nil || tp(*r.err).After(st.LastErrorTime.Time)) {
		st.LastErrorTime = tp(*r.err)
	}
	st.LastEvaluatedTime = tp(r.at)
}

type ref struct {
	baked, failed bool
	notApplicable bool // rule 8
	reason        string
	remaining     time.Duration
	failedAt      time.Duration // rule 7
}

// refJudge is the reference, from rules 1 to 7 above and nothing else.
func refJudge(raw []reading, length, timeout, cutoff, now time.Duration) ref {
	rs := make([]reading, 0, len(raw))
	for _, r := range raw {
		rs = append(rs, effective(r))
	}
	// Rule 2.
	var newestErr time.Duration = -1
	for _, r := range rs {
		if r.st == uu && r.err != nil && *r.err > newestErr {
			newestErr = *r.err
		}
	}
	if newestErr > cutoff {
		return ref{failed: true, reason: "Unhealthy", failedAt: newestErr}
	}
	k := len(rs)
	// Rule 11: a reading is fresh for this reader when it was taken after the cutoff, or when the
	// check was reset for the reader's own (deploymentId, attempt) pair and no later reading left another.
	freshNewest := k > 0 && (rs[k-1].at > cutoff || entryMatches(raw))
	// Rule 10: the deadline runs while the check has something to look at. It counts from the later
	// of the cutoff and the first reading at which the set of members went from empty to filled
	// (a first reading that is already filled holds the check's creation time, before every cutoff here; later refills do not move it). The reset that starts
	// an attempt re-bases it on the attempt; this history has no resets.
	dstart := cutoff
	{
		size, filled := 0, false
		for j, r := range raw {
			before := size
			switch r.id {
			case idJoin:
				size++
			case idLeave:
				if size > 0 {
					size--
				}
			}
			if before == 0 && size > 0 && !filled {
				// A first reading that is already filled holds the creation time: before the cutoff.
				filled = true
				if j > 0 && r.at > dstart {
					dstart = r.at
				}
			}
		}
	}
	// Rule 8: how many members the newest reading observes.
	size := 0
	for _, r := range raw {
		switch r.id {
		case idJoin:
			size++
		case idLeave:
			if size > 0 {
				size--
			}
		}
	}
	if k > 0 && size == 0 && freshNewest && rs[k-1].st == pp {
		return ref{notApplicable: true, reason: "NothingSelected"}
	}
	// Rule 3.
	healthyNow := k > 0 && rs[k-1].st == hh && freshNewest
	if healthyNow {
		// Rule 4: the last reset, then the first Healthy reading at or after it.
		reset := 0
		for j, r := range raw {
			if r.st == uu || (r.st == pp && r.nr) || (j > 0 && r.id == idJoin) || (j == 0 && r.legacy) {
				reset = j
			}
		}
		// Rule 9 (the objects' own time): the clock starts at the latest of the first Healthy
		// reading's time (its objects' ready time when they have one, else the reading's) and the
		// ready times of the later Healthy readings of the run: a dip nobody read still moves it
		// forward, and it never moves back. A ready time after the reading is the reading's.
		// Skew bound: the object time is written by other clocks, so it is never earlier than
		// the newest earlier reading that was not Healthy, nor than the reading at which the
		// last change of what is observed joined a member (the first reading of all is no join).
		floorAt := func(j int) time.Duration {
			f := time.Duration(-1 << 60)
			for i := 0; i < j; i++ {
				if raw[i].st != hh && raw[i].at > f {
					f = raw[i].at
				}
			}
			size, lastJoin := 0, time.Duration(-1<<60)
			for i := 0; i <= j; i++ {
				switch raw[i].id {
				case idJoin:
					size++
					if i > 0 || raw[i].legacy {
						lastJoin = raw[i].at
					} else {
						lastJoin = time.Duration(-1 << 60)
					}
				case idLeave:
					if size > 0 {
						size--
						lastJoin = time.Duration(-1 << 60)
					}
				default:
					if i == 0 && raw[i].legacy && size > 0 {
						lastJoin = raw[i].at
					}
				}
			}
			if lastJoin > f {
				f = lastJoin
			}
			return f
		}
		var start time.Duration
		first := true
		for j := reset; j < k; j++ {
			if rs[j].st != hh {
				continue
			}
			rt, has := raw[j].readyAt()
			switch {
			case first:
				start = rs[j].at
				if has {
					start = rt
					if f := floorAt(j); f > start {
						start = f
					}
				}
				first = false
			case has && rt > start:
				start = rt
				if f := floorAt(j); f > start {
					start = f
				}
			}
		}
		if start < cutoff {
			start = cutoff
		}
		if start > now {
			start = now
		}
		bakedAt := start + length
		// A bake that cannot end by the deadline fails once the deadline has passed, and stays failed.
		if timeout > 0 && bakedAt > dstart+timeout {
			if now > dstart+timeout {
				return ref{failed: true, reason: "TimedOut", failedAt: dstart + timeout}
			}
			return ref{reason: "Baking", remaining: dstart + timeout - now}
		}
		if now >= bakedAt {
			return ref{baked: true, reason: "Baked"}
		}
		return ref{reason: "Baking", remaining: bakedAt - now}
	}
	// Rule 6: the bake must finish in time.
	deadline, has := dstart+timeout, timeout > 0
	if !has && k > 0 && rs[k-1].st == uu && freshNewest {
		deadline, has = cutoff+10*time.Minute, true
	}
	if !has {
		return ref{reason: "Pending"}
	}
	if now > deadline {
		return ref{failed: true, reason: "TimedOut", failedAt: deadline}
	}
	return ref{reason: "Pending", remaining: deadline - now}
}

// combo is one spec: bake length and timeout.
type combo struct{ length, timeout time.Duration }

func (c combo) spec() *rolloutv1alpha1.BakeSpec {
	sp := &rolloutv1alpha1.BakeSpec{}
	if c.length > 0 {
		sp.Time = dur(c.length)
	}
	if c.timeout > 0 {
		sp.Timeout = dur(c.timeout)
	}
	return sp
}

// report collects disagreements by kind: the first example of each and a count.
type report struct {
	first  map[string]string
	count  map[string]int
	evals  int64
	checks int64
}

func newReport() *report { return &report{first: map[string]string{}, count: map[string]int{}} }

func (r *report) bad(kind, detail string) {
	if r.count[kind] == 0 {
		r.first[kind] = detail
	}
	r.count[kind]++
}

func (r *report) finish(t *testing.T) {
	t.Helper()
	kinds := make([]string, 0, len(r.count))
	for k := range r.count {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		t.Errorf("%s (%d times), first: %s", k, r.count[k], r.first[k])
	}
}

// judge asks the real Evaluate for st at now with cutoff co and spec c, compares it
// with the reference, and returns the result. rs are the readings behind st.
func (rp *report) judge(st rolloutv1alpha1.HealthCheckStatus, rs []reading, c combo, co, now time.Duration) Result {
	got := EvaluateFor(st, c.spec(), at(co), &genReader, nil, at(now))
	want := refJudge(rs, c.length, c.timeout, co, now)
	rp.evals++
	ctx := fmt.Sprintf("%s L=%v T=%v cutoff=%v now=%v: got %+v, ref %+v", histString(rs), c.length, c.timeout, co, now, got, want)
	switch {
	case got.Baked != want.baked || got.Failed != want.failed || got.NotApplicable != want.notApplicable || got.Reason != want.reason:
		rp.bad(fmt.Sprintf("verdict: code %s, reference %s", label(got), label2(want)), ctx)
	case got.Remaining != want.remaining:
		rp.bad("remaining differs from the reference ("+want.reason+")", ctx)
	}
	if got.Failed && got.FailedAt != at(want.failedAt) {
		rp.bad("failedAt differs from the reference", ctx)
	}
	if !got.Failed && !got.FailedAt.IsZero() {
		rp.bad("INVARIANT FailedAt set without a failure", ctx)
	}
	if got.Baked && !want.baked {
		rp.bad("INVARIANT Baked without the Healthy time", ctx)
	}
	if got.Length != c.length {
		rp.bad("length", ctx)
	}
	// Remaining is exact.
	if got.Remaining > 0 {
		later := EvaluateFor(st, c.spec(), at(co), &genReader, nil, at(now).Add(got.Remaining))
		rp.evals++
		switch got.Reason {
		case "Baking":
			if !later.Baked {
				// the deadline came first: still Baking exactly at it, TimedOut just past it
				after := EvaluateFor(st, c.spec(), at(co), &genReader, nil, at(now).Add(got.Remaining+time.Nanosecond))
				rp.evals++
				if c.timeout == 0 || later.Failed || later.Reason != "Baking" || !after.Failed || after.Reason != ReasonTimedOut {
					rp.bad("INVARIANT Baking: neither Baked at now+Remaining nor TimedOut just past the deadline", ctx+fmt.Sprintf(" later %+v after %+v", later, after))
				}
			}
		case "Pending":
			if later.Failed || later.Reason != "Pending" || later.Remaining != 0 {
				rp.bad("INVARIANT Pending: not Pending at the deadline", ctx+fmt.Sprintf(" later %+v", later))
			}
			after := EvaluateFor(st, c.spec(), at(co), &genReader, nil, at(now).Add(got.Remaining+time.Nanosecond))
			rp.evals++
			if !after.Failed || after.Reason != ReasonTimedOut {
				rp.bad("INVARIANT Pending: not TimedOut just past the deadline", ctx+fmt.Sprintf(" after %+v", after))
			}
		}
	}
	return got
}

func label(r Result) string {
	switch {
	case r.Baked:
		return "Baked"
	case r.Failed:
		return "Failed/" + r.Reason
	case r.NotApplicable:
		return "NotApplicable"
	}
	return r.Reason
}

func label2(r ref) string {
	switch {
	case r.baked:
		return "Baked"
	case r.failed:
		return "Failed/" + r.reason
	case r.notApplicable:
		return "NotApplicable"
	}
	return r.reason
}

// step checks that nothing moved backwards between two instants with no reading in
// between.
func (rp *report) step(prev, cur Result, ctx string) {
	rp.checks++
	switch {
	case prev.NotApplicable && !cur.NotApplicable:
		rp.bad("INVARIANT monotone: NotApplicable became "+label(cur), ctx)
	case prev.Baked && !cur.Baked:
		rp.bad("INVARIANT monotone: Baked became "+label(cur), ctx)
	case prev.Failed && (!cur.Failed || cur.Reason != prev.Reason):
		rp.bad("INVARIANT monotone: Failed became "+label(cur), ctx)
	case prev.Reason == "Baking" && !(cur.Baked || cur.Reason == "Baking" || (cur.Failed && cur.Reason == ReasonTimedOut)):
		rp.bad("INVARIANT monotone: Baking became "+label(cur), ctx)
	case prev.Reason == "Pending" && !prev.Failed && !(cur.Reason == "Pending" || cur.Failed):
		rp.bad("INVARIANT monotone: Pending became "+label(cur)+" without a reading", ctx)
	}
}

// cutoffOrder checks the two cutoff invariants for one history, instant and spec:
// res is indexed like cutoffs (ascending).
func (rp *report) cutoffOrder(res []Result, cutoffs []time.Duration, ctx string) {
	for i := 0; i+1 < len(res); i++ {
		a, b := res[i], res[i+1] // a: earlier cutoff, b: later
		rp.checks++
		if b.Failed && b.Reason == ReasonUnhealthy && !(a.Failed && a.Reason == ReasonUnhealthy) {
			rp.bad("INVARIANT later cutoff fails on an error the earlier one did not", ctx+fmt.Sprintf(" cutoffs %v < %v", cutoffs[i], cutoffs[i+1]))
		}
		if b.Baked && !(a.Baked || a.Failed) {
			rp.bad("INVARIANT Baked from a later cutoff but neither Baked nor Failed from an earlier one", ctx+fmt.Sprintf(" cutoffs %v < %v: %+v / %+v", cutoffs[i], cutoffs[i+1], a, b))
		}
	}
}

// ---------------------------------------------------------------------------
// Bounded exhaustive enumeration

func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

var genCombos = func() []combo {
	out := make([]combo, 0, 9)
	for _, l := range []time.Duration{0, m, 3 * m} {
		for _, to := range []time.Duration{0, m, 2 * m} {
			out = append(out, combo{l, to})
		}
	}
	return out
}()

type enumerator struct {
	rp       *report
	ticks    int
	cutoffs  []time.Duration
	leaves   int64
	prevRes  [][]Result // [combo][cutoff]
	prevOK   bool
	prevNow  time.Duration
	readings []reading
	shard    int // -1: all first-tick options
}

// instant judges the current history at now for every spec and cutoff, and chains
// the step invariant from the previous instant when no reading came in between.
func (e *enumerator) instant(st rolloutv1alpha1.HealthCheckStatus, now time.Duration, chain bool) {
	cur := make([][]Result, len(genCombos))
	for ci, c := range genCombos {
		cur[ci] = make([]Result, len(e.cutoffs))
		for i, co := range e.cutoffs {
			if co > now {
				// A cutoff in the future of the instant is not a state the code meets.
				cur[ci][i] = Result{}
				continue
			}
			r := e.rp.judge(st, e.readings, c, co, now)
			cur[ci][i] = r
			if chain && e.prevOK {
				e.rp.step(e.prevRes[ci][i], r, fmt.Sprintf("%s L=%v T=%v cutoff=%v %v -> %v", histString(e.readings), c.length, c.timeout, co, e.prevNow, now))
			}
		}
		var valid []Result
		var vc []time.Duration
		for i, co := range e.cutoffs {
			if co <= now {
				valid = append(valid, cur[ci][i])
				vc = append(vc, co)
			}
		}
		e.rp.cutoffOrder(valid, vc, fmt.Sprintf("%s L=%v T=%v now=%v", histString(e.readings), c.length, c.timeout, now))
	}
	e.prevRes, e.prevNow, e.prevOK = cur, now, true
}

func (e *enumerator) options(tick int) []*reading {
	now := time.Duration(tick) * m
	opts := []*reading{nil, {at: now, st: hh}, {at: now, st: pp}, {at: now, st: uu}}
	// The members of what the check observes: a join, or a leave, on a Healthy or a
	// Pending reading.
	for _, st := range []rolloutv1alpha1.HealthStatus{hh, pp} {
		opts = append(opts, &reading{at: now, st: st, id: idJoin}, &reading{at: now, st: st, id: idLeave})
	}
	// The generic reconciler left the reader's entry, or another pair's, before a Healthy or Pending reading.
	for _, st := range []rolloutv1alpha1.HealthStatus{hh, pp} {
		opts = append(opts, &reading{at: now, st: st, ent: entMatch}, &reading{at: now, st: st, ent: entOther})
	}
	// An observed-not-ready Pending (the objects were read, one is not ready), with and without a join.
	opts = append(opts, &reading{at: now, st: pp, nr: true}, &reading{at: now, st: pp, nr: true, id: idJoin})
	// The objects' own ready time on a Healthy reading, with and without a join.
	opts = append(opts, &reading{at: now, st: hh, rdy: rdySkew})
	for _, rd := range []int{rdyBack, rdyOld, rdyFuture} {
		opts = append(opts, &reading{at: now, st: hh, rdy: rd}, &reading{at: now, st: hh, id: idJoin, rdy: rd})
	}
	seen := map[time.Duration]bool{}
	for _, et := range []time.Duration{now, now - half, now - m, 0} {
		if et < 0 || seen[et] {
			continue
		}
		seen[et] = true
		x := et
		opts = append(opts, &reading{at: now, st: uu, err: &x})
	}
	return opts
}

func (e *enumerator) walk(tick int, x sim) {
	if tick == e.ticks {
		e.leaves++
		// Quiet tail: no more readings, the clock runs past every timeout, the 10 minute default included.
		for k := 1; k <= 13; k++ {
			e.instant(x.st, time.Duration(e.ticks-1+k)*m, true)
		}
		return
	}
	saveRes, saveOK, saveNow := e.prevRes, e.prevOK, e.prevNow
	for oi, o := range e.options(tick) {
		if tick == 0 && e.shard >= 0 && oi != e.shard {
			continue // BAKE_GEN_SHARD: one first-tick option per run, so a long run can be split
		}
		next := x
		if o != nil {
			next = x.clone()
			next.write(*o)
			e.readings = append(e.readings, *o)
			e.prevOK = false // a reading starts a new status: chain from here
		} else {
			e.prevRes, e.prevOK, e.prevNow = saveRes, saveOK, saveNow
		}
		base := time.Duration(tick) * m
		e.instant(next.st, base, o == nil)
		e.instant(next.st, base+half, true)
		e.walk(tick+1, next)
		if o != nil {
			e.readings = e.readings[:len(e.readings)-1]
		}
	}
	e.prevRes, e.prevOK, e.prevNow = saveRes, saveOK, saveNow
}

func TestGeneratedHistoriesExhaustive(t *testing.T) {
	n := envInt("BAKE_GEN_TICKS", 3)
	if testing.Short() && n > 2 {
		n = 2
	}
	e := &enumerator{rp: newReport(), ticks: n, shard: envInt("BAKE_GEN_SHARD", -1)}
	for co := time.Duration(0); co <= time.Duration(n)*m+m; co += half {
		e.cutoffs = append(e.cutoffs, co)
	}
	start := time.Now()
	e.walk(0, sim{})
	t.Logf("ticks=%d: %d complete histories, %d Evaluate calls, %d step/cutoff invariant checks, %v", n, e.leaves, e.rp.evals, e.rp.checks, time.Since(start).Round(time.Millisecond))
	e.rp.finish(t)
}

// ---------------------------------------------------------------------------
// Long histories

// decode turns fuzz bytes into a history: each pair of bytes is (gap, kind).
func decode(data []byte) (rs []reading, now time.Duration) {
	var at time.Duration
	for i := 0; i+1 < len(data) && len(rs) < 80; i += 2 {
		at += time.Duration(data[i]%6) * 10 * time.Second
		k := data[i+1]
		r := reading{at: at}
		r.rdy = int(data[i]/6) % 5
		r.nr = data[i]/30%2 == 1
		if data[i]%7 == 6 {
			r.ent = 1 + int(data[i]/7)%2
		}
		switch k % 8 {
		case 0, 1, 2:
			r.st = hh
		case 3, 4, 5:
			r.st = pp
		case 6:
			r.st = uu // no error time: held Pending
		case 7:
			r.st = uu
			e := at - time.Duration(k/8%8)*30*time.Second
			if e < 0 {
				e = 0
			}
			r.err = &e
		}
		switch k / 64 {
		case 1:
			r.id = idJoin
		case 2:
			r.id = idLeave
		case 3:
			r.legacy = len(rs) == 0
		}
		rs = append(rs, r)
	}
	if len(rs) > 0 {
		now = rs[len(rs)-1].at
	}
	return rs, now
}

// runHistory drives a whole history and judges it after every reading and at a few
// instants after the last one, for several cutoffs and specs.
func runHistory(rp *report, rs []reading, cutoffs []time.Duration, combos []combo) {
	var x sim
	for i, r := range rs {
		x.write(r)
		st := x.st
		end := r.at + 5*time.Minute
		if i+1 < len(rs) && rs[i+1].at < end {
			end = rs[i+1].at
		}
		for _, c := range combos {
			var prev []Result
			var prevNow time.Duration
			for xt := r.at; ; xt += 17 * time.Second {
				if xt > end {
					xt = end
				}
				var cur []Result
				var valid []time.Duration
				for _, co := range cutoffs {
					if co > xt {
						continue
					}
					res := rp.judge(st, rs[:i+1], c, co, xt)
					cur = append(cur, res)
					valid = append(valid, co)
					if prev != nil && len(prev) == len(cur) {
						rp.step(prev[len(cur)-1], res, fmt.Sprintf("%s L=%v T=%v cutoff=%v %v -> %v", histString(rs[:i+1]), c.length, c.timeout, co, prevNow, xt))
					}
				}
				rp.cutoffOrder(cur, valid, fmt.Sprintf("%s L=%v T=%v now=%v", histString(rs[:i+1]), c.length, c.timeout, xt))
				prev, prevNow = cur, xt
				if xt == end {
					break
				}
			}
		}
	}
}

// TestGeneratedLongHistories flaps a check with seeded pseudo-random gaps, statuses
// and joins and leaves of what it observes, and holds the code to the reference and
// the invariants. (No cap of any kind is left to reach: every history is exact.)
func TestGeneratedLongHistories(t *testing.T) {
	rp := newReport()
	var cutoffs []time.Duration
	for co := time.Duration(0); co <= 20*time.Minute; co += 2 * time.Minute {
		cutoffs = append(cutoffs, co)
	}
	combos := []combo{{0, 0}, {5 * m, 0}, {10 * m, 0}, {15 * m, 3 * m}, {40 * m, 2 * m}}
	seed := uint64(1)
	rnd := func(n uint64) uint64 {
		seed = seed*6364136223846793005 + 1442695040888963407
		return (seed >> 33) % n
	}
	for run := 0; run < 40; run++ {
		var rs []reading
		var at time.Duration
		n := 20 + int(rnd(90))
		for i := 0; i < n; i++ {
			at += time.Duration(1+rnd(12)) * 5 * time.Second
			r := reading{at: at}
			switch k := rnd(10); {
			case k < 4:
				r.st = hh
			case k < 9:
				r.st = pp
			default:
				// an old error, or none yet
				r.st = uu
				if rnd(2) == 0 {
					e := time.Duration(rnd(uint64(at/time.Second)+1)) * time.Second
					r.err = &e
				}
			}
			switch rnd(8) {
			case 0:
				r.id = idJoin
			case 1:
				r.id = idLeave
			}
			r.legacy = i == 0 && run%2 == 1
			if r.st == hh {
				r.rdy = int(rnd(5))
			}
			r.nr = r.st == pp && rnd(3) == 0
			if rnd(5) == 0 {
				r.ent = 1 + int(rnd(2))
			}
			rs = append(rs, r)
		}
		runHistory(rp, rs, cutoffs, combos)
	}
	t.Logf("%d Evaluate calls, %d invariant checks", rp.evals, rp.checks)
	rp.finish(t)
}

// FuzzBakeHistory is the native fuzz target: any byte string is a history. The seed
// corpus runs in the normal test run; `go test -run xxx -fuzz FuzzBakeHistory
// -fuzztime 5m ./pkg/bake` explores further.
func FuzzBakeHistory(f *testing.F) {
	f.Add([]byte{0, 0, 6, 0, 6, 0, 6, 0, 6, 0, 6, 0})
	f.Add([]byte{3, 0, 5, 3, 5, 0, 5, 3, 5, 0, 5, 3, 5, 0, 5, 3, 5, 0, 5, 3, 5, 0, 5, 3, 5, 0, 5, 3, 5, 0, 5, 3})
	f.Add([]byte{1, 0, 1, 7, 1, 0, 1, 15, 2, 0})
	f.Add([]byte{0, 3, 5, 0, 5, 4, 5, 6, 5, 3, 5, 6, 5, 3})
	f.Add([]byte{0, 7, 4, 3, 4, 6, 4, 3, 4, 6, 4, 3, 4, 0, 4, 0, 4, 0})
	f.Add([]byte{2, 0, 5, 64, 5, 64, 5, 128, 5, 0, 3, 3, 3, 0})
	f.Add([]byte{1, 192, 3, 0, 2, 0, 5, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		rs, now := decode(data)
		if len(rs) == 0 {
			return
		}
		var cutoffs []time.Duration
		for co := time.Duration(0); co <= now+time.Minute; co += 45 * time.Second {
			cutoffs = append(cutoffs, co)
		}
		if len(cutoffs) > 40 {
			var c2 []time.Duration
			step := len(cutoffs) / 20
			for i := 0; i < len(cutoffs); i += step {
				c2 = append(c2, cutoffs[i])
			}
			cutoffs = c2
		}
		rp := newReport()
		runHistory(rp, rs, cutoffs, []combo{{0, 0}, {m, 0}, {3 * m, m}, {5 * m, 2 * m}})
		rp.finish(t)
	})
}
