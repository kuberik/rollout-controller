package bake

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

var t0 = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

const (
	m  = time.Minute
	s  = time.Second
	hh = rolloutv1alpha1.HealthStatusHealthy
	pp = rolloutv1alpha1.HealthStatusPending
	uu = rolloutv1alpha1.HealthStatusUnhealthy
)

func at(d time.Duration) time.Time         { return t0.Add(d) }
func tp(d time.Duration) *metav1.Time      { x := metav1.NewTime(at(d)); return &x }
func dur(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }
func pct(p int32) *int32                   { return &p }

// status builds a check status; nil pointers stay unset.
type status struct {
	s                               rolloutv1alpha1.HealthStatus
	change, healthySince, evaluated *time.Duration
	observedCount                   *int32         // status.observed.count; nil: no identity stored
	filledAt                        *time.Duration // status.observed.filledAt: when the set went from empty to filled
	err                             *time.Duration
	message                         string                            // status.message ("": none)
	ents                            []rolloutv1alpha1.ObservedRollout // status.observedRollouts
}

func p(d time.Duration) *time.Duration { return &d }

func i32(n int32) *int32 { return &n }

func (x status) build() rolloutv1alpha1.HealthCheckStatus {
	out := rolloutv1alpha1.HealthCheckStatus{Status: x.s}
	conv := func(d *time.Duration) *metav1.Time {
		if d == nil {
			return nil
		}
		return tp(*d)
	}
	out.LastChangeTime, out.HealthySince = conv(x.change), conv(x.healthySince)
	out.LastEvaluatedTime, out.LastErrorTime = conv(x.evaluated), conv(x.err)
	if x.observedCount != nil {
		out.Observed = &rolloutv1alpha1.HealthCheckObserved{Hash: "h", Count: *x.observedCount, FilledAt: conv(x.filledAt)}
	}
	if x.message != "" {
		m := x.message
		out.Message = &m
	}
	out.ObservedRollouts = x.ents
	return out
}

var evalCutoff = at(m)

type want struct {
	baked, failed bool
	notApplicable bool
	reason        string
	remaining     time.Duration
	length        time.Duration // 0: not checked
}

type evalCase struct {
	name    string
	st      status
	spec    *rolloutv1alpha1.BakeSpec
	percent *int32
	now     time.Duration
	want    want
}

// readerCase is an evalCase judged by a reader; reader nil: the cutoff alone decides.
type readerCase struct {
	evalCase
	reader *Reader
}

// evaluateCases is the table shared with the dashboard's TypeScript mirror
// (see TestWriteSharedCases).
func evaluateCases() []evalCase {
	ten := &rolloutv1alpha1.BakeSpec{Time: dur(10 * m)}
	hold := &rolloutv1alpha1.BakeSpec{Time: dur(10 * m), Timeout: dur(15 * m)} // absolute: the deadline is cutoff + 15m = 16m
	cases := []evalCase{
		{"healthy since the cutoff, bake not done", status{s: hh, change: p(2 * m), healthySince: p(2 * m), evaluated: p(5 * m)}, ten, nil, 5 * m, want{reason: "Baking", remaining: 7 * m, length: 10 * m}},
		{"healthy for the whole length", status{s: hh, change: p(2 * m), healthySince: p(2 * m), evaluated: p(13 * m)}, ten, nil, 12 * m, want{baked: true, reason: "Baked", length: 10 * m}},
		{"healthy exactly the length", status{s: hh, healthySince: p(2 * m), evaluated: p(12 * m)}, ten, nil, 12 * m, want{baked: true, reason: "Baked", length: 10 * m}},
		{"healthy since before the cutoff counts from the cutoff", status{s: hh, healthySince: p(30 * s), evaluated: p(5 * m)}, ten, nil, 5 * m, want{reason: "Baking", remaining: 6 * m, length: 10 * m}},
		{"no bake spec: baked at the first fresh Healthy reading", status{s: hh, healthySince: p(2 * m), evaluated: p(2*m + s)}, nil, nil, 2*m + s, want{baked: true, reason: "Baked"}},
		{"no bake spec, reading not after the cutoff: not baked", status{s: hh, healthySince: p(30 * s), evaluated: p(m)}, nil, nil, 3 * m, want{reason: "Pending"}},
		{"stale Healthy (evaluated before the cutoff) is not fresh", status{s: hh, healthySince: p(30 * s), evaluated: p(50 * s)}, ten, nil, 20 * m, want{reason: "Pending", length: 10 * m}},
		{"reading exactly at the cutoff is not fresh (strict)", status{s: hh, healthySince: p(2 * m), evaluated: p(m)}, ten, nil, 20 * m, want{reason: "Pending", length: 10 * m}},
		{"a provider without healthySince falls back to lastChangeTime", status{s: hh, change: p(2 * m), evaluated: p(14 * m)}, ten, nil, 13 * m, want{baked: true, reason: "Baked", length: 10 * m}},
		{"patch scales the length: 25% of 10m is 2m30s", status{s: hh, healthySince: p(2 * m), evaluated: p(4 * m)}, ten, pct(25), 4 * m, want{reason: "Baking", remaining: 30 * s, length: 150 * s}},
		{"patch: baked after the scaled length", status{s: hh, healthySince: p(2 * m), evaluated: p(5 * m)}, ten, pct(25), 5 * m, want{baked: true, reason: "Baked", length: 150 * s}},
		{"minTime floors a scaled bake", status{s: hh, healthySince: p(2 * m), evaluated: p(4 * m)}, &rolloutv1alpha1.BakeSpec{Time: dur(10 * m), MinTime: dur(4 * m)}, pct(10), 4 * m, want{reason: "Baking", remaining: 2 * m, length: 4 * m}},
		{"100 percent is no scaling", status{s: hh, healthySince: p(2 * m), evaluated: p(5 * m)}, ten, pct(100), 5 * m, want{reason: "Baking", remaining: 7 * m, length: 10 * m}},
		{"scaling never goes below a second", status{s: hh, healthySince: p(2 * m), evaluated: p(2*m + 500*time.Millisecond)}, &rolloutv1alpha1.BakeSpec{Time: dur(10 * s)}, pct(1), 2*m + 500*time.Millisecond, want{reason: "Baking", remaining: 500 * time.Millisecond, length: s}},

		// Pending does not stop the clock: nothing is subtracted.
		{"a Pending stretch in the middle does not delay the bake", status{s: hh, change: p(8 * m), healthySince: p(2 * m), evaluated: p(12 * m)}, ten, nil, 12 * m, want{baked: true, reason: "Baked", length: 10 * m}},
		{"while Pending the check is not Baked, nothing fails without a timeout", status{s: pp, change: p(8 * m), healthySince: p(2 * m), evaluated: p(9 * m)}, ten, nil, 9 * m, want{reason: "Pending", length: 10 * m}},
		{"a provider that was blind for most of the bake still bakes on time", status{s: hh, change: p(2 * m), healthySince: p(2 * m), evaluated: p(3 * m)}, ten, nil, 12 * m, want{baked: true, reason: "Baked", length: 10 * m}},
		{"healthySince restarted by a change counts from the restart", status{s: hh, change: p(2 * m), healthySince: p(9 * m), evaluated: p(10 * m)}, ten, nil, 10 * m, want{reason: "Baking", remaining: 9 * m, length: 10 * m}},

		// Unhealthy.
		{"unhealthy always fails (error after the cutoff)", status{s: uu, change: p(3 * m), evaluated: p(3 * m), err: p(3 * m)}, ten, nil, 4 * m, want{failed: true, reason: ReasonUnhealthy, length: 10 * m}},
		{"the error witness survives recovery", status{s: hh, healthySince: p(5 * m), evaluated: p(6 * m), err: p(3 * m)}, ten, nil, 6 * m, want{failed: true, reason: ReasonUnhealthy, length: 10 * m}},
		{"an error at the cutoff is not after it (strict)", status{s: hh, healthySince: p(2 * m), evaluated: p(5 * m), err: p(m)}, ten, nil, 5 * m, want{reason: "Baking", remaining: 7 * m, length: 10 * m}},
		{"an error before the cutoff is an earlier attempt's", status{s: hh, healthySince: p(2 * m), evaluated: p(5 * m), err: p(30 * s)}, ten, nil, 5 * m, want{reason: "Baking", remaining: 7 * m, length: 10 * m}},

		// Timeout: the bake must finish in time. Not Baked after cutoff + timeout
		// (absolute, from the attempt's start; here 1m + 15m = 16m) fails TimedOut, whatever happened meanwhile.
		{"not Baked past cutoff + timeout fails TimedOut", status{s: pp, change: p(30 * s), evaluated: p(2 * m)}, hold, nil, 16*m + s, want{failed: true, reason: ReasonTimedOut, length: 10 * m}},
		{"not Healthy yet, before the deadline", status{s: pp, evaluated: p(2 * m)}, hold, nil, 3 * m, want{reason: "Pending", remaining: 13 * m, length: 10 * m}},
		{"the deadline exactly is not past it", status{s: pp, evaluated: p(2 * m)}, hold, nil, 16 * m, want{reason: "Pending", length: 10 * m}},
		{"no timeout: waits", status{s: pp, evaluated: p(50 * s)}, ten, nil, 90 * m, want{reason: "Pending", length: 10 * m}},
		{"no timeout, still Unhealthy from before the cutoff: default deadline (cutoff + 10m)", status{s: uu, err: p(30 * s), evaluated: p(2 * m)}, ten, nil, 5 * m, want{reason: "Pending", remaining: 6 * m, length: 10 * m}},
		{"no timeout, still Unhealthy from before the cutoff, past the default fails TimedOut", status{s: uu, err: p(30 * s), evaluated: p(12 * m)}, ten, nil, 12 * m, want{failed: true, reason: ReasonTimedOut, length: 10 * m}},
		{"no timeout, stale Unhealthy (read before the cutoff) waits", status{s: uu, err: p(30 * s), evaluated: p(50 * s)}, ten, nil, 90 * m, want{reason: "Pending", length: 10 * m}},
		{"an explicit timeout wins over the default", status{s: uu, err: p(30 * s), evaluated: p(2 * m)}, hold, nil, 5 * m, want{reason: "Pending", remaining: 11 * m, length: 10 * m}},
		{"Healthy but stale past the deadline fails TimedOut", status{s: hh, healthySince: p(30 * s), evaluated: p(50 * s)}, hold, nil, 17 * m, want{failed: true, reason: ReasonTimedOut, length: 10 * m}},
		{"Healthy again too late for the deadline: still Baking is TimedOut", status{s: hh, healthySince: p(12 * m), evaluated: p(17 * m)}, hold, nil, 17 * m, want{failed: true, reason: ReasonTimedOut, length: 10 * m}},
		{"Healthy since 9m: the deadline (16m) comes before the end of the bake (19m)", status{s: hh, healthySince: p(9 * m), evaluated: p(10 * m)}, hold, nil, 10 * m, want{reason: "Baking", remaining: 6 * m, length: 10 * m}},
		{"Baked stays Baked after the deadline", status{s: hh, healthySince: p(2 * m), evaluated: p(17 * m)}, hold, nil, 17 * m, want{baked: true, reason: "Baked", length: 10 * m}},
		{"Baking inside the deadline: the end of the bake is first", status{s: hh, healthySince: p(2 * m), evaluated: p(5 * m)}, hold, nil, 5 * m, want{reason: "Baking", remaining: 7 * m, length: 10 * m}},
		{"a patch shortens the length but never the timeout: the deadline stays cutoff + 15m", status{s: pp, evaluated: p(2 * m)}, hold, pct(25), 8*m + 30*s + s, want{reason: "Pending", remaining: 7*m + 29*s, length: 150 * s}},
		{"a patch: past the unscaled deadline fails", status{s: pp, evaluated: p(2 * m)}, hold, pct(25), 16*m + s, want{failed: true, reason: ReasonTimedOut, length: 150 * s}},
		{"a timeout shorter than the bake can never be met: Healthy, Baking, failed at the deadline", status{s: hh, healthySince: p(2 * m), evaluated: p(5 * m)}, &rolloutv1alpha1.BakeSpec{Time: dur(10 * m), Timeout: dur(5 * m)}, nil, 7 * m, want{failed: true, reason: ReasonTimedOut, length: 10 * m}},
		{"no length: the deadline is cutoff + timeout", status{s: pp, evaluated: p(2 * m)}, &rolloutv1alpha1.BakeSpec{Timeout: dur(5 * m)}, nil, 6*m + s, want{failed: true, reason: ReasonTimedOut}},
		{"Unhealthy, the default is measured from the cutoff, not from a change", status{s: uu, change: p(5 * m), err: p(30 * s), evaluated: p(6 * m)}, ten, nil, 10 * m, want{reason: "Pending", remaining: m, length: 10 * m}},
		{"Unhealthy past the default fails", status{s: uu, change: p(5 * m), err: p(30 * s), evaluated: p(16 * m)}, ten, nil, 16*m + s, want{failed: true, reason: ReasonTimedOut, length: 10 * m}},
		{"no timeout waits, even Pending past an hour", status{s: pp, healthySince: p(2 * m), change: p(8 * m), evaluated: p(70 * m)}, ten, nil, 70 * m, want{reason: "Pending", length: 10 * m}},
		// The deadline runs while the check has something to look at: from the later of the cutoff and
		// the time its observed set went from empty to filled (a step check has no pods before its step).
		{"a step check filled at 13m: the deadline is 13m + 15m, not the cutoff's 16m", status{s: pp, observedCount: i32(2), filledAt: p(13 * m), evaluated: p(14 * m)}, hold, nil, 20 * m, want{reason: "Pending", remaining: 8 * m, length: 10 * m}},
		{"filled at 13m, not baked by 28m: TimedOut from the fill", status{s: pp, observedCount: i32(2), filledAt: p(13 * m), evaluated: p(28 * m)}, hold, nil, 28*m + s, want{failed: true, reason: ReasonTimedOut, length: 10 * m}},
		{"Healthy since the fill, baking: the end of the bake is first", status{s: hh, observedCount: i32(2), filledAt: p(13 * m), healthySince: p(13 * m), evaluated: p(14 * m)}, hold, nil, 14 * m, want{reason: "Baking", remaining: 9 * m, length: 10 * m}},
		{"filled before the cutoff: the cutoff counts", status{s: pp, observedCount: i32(2), filledAt: p(30 * s), evaluated: p(2 * m)}, hold, nil, 16*m + s, want{failed: true, reason: ReasonTimedOut, length: 10 * m}},
		{"no fill recorded (a status written by an older build): from the cutoff", status{s: pp, observedCount: i32(2), evaluated: p(2 * m)}, hold, nil, 16*m + s, want{failed: true, reason: ReasonTimedOut, length: 10 * m}},
		{"empty again after a fill: nothing to look at, no deadline running", status{s: pp, observedCount: i32(0), filledAt: p(13 * m), evaluated: p(40 * m)}, hold, nil, 50 * m, want{notApplicable: true, reason: ReasonNothingSelected, length: 10 * m}},
		// A label selector that selects nothing: nothing to check, nothing that can fail.
		{"nothing selected, read after the cutoff: not applicable", status{s: pp, observedCount: i32(0), evaluated: p(2 * m)}, hold, nil, 3 * m, want{notApplicable: true, reason: ReasonNothingSelected, length: 10 * m}},
		{"nothing selected, and a timeout long past: still not applicable, it cannot fail", status{s: pp, observedCount: i32(0), change: p(2 * m), evaluated: p(50 * m)}, hold, nil, 60 * m, want{notApplicable: true, reason: ReasonNothingSelected, length: 10 * m}},
		{"nothing selected, but the reading is from before the cutoff: not known yet", status{s: pp, observedCount: i32(0), evaluated: p(30 * s)}, hold, nil, 3 * m, want{reason: "Pending", remaining: 13 * m, length: 10 * m}},
		{"something selected and Pending: waiting", status{s: pp, observedCount: i32(2), evaluated: p(2 * m)}, hold, nil, 3 * m, want{reason: "Pending", remaining: 13 * m, length: 10 * m}},
		{"a named object that is missing (a member standing for it) is Pending, not not applicable", status{s: pp, observedCount: i32(1), evaluated: p(2 * m)}, ten, nil, 3 * m, want{reason: "Pending", length: 10 * m}},
		{"nothing selected, with an error after the cutoff: the witness still fails", status{s: pp, observedCount: i32(0), err: p(2 * m), evaluated: p(2 * m)}, ten, nil, 3 * m, want{failed: true, reason: ReasonUnhealthy, length: 10 * m}},
		{"no bake spec and not Healthy: pending", status{s: pp, evaluated: p(50 * s)}, nil, nil, 5 * m, want{reason: "Pending"}},
		{"unevaluated check", status{}, ten, nil, 5 * m, want{reason: "Pending", length: 10 * m}},
	}
	return cases
}

// readerCases are the cases of the table of evaluateCases judged with no reader, plus the entry rule.
func readerCases() []readerCase {
	var out []readerCase
	for _, c := range evaluateCases() {
		out = append(out, readerCase{c, nil})
	}
	return append(out, entryRuleCases()...)
}

func entryRuleCases() []readerCase {
	ten := &rolloutv1alpha1.BakeSpec{Time: dur(10 * m)}
	hold := &rolloutv1alpha1.BakeSpec{Time: dur(10 * m), Timeout: dur(15 * m)}
	// A reading is also fresh for a reader whose own (deploymentId, attempt) entry the check carries and whose
	// status is not the reset. The reader judges Rollout n/r at (41, 1); no clock is involved.
	r41 := &Reader{Namespace: "n", Name: "r", DeploymentID: 41, Attempt: 1}
	e := func(name string, dep, att int64) []rolloutv1alpha1.ObservedRollout {
		return []rolloutv1alpha1.ObservedRollout{{Namespace: "n", Name: name, DeploymentID: dep, Attempt: att}}
	}
	reset := "Re-check for n/r attempt 1"
	stale := status{s: hh, healthySince: p(30 * s), evaluated: p(50 * s)} // read before the cutoff: not fresh by time
	withEnts := func(st status, msg string, ents []rolloutv1alpha1.ObservedRollout) status {
		st.message, st.ents = msg, ents
		return st
	}
	return []readerCase{
		{evalCase{"no reader, an entry changes nothing", withEnts(stale, "", e("r", 41, 1)), ten, nil, 20 * m, want{reason: "Pending", length: 10 * m}}, nil},
		{evalCase{"the reader's own entry makes a stale-by-time Healthy fresh (baked for the whole length)", withEnts(status{s: hh, healthySince: p(30 * s), evaluated: p(50 * s)}, "", e("r", 41, 1)), ten, nil, 20 * m, want{baked: true, reason: "Baked", length: 10 * m}}, r41},
		{evalCase{"attempt 1 of deployment 40 is not attempt 1 of deployment 41", withEnts(stale, "", e("r", 40, 1)), ten, nil, 20 * m, want{reason: "Pending", length: 10 * m}}, r41},
		{evalCase{"an entry of another attempt of the same deployment is not it", withEnts(stale, "", e("r", 41, 2)), ten, nil, 20 * m, want{reason: "Pending", length: 10 * m}}, r41},
		{evalCase{"an entry of another Rollout is not it", withEnts(stale, "", e("other", 41, 1)), ten, nil, 20 * m, want{reason: "Pending", length: 10 * m}}, r41},
		{evalCase{"no entry at all is not fresh", stale, ten, nil, 20 * m, want{reason: "Pending", length: 10 * m}}, r41},
		{evalCase{"the reset itself (Pending, Re-check for) is never a fresh reading", withEnts(status{s: pp, evaluated: p(50 * s)}, reset, e("r", 41, 1)), ten, nil, 20 * m, want{reason: "Pending", length: 10 * m}}, r41},
		{evalCase{"a Pending that is not the reset counts as an answer (the check observes nothing)", withEnts(status{s: pp, observedCount: i32(0), evaluated: p(50 * s)}, "nothing", e("r", 41, 1)), ten, nil, 20 * m, want{notApplicable: true, reason: ReasonNothingSelected, length: 10 * m}}, r41},
		{evalCase{"a reader with attempt 0 (before the counter) is never fresh by entry", withEnts(stale, "", e("r", 41, 0)), ten, nil, 20 * m, want{reason: "Pending", length: 10 * m}}, &Reader{Namespace: "n", Name: "r", DeploymentID: 41}},
		{evalCase{"a newer reading is fresh for any reader, entry or not", status{s: hh, healthySince: p(2 * m), evaluated: p(14 * m)}, ten, nil, 13 * m, want{baked: true, reason: "Baked", length: 10 * m}}, r41},
		{evalCase{"the timeout still ends a check the reader sees fresh but never Healthy", withEnts(status{s: pp, evaluated: p(50 * s)}, "slow", e("r", 41, 1)), hold, nil, 16*m + s, want{failed: true, reason: ReasonTimedOut, length: 10 * m}}, r41},
	}
}

func TestEvaluate(t *testing.T) {
	cutoff := evalCutoff
	cases := readerCases()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := EvaluateFor(c.st.build(), c.spec, cutoff, c.reader, c.percent, at(c.now))
			w := c.want
			if got.Baked != w.baked || got.Failed != w.failed || got.NotApplicable != w.notApplicable || got.Reason != w.reason ||
				got.Remaining != w.remaining || (w.length != 0 && got.Length != w.length) {
				t.Fatalf("got %+v, want %+v", got, w)
			}
		})
	}
}

type lengthCase struct {
	name string
	spec *rolloutv1alpha1.BakeSpec
	pct  *int32
	want time.Duration
}

func lengthCases() []lengthCase {
	return []lengthCase{
		{"no spec", nil, nil, 0},
		{"no time", &rolloutv1alpha1.BakeSpec{}, nil, 0},
		{"plain", &rolloutv1alpha1.BakeSpec{Time: dur(10 * m)}, nil, 10 * m},
		{"scaled", &rolloutv1alpha1.BakeSpec{Time: dur(40 * m)}, pct(25), 10 * m},
		{"floored at minTime", &rolloutv1alpha1.BakeSpec{Time: dur(40 * m), MinTime: dur(15 * m)}, pct(25), 15 * m},
		{"minTime below the scaled length changes nothing", &rolloutv1alpha1.BakeSpec{Time: dur(40 * m), MinTime: dur(2 * m)}, pct(25), 10 * m},
		{"zero percent is ignored", &rolloutv1alpha1.BakeSpec{Time: dur(40 * m)}, pct(0), 40 * m},
	}
}

func TestLength(t *testing.T) {
	for _, c := range lengthCases() {
		if got := Length(c.spec, c.pct); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestWriteSharedCases writes the cases above as the JSON fixture the dashboard's Go
// and TypeScript tests both read. Run it with BAKE_CASES_OUT=<path> to regenerate.
func TestWriteSharedCases(t *testing.T) {
	out := os.Getenv("BAKE_CASES_OUT")
	if out == "" {
		t.Skip("set BAKE_CASES_OUT to regenerate the shared fixture")
	}
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	msp := func(d *time.Duration) *int64 {
		if d == nil {
			return nil
		}
		v := ms(*d)
		return &v
	}
	specMs := func(sp *rolloutv1alpha1.BakeSpec) map[string]any {
		if sp == nil {
			return nil
		}
		o := map[string]any{}
		for k, d := range map[string]*metav1.Duration{"time": sp.Time, "minTime": sp.MinTime, "timeout": sp.Timeout} {
			if d != nil {
				o[k] = ms(d.Duration)
			}
		}
		return o
	}
	cases := readerCases()
	ev := make([]map[string]any, 0, len(cases))
	ln := make([]map[string]any, 0, len(cases))
	for _, c := range cases {
		st := map[string]any{"status": string(c.st.s)}
		for k, d := range map[string]*time.Duration{"lastChangeTime": c.st.change, "healthySince": c.st.healthySince, "lastEvaluatedTime": c.st.evaluated, "lastErrorTime": c.st.err} {
			if d != nil {
				st[k] = msp(d)
			}
		}
		if c.st.observedCount != nil {
			st["observedCount"] = int64(*c.st.observedCount)
		}
		if c.st.filledAt != nil {
			st["observedFilledAt"] = msp(c.st.filledAt)
		}
		if c.st.message != "" {
			st["message"] = c.st.message
		}
		if len(c.st.ents) > 0 {
			l := make([]map[string]any, 0, len(c.st.ents))
			for _, e := range c.st.ents {
				l = append(l, map[string]any{"namespace": e.Namespace, "name": e.Name, "deploymentId": e.DeploymentID, "attempt": e.Attempt})
			}
			st["observedRollouts"] = l
		}
		// Length 0 in a case means "not checked"; compute the real one so the mirror is held to it.
		res := EvaluateFor(c.st.build(), c.spec, evalCutoff, c.reader, c.percent, at(c.now))
		row := map[string]any{
			"name": c.name, "status": st, "spec": specMs(c.spec), "percent": c.percent,
			"cutoffMs": ms(evalCutoff.Sub(t0)), "nowMs": ms(c.now),
			"want": map[string]any{"baked": res.Baked, "failed": res.Failed, "notApplicable": res.NotApplicable, "reason": res.Reason, "remainingMs": ms(res.Remaining), "lengthMs": ms(res.Length)},
		}
		if c.reader != nil {
			row["reader"] = map[string]any{"namespace": c.reader.Namespace, "name": c.reader.Name, "deploymentId": c.reader.DeploymentID, "attempt": c.reader.Attempt}
		}
		ev = append(ev, row)
	}
	for _, c := range lengthCases() {
		ln = append(ln, map[string]any{"name": c.name, "spec": specMs(c.spec), "percent": c.pct, "wantMs": ms(c.want)})
	}
	doc := map[string]any{
		"about":    "Shared by pkg/bake (Go: rollout-dashboard pkg/kubernetes/bake_cases_test.go reads this file) and the TS mirror (bake-evaluate.test.ts). Times are ms offsets from an arbitrary t0; spec durations are ms. Generated from rollout-controller pkg/bake TestEvaluate and TestLength by TestWriteSharedCases (BAKE_CASES_OUT=<path>); the wanted results are the table's, asserted by TestEvaluate before they are written.",
		"evaluate": ev, "length": ln,
	}
	b, err := json.MarshalIndent(doc, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func obs(members ...string) *Observed { return &Observed{Members: members} }

// observe applies one provider write: the verdict and what the check observes, at d.
func observe(st *rolloutv1alpha1.HealthCheckStatus, next rolloutv1alpha1.HealthStatus, o *Observed, d time.Duration) {
	observeCreated(st, next, o, d, -time.Hour)
}

// observeCreated is observe for a check whose creationTimestamp is at c.
func observeCreated(st *rolloutv1alpha1.HealthCheckStatus, next rolloutv1alpha1.HealthStatus, o *Observed, d, c time.Duration) {
	Observe(st, next, o, at(d), at(c))
	st.Status = next
}

func TestObserveUnhealthyStoredAsPending(t *testing.T) {
	// An Unhealthy verdict that is stored as Pending (no error time) still ends the run of health.
	var u rolloutv1alpha1.HealthCheckStatus
	observe(&u, hh, nil, m)
	Observe(&u, uu, nil, at(2*m), at(-time.Hour)) // the provider's own verdict; the status it writes is Pending
	u.Status = pp
	if u.HealthySince != nil {
		t.Fatal("an Unhealthy verdict clears healthySince even when the written status is Pending")
	}
}

func since(st rolloutv1alpha1.HealthCheckStatus) string {
	if st.HealthySince == nil {
		return "unset"
	}
	return st.HealthySince.Time.Sub(t0).String()
}

func TestObserve(t *testing.T) {
	var st rolloutv1alpha1.HealthCheckStatus
	check := func(what string, want time.Duration) {
		t.Helper()
		if got := since(st); got != want.String() {
			t.Fatalf("%s: healthySince %s, want %s", what, got, want)
		}
	}
	unset := func(what string) {
		t.Helper()
		if st.HealthySince != nil {
			t.Fatalf("%s: healthySince %s, want unset", what, since(st))
		}
	}
	observe(&st, pp, obs("a"), m)
	unset("Pending before ever Healthy")
	observe(&st, hh, obs("a"), 2*m)
	check("first Healthy reading", 2*m)
	observe(&st, hh, obs("a"), 3*m)
	check("steady Healthy does not move it", 2*m)
	observe(&st, pp, obs("a"), 4*m)
	check("a plain Pending leaves it", 2*m)
	observe(&st, hh, obs("a"), 5*m)
	check("Healthy again after Pending leaves it", 2*m)
	// A member leaving is not a change.
	observe(&st, hh, obs("a", "b"), 6*m)
	check("a join while Healthy restarts at that reading", 6*m)
	observe(&st, hh, obs("b"), 7*m)
	check("a member leaving does not restart", 6*m)
	// A join while Pending clears it; it is set again at the next Healthy reading.
	observe(&st, pp, obs("b", "c"), 8*m)
	unset("a join with Pending clears it")
	observe(&st, pp, obs("b", "c"), 9*m)
	unset("still Pending")
	observe(&st, hh, obs("b", "c"), 10*m)
	check("set again at the next Healthy reading", 10*m)
	// Empty selection, then a new member: empty to non-empty is a join.
	observe(&st, pp, obs(), 11*m)
	check("the selection emptied: a leave", 10*m)
	observe(&st, hh, obs("d"), 12*m)
	check("empty to non-empty is a join, set at the same reading when Healthy", 12*m)
	// Unhealthy clears it.
	observe(&st, uu, obs("d"), 13*m)
	unset("Unhealthy clears")
	observe(&st, hh, obs("d"), 14*m)
	check("a new run of health", 14*m)
	// A provider with a constant subject passes nil: nothing but Unhealthy restarts it.
	var c rolloutv1alpha1.HealthCheckStatus
	observe(&c, hh, nil, m)
	observe(&c, pp, nil, 2*m)
	observe(&c, hh, nil, 3*m)
	if since(c) != m.String() {
		t.Fatalf("constant subject: %s", since(c))
	}
	// A status written by an older build: healthySince set, no identity stored. The provider's
	// first identity is a join: nothing is known about what the old healthySince was about.
	u := rolloutv1alpha1.HealthCheckStatus{Status: hh, HealthySince: tp(m)}
	observe(&u, pp, obs("x"), 5*m)
	if u.HealthySince != nil || u.Observed == nil {
		t.Fatalf("status written before the identity existed, first identity with Pending: %s %+v", since(u), u.Observed)
	}
	observe(&u, hh, obs("x"), 6*m)
	if since(u) != (6 * m).String() {
		t.Fatalf("set again at the next Healthy reading: %s", since(u))
	}
	// Healthy at the first reading: restarted at that reading.
	v := rolloutv1alpha1.HealthCheckStatus{Status: hh, HealthySince: tp(m)}
	observe(&v, hh, obs("x"), 5*m)
	if since(v) != (5 * m).String() {
		t.Fatalf("status written before the identity existed, first identity with Healthy: %s", since(v))
	}
	// A provider with no identity keeps it: nothing to compare.
	w := rolloutv1alpha1.HealthCheckStatus{Status: hh, HealthySince: tp(m)}
	observe(&w, hh, nil, 5*m)
	if since(w) != m.String() {
		t.Fatalf("no identity: %s", since(w))
	}
}

func TestObserveLargeSets(t *testing.T) {
	var members []string
	for i := 0; i < MaxObservedMembers+5; i++ {
		members = append(members, "m"+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	var st rolloutv1alpha1.HealthCheckStatus
	observe(&st, hh, obs(members...), m)
	if st.Observed.Members != nil {
		t.Fatal("a large set keeps no members")
	}
	// Any change of a large set restarts (never earlier than the truth), even a removal.
	observe(&st, hh, obs(members[1:]...), 2*m)
	if since(st) != (2 * m).String() {
		t.Fatalf("large set change: %s", since(st))
	}
	// A small set is exact.
	var sm rolloutv1alpha1.HealthCheckStatus
	observe(&sm, hh, obs("a", "b"), m)
	observe(&sm, hh, obs("a"), 2*m)
	if since(sm) != m.String() {
		t.Fatalf("small set removal: %s", since(sm))
	}
}

// rdy is an observation whose newest ready object became ready at d (the objects' own time).
func rdy(d time.Duration, members ...string) *Observed {
	r := at(d)
	return &Observed{Members: members, ReadySince: &r, ReadyBy: "pod x"}
}

func TestObserveFilledAt(t *testing.T) {
	at4 := func(st rolloutv1alpha1.HealthCheckStatus) string {
		if st.Observed == nil || st.Observed.FilledAt == nil {
			return "unset"
		}
		return st.Observed.FilledAt.Time.Sub(t0).String()
	}
	var st rolloutv1alpha1.HealthCheckStatus
	observe(&st, pp, obs(), m)
	observe(&st, pp, obs(), 2*m)
	if at4(st) != "unset" {
		t.Fatalf("still empty: not filled: %s", at4(st))
	}
	observe(&st, pp, obs("b"), 4*m)
	if at4(st) != (4 * m).String() {
		t.Fatalf("empty to filled at 4m: %s", at4(st))
	}
	observe(&st, hh, obs("b", "c"), 5*m)
	if at4(st) != (4 * m).String() {
		t.Fatalf("a later join keeps it: %s", at4(st))
	}
	observe(&st, pp, obs(), 6*m)
	observe(&st, pp, obs("d"), 7*m)
	if at4(st) != (4 * m).String() {
		t.Fatalf("refilled at 7m: the first fill stays: %s", at4(st))
	}
	st.Observed.FilledAt = nil // the reset of a new attempt cleared it: the set was empty
	observe(&st, pp, obs(), 8*m)
	observe(&st, pp, obs("e"), 9*m)
	if at4(st) != (9 * m).String() {
		t.Fatalf("the first fill of the next attempt: %s", at4(st))
	}

	// A set already filled at the first reading holds the check's creation time, however late
	// the first reading is; emptying and refilling it is no first fill.
	var f rolloutv1alpha1.HealthCheckStatus
	observeCreated(&f, pp, obs("a"), 10*m, -time.Hour)
	if at4(f) != (-time.Hour).String() {
		t.Fatalf("filled at the first reading: the check's creation time: %s", at4(f))
	}
	observeCreated(&f, pp, obs(), 11*m, -time.Hour)
	observeCreated(&f, pp, obs("a"), 12*m, -time.Hour)
	if at4(f) != (-time.Hour).String() {
		t.Fatalf("emptying and refilling it is no first fill: %s", at4(f))
	}

	// A check created during the attempt: its own creation time, not the reading's.
	var d rolloutv1alpha1.HealthCheckStatus
	observeCreated(&d, pp, obs("a"), 10*m, 3*m)
	if at4(d) != (3 * m).String() {
		t.Fatalf("created at 3m, first read at 10m: %s", at4(d))
	}

	// Skew: a creation time later than the first reading is not evidence of anything earlier
	// than the reading: the reading is used.
	var k rolloutv1alpha1.HealthCheckStatus
	observeCreated(&k, pp, obs("a"), 10*m, 10*m+5*time.Second)
	if at4(k) != (10 * m).String() {
		t.Fatalf("creation time after the reading: the reading is used: %s", at4(k))
	}

	// An unknown creation time (zero) falls back to the reading.
	var z rolloutv1alpha1.HealthCheckStatus
	Observe(&z, pp, obs("a"), at(10*m), time.Time{})
	if at4(z) != (10 * m).String() {
		t.Fatalf("unknown creation time: the reading is used: %s", at4(z))
	}

	// An empty-to-filled transition records the reading time even for an old check.
	var e rolloutv1alpha1.HealthCheckStatus
	observeCreated(&e, pp, obs(), 5*m, -time.Hour)
	observeCreated(&e, pp, obs("a"), 6*m, -time.Hour)
	if at4(e) != (6 * m).String() {
		t.Fatalf("empty to filled: the reading time: %s", at4(e))
	}
}

func TestObserveReadySince(t *testing.T) {
	check := func(st rolloutv1alpha1.HealthCheckStatus, what string, want time.Duration) {
		t.Helper()
		if got := since(st); got != want.String() {
			t.Fatalf("%s: healthySince %s, want %s", what, got, want)
		}
	}
	s := time.Second

	// A pod ready 20s before the first reading counts from its own time: no undercount.
	var st rolloutv1alpha1.HealthCheckStatus
	observe(&st, hh, rdy(m-20*s, "a"), m)
	check(st, "first Healthy reading takes the object's time, not the reading's", m-20*s)
	observe(&st, hh, rdy(m-20*s, "a"), 2*m)
	check(st, "steady", m-20*s)

	// A dip between two readings (the object became ready again later) restarts the clock
	// although no reading ever saw it.
	observe(&st, hh, rdy(3*m-10*s, "a"), 3*m)
	check(st, "the object's later ready time moves it forward", 3*m-10*s)
	// An earlier time than stored never moves it backwards within one Healthy run.
	observe(&st, hh, rdy(m, "a"), 4*m)
	check(st, "never backwards", 3*m-10*s)

	// A time in the future is clock skew: clamped to the reading.
	var f rolloutv1alpha1.HealthCheckStatus
	observe(&f, hh, rdy(10*m, "a"), m)
	check(f, "future time clamped to the reading", m)

	// A join while Pending clears it; the next Healthy reading takes the objects' times
	// (the correction of an observation-time value to the true time).
	observe(&st, pp, rdy(5*m-10*s, "a", "b"), 5*m)
	if st.HealthySince != nil {
		t.Fatalf("a join clears it: %s", since(st))
	}
	observe(&st, hh, rdy(5*m-10*s, "a", "b"), 6*m)
	check(st, "set again from the objects' time, but not before the join and the Pending reading at 5m (our own evidence)", 5*m)
	// Unhealthy clears it and the next run takes the objects' new time.
	observe(&st, uu, rdy(6*m, "a", "b"), 7*m)
	if st.HealthySince != nil {
		t.Fatalf("Unhealthy clears it: %s", since(st))
	}
	observe(&st, hh, rdy(8*m-5*s, "a", "b"), 8*m)
	check(st, "a new run of health", 8*m-5*s)

	// An object with no time (a StatefulSet): the observation rule for the first reading,
	// and a timed object's later time still moves it forward.
	var u rolloutv1alpha1.HealthCheckStatus
	untimed := func(d time.Duration, members ...string) *Observed {
		o := rdy(d, members...)
		o.Untimed = true
		return o
	}
	observe(&u, hh, untimed(m-20*s, "a", "sts"), m)
	check(u, "an untimed member: the reading's time", m)
	observe(&u, hh, untimed(2*m-5*s, "a", "sts"), 2*m)
	check(u, "a timed object's later time still restarts", 2*m-5*s)

	// No ready time at all: today's rule.
	var n rolloutv1alpha1.HealthCheckStatus
	observe(&n, hh, obs("a"), m)
	observe(&n, hh, obs("a"), 2*m)
	check(n, "no object time", m)
}

// The skew bound: an object's ready time is written by another clock; it reads early or late
// by the skew. Early must not end a bake early beyond one reading interval.
func TestObserveSkewBound(t *testing.T) {
	check := func(st rolloutv1alpha1.HealthCheckStatus, what string, want time.Duration) {
		t.Helper()
		if got := since(st); got != want.String() {
			t.Fatalf("%s: healthySince %s, want %s", what, got, want)
		}
	}
	s := time.Second

	// Unhealthy, Pending, then Healthy with the object's time 30s early of the truth
	// (it really recovered at 3m; it says 2m30s): never before the last non-Healthy reading (3m - 1 interval).
	var st rolloutv1alpha1.HealthCheckStatus
	observe(&st, hh, rdy(m, "a"), m)
	observe(&st, uu, rdy(m, "a"), 2*m)
	observe(&st, pp, rdy(m, "a"), 3*m)
	observe(&st, hh, rdy(3*m-30*s, "a"), 4*m) // truth 3m50s, skew 80s early: reads 2m30s
	check(st, "bounded by the last non-Healthy reading", 3*m)

	// A time after the bound is used as is.
	var u rolloutv1alpha1.HealthCheckStatus
	observe(&u, pp, obs("a"), m)
	observe(&u, hh, rdy(m+20*s, "a"), 2*m)
	check(u, "later than the last non-Healthy reading: the object's time", m+20*s)

	// The first reading of all has nothing to bound it: the object's time.
	var f rolloutv1alpha1.HealthCheckStatus
	observe(&f, hh, rdy(m-20*s, "a"), m)
	check(f, "first reading: no bound", m-20*s)

	// A member that joins on a Healthy reading: never before that reading.
	var j rolloutv1alpha1.HealthCheckStatus
	observe(&j, hh, rdy(m-20*s, "a"), m)
	observe(&j, hh, rdy(2*m-40*s, "a", "b"), 2*m) // the new pod says it was ready 40s ago
	check(j, "join on a Healthy reading", 2*m)

	// A plain Pending reading in the middle of a run restarts nothing: the object time is the same.
	var p rolloutv1alpha1.HealthCheckStatus
	observe(&p, hh, rdy(m-20*s, "a"), m)
	observe(&p, pp, rdy(m-20*s, "a"), 2*m)
	observe(&p, hh, rdy(m-20*s, "a"), 3*m)
	check(p, "a Pending reading is no restart", m-20*s)
	// ...but an object that became ready again moves it forward, and never to a time before the
	// Pending reading that preceded (it says 3m55s, we saw Pending at 4m).
	observe(&p, pp, rdy(m-20*s, "a"), 4*m)
	observe(&p, hh, rdy(4*m-5*s, "a"), 5*m)
	check(p, "an object time before the last Pending reading is lifted to it", 4*m)
	observe(&p, pp, rdy(4*m, "a"), 6*m)
	observe(&p, hh, rdy(6*m+20*s, "a"), 7*m)
	check(p, "a time after the last Pending reading is used as is", 6*m+20*s)
}

// Two kinds of Pending.
func TestObserveTwoKindsOfPending(t *testing.T) {
	notReady := func(members ...string) *Observed { o := obs(members...); o.NotReady = true; return o }
	var st rolloutv1alpha1.HealthCheckStatus
	observe(&st, hh, obs("a"), m)
	// Blind: the provider could not read (no objects read), nothing restarts.
	observe(&st, pp, obs("a"), 2*m)
	if since(st) != m.String() {
		t.Fatalf("a blind Pending leaves it: %s", since(st))
	}
	observe(&st, pp, nil, 3*m)
	if since(st) != m.String() {
		t.Fatalf("a Pending without objects (alert, source hold) leaves it: %s", since(st))
	}
	// Observed-not-ready: the objects were read and one is not ready.
	observe(&st, pp, notReady("a"), 4*m)
	if st.HealthySince != nil {
		t.Fatalf("an observed-not-ready Pending clears it: %s", since(st))
	}
	if st.LastNotHealthyTime == nil || since(rolloutv1alpha1.HealthCheckStatus{HealthySince: st.LastNotHealthyTime}) != (4*m).String() {
		t.Fatalf("and still records the reading")
	}
	observe(&st, hh, obs("a"), 5*m)
	check := since(st)
	if check != (5 * m).String() {
		t.Fatalf("set again at the next Healthy reading: %s", check)
	}
	// The flag only matters on Pending: a Healthy reading that carries it keeps its clock.
	observe(&st, hh, notReady("a"), 6*m)
	if since(st) != (5 * m).String() {
		t.Fatalf("Healthy with the flag: %s", since(st))
	}
	// Set again from the objects' ready time (bounded by the last non-Healthy reading).
	r := rdy(5*m+20*s0, "a")
	observe(&st, pp, notReady("a"), 7*m)
	r.NotReady = false
	observe(&st, hh, r, 8*m)
	if st.HealthySince == nil || st.HealthySince.Time.Before(at(7*m)) {
		t.Fatalf("after the clear the object time is bounded by the Pending reading: %s", since(st))
	}
}

const s0 = time.Second
