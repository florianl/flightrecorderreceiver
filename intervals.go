package flightrecorderreceiver

import (
	"maps"
	"slices"
	"strconv"
	"time"

	"golang.org/x/exp/trace"
)

// Sample types derived from goroutine state intervals and goroutine-scoped ranges.
const (
	sampleTypeOffCPU       = "off_cpu"
	sampleTypeSchedLatency = "sched_latency"
	sampleTypeSyscall      = "syscall"
	sampleTypeGCAssist     = "gc_assist"
	unitNanoseconds        = "nanoseconds"
)

// Attribute keys. They are not part of OTel SemConv.
const (
	attrGoID      = "GoID"
	attrReason    = "go.trace.transition.reason"
	attrTruncated = "go.trace.interval.truncated"
)

// rangeGCMarkAssist is the name of the goroutine-scoped range for GC mark assists.
const rangeGCMarkAssist = "GC mark assist"

// intervalSampleType returns the sample type that time spent in state is reported as.
// It returns false for states that are not reported.
func intervalSampleType(state trace.GoState) (string, bool) {
	switch state {
	case trace.GoWaiting:
		return sampleTypeOffCPU, true
	case trace.GoRunnable:
		return sampleTypeSchedLatency, true
	case trace.GoSyscall:
		return sampleTypeSyscall, true
	default:
		return "", false
	}
}

// interval is an open span of time a goroutine spends in one state or range.
type interval struct {
	sampleType string
	start      time.Time
	stack      trace.Stack
	reason     string
	// truncated is set if the interval started before or ends after the snapshot.
	truncated bool
}

// intervalTracker turns goroutine state transitions and goroutine-scoped
// ranges into duration samples.
type intervalTracker struct {
	lt       lookupTable
	snapshot *snapshotProfiles
	// windowStart is the wall time of the first event of the snapshot.
	windowStart time.Time
	// after is the wall time up to which data was reported with the previous snapshot.
	after time.Time

	// stacks holds the last known stack of each goroutine.
	stacks map[trace.GoID]trace.Stack
	// states holds the open state interval of each goroutine.
	states map[trace.GoID]*interval
	// assists holds the open GC mark assist of each goroutine.
	assists map[trace.GoID]*interval
}

// newIntervalTracker returns an intervalTracker that adds samples to snapshot.
func newIntervalTracker(lt lookupTable, snapshot *snapshotProfiles) *intervalTracker {
	return &intervalTracker{
		lt:       lt,
		snapshot: snapshot,
		stacks:   make(map[trace.GoID]trace.Stack),
		states:   make(map[trace.GoID]*interval),
		assists:  make(map[trace.GoID]*interval),
	}
}

// hasFrames reports whether stack contains at least one frame.
func hasFrames(stack trace.Stack) bool {
	for range stack.Frames() {
		return true
	}
	return false
}

// transition handles a state transition event that happened at ts.
func (t *intervalTracker) transition(ev trace.Event, ts time.Time) {
	st := ev.StateTransition()
	if st.Resource.Kind != trace.ResourceGoroutine {
		return
	}
	g := st.Resource.Goroutine()
	from, to := st.Goroutine()

	// The stack of the transitioning goroutine, not of the one executing the event.
	// A goroutine that becomes runnable has no stack here, so remember the
	// stack it stopped running with.
	if hasFrames(st.Stack) {
		t.stacks[g] = st.Stack
	}

	if from == to {
		// The state is restated at generation boundaries.
		if iv := t.states[g]; iv != nil && !hasFrames(iv.stack) {
			iv.stack = t.stacks[g]
		}
		return
	}

	if iv := t.states[g]; iv != nil {
		t.emit(g, iv, ts)
		delete(t.states, g)
	}
	if to == trace.GoNotExist {
		delete(t.stacks, g)
		return
	}
	if typ, ok := intervalSampleType(to); ok {
		iv := &interval{sampleType: typ, start: ts, stack: t.stacks[g], reason: st.Reason}
		if from == trace.GoUndetermined {
			// A goroutine's state is undetermined the first time it shows up in
			// the snapshot. It had no events before, so it was in this state
			// since before the snapshot started. Clamp to the snapshot start.
			iv.start = t.windowStart
			iv.truncated = true
		}
		t.states[g] = iv
	}
}

// rangeBegin handles a range begin or active event that happened at ts.
// An active range began before the snapshot started and is clamped to its start.
func (t *intervalTracker) rangeBegin(ev trace.Event, ts time.Time) {
	r := ev.Range()
	if r.Name != rangeGCMarkAssist || r.Scope.Kind != trace.ResourceGoroutine {
		return
	}
	iv := &interval{sampleType: sampleTypeGCAssist, start: ts, stack: ev.Stack()}
	if ev.Kind() == trace.EventRangeActive {
		iv.start = t.windowStart
		iv.truncated = true
	}
	t.assists[r.Scope.Goroutine()] = iv
}

// rangeEnd handles a range end event that happened at ts.
func (t *intervalTracker) rangeEnd(ev trace.Event, ts time.Time) {
	r := ev.Range()
	if r.Name != rangeGCMarkAssist || r.Scope.Kind != trace.ResourceGoroutine {
		return
	}
	g := r.Scope.Goroutine()
	if iv := t.assists[g]; iv != nil {
		t.emit(g, iv, ts)
		delete(t.assists, g)
	}
}

// finish closes all intervals that are still open at end, the last event of
// the snapshot, and marks them as truncated.
func (t *intervalTracker) finish(end time.Time) {
	for _, open := range []map[trace.GoID]*interval{t.states, t.assists} {
		for _, g := range slices.Sorted(maps.Keys(open)) {
			iv := open[g]
			iv.truncated = true
			t.emit(g, iv, end)
			delete(open, g)
		}
	}
}

// emit adds the closed interval iv of goroutine g that ended at end as a sample.
func (t *intervalTracker) emit(g trace.GoID, iv *interval, end time.Time) {
	// Only report the part of the interval after the previous snapshot of
	// the same source. That snapshot reported the part before, clamped at
	// its end.
	if !end.After(t.after) {
		return
	}
	if iv.start.Before(t.after) {
		iv.start = t.after
		iv.truncated = true
	}

	stack, ok := stackIndex(t.lt, iv.stack)
	if !ok {
		return
	}
	attrs := []int32{t.lt.AddKeyValueUnit(attrGoID, strconv.FormatInt(int64(g), 10), "")}
	if iv.reason != "" {
		attrs = append(attrs, t.lt.AddKeyValueUnit(attrReason, iv.reason, ""))
	}
	if iv.truncated {
		attrs = append(attrs, t.lt.AddKeyBool(attrTruncated, true))
	}
	t.snapshot.builder(iv.sampleType, unitNanoseconds).add(stack, attrs, iv.start, end.Sub(iv.start).Nanoseconds())
}
