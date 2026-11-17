package flightrecorderreceiver

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime/trace"
	"sync"
	"testing"
	"time"

	"github.com/open-telemetry/sig-profiling/profcheck"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.opentelemetry.io/collector/pdata/pprofile/pprofileotlp"
	v1profiles "go.opentelemetry.io/proto/otlp/profiles/v1development"
	"go.uber.org/zap"
	exptrace "golang.org/x/exp/trace"
	"google.golang.org/protobuf/proto"
)

func primeFactors(t *testing.T, n int) []int {
	t.Helper()
	factors := []int{}
	for i := 2; i*i <= n; i++ {
		for n%i == 0 {
			factors = append(factors, i)
			n /= i
		}
	}
	if n > 1 {
		factors = append(factors, n)
	}
	return factors
}

func fibonacci(t *testing.T, n uint32) uint32 {
	t.Helper()
	if n < 2 {
		return n
	}
	return fibonacci(t, n-1) + fibonacci(t, n-2)
}

// blockedFor is how long generateFlightrecord blocks a goroutine on a channel receive.
const blockedFor = 5 * time.Millisecond

func generateFlightrecord(t *testing.T) (io.Reader, func() error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "flightrecord-*.out")
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() error {
		return f.Close()
	}

	var wg sync.WaitGroup

	// A goroutine that blocks before tracing starts and is unblocked during tracing.
	early := make(chan struct{})
	wg.Go(func() { <-early })
	time.Sleep(time.Millisecond)

	if err := trace.Start(f); err != nil {
		t.Fatal(err)
	}
	close(early)

	wg.Go(
		func() {
			trace.WithRegion(t.Context(), "primeFactors", func() {
				list := primeFactors(t, 73*73)
				_ = list
			})
		})

	wg.Go(
		func() {
			trace.WithRegion(t.Context(), "fibonacci", func() { fibonacci(t, 23) })
		})

	// Block a goroutine on a channel for a known minimum time.
	unblock := make(chan struct{})
	wg.Go(func() { <-unblock })
	time.Sleep(blockedFor)
	close(unblock)

	// Enter syscalls.
	wg.Go(func() {
		if err := os.WriteFile(filepath.Join(t.TempDir(), "syscall"), make([]byte, 1<<20), 0o600); err != nil {
			t.Error(err)
		}
	})
	wg.Wait()

	// A goroutine that is still blocked when tracing stops.
	late := make(chan struct{})
	var lateWG sync.WaitGroup
	lateWG.Go(func() { <-late })
	time.Sleep(time.Millisecond)

	trace.Stop()
	close(late)
	lateWG.Wait()

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}

	return f, cleanup
}

// checkProfileShape verifies that a converted snapshot holds a single scope
// with one Profile per sample type, merged samples, and timestamps inside the
// profile's time range.
func checkProfileShape(t *testing.T, p pprofile.Profiles) {
	t.Helper()
	dic := p.Dictionary()
	for _, rp := range p.ResourceProfiles().All() {
		if n := rp.ScopeProfiles().Len(); n > 1 {
			t.Fatalf("got %d scope profiles, want at most 1", n)
		}
		for _, sp := range rp.ScopeProfiles().All() {
			types := make(map[string]bool)
			for _, prof := range sp.Profiles().All() {
				st := dic.StringTable().At(int(prof.SampleType().TypeStrindex()))
				if types[st] {
					t.Errorf("sample type %q appears in more than one profile", st)
				}
				types[st] = true

				start := uint64(prof.Time().AsTime().UnixNano())
				end := start + prof.DurationNano()
				seen := make(map[sampleKey]bool)
				for _, s := range prof.Samples().All() {
					key := newSampleKey(s.StackIndex(), s.AttributeIndices().AsRaw())
					if seen[key] {
						t.Errorf("%s: samples with the same identity were not merged", st)
					}
					seen[key] = true
					for _, ts := range s.TimestampsUnixNano().All() {
						if ts < start || ts >= end {
							t.Errorf("%s: timestamp %d outside [%d, %d)", st, ts, start, end)
						}
					}
				}
			}
		}
	}
}

// allocSink keeps allocations alive so the GC has to work.
var allocSink [][]byte

// flightRecorderSnapshots takes two overlapping snapshots from one flight
// recorder. A goroutine is blocked across the first snapshot.
func flightRecorderSnapshots(t *testing.T) (first, second []byte) {
	t.Helper()
	fr := trace.NewFlightRecorder(trace.FlightRecorderConfig{MinAge: time.Minute})
	if err := fr.Start(); err != nil {
		t.Fatal(err)
	}
	defer fr.Stop()

	var wg sync.WaitGroup
	unblock := make(chan struct{})
	wg.Go(func() { <-unblock })
	fibonacci(t, 20)
	time.Sleep(blockedFor)

	var b1, b2 bytes.Buffer
	if _, err := fr.WriteTo(&b1); err != nil {
		t.Fatal(err)
	}
	time.Sleep(blockedFor)
	close(unblock)
	wg.Wait()
	fibonacci(t, 20)
	if _, err := fr.WriteTo(&b2); err != nil {
		t.Fatal(err)
	}
	return b1.Bytes(), b2.Bytes()
}

// totals returns the sum of all values per sample type.
func totals(p pprofile.Profiles) map[string]int64 {
	sums := make(map[string]int64)
	strs := p.Dictionary().StringTable()
	for _, rp := range p.ResourceProfiles().All() {
		for _, sp := range rp.ScopeProfiles().All() {
			for _, prof := range sp.Profiles().All() {
				typ := strs.At(int(prof.SampleType().TypeStrindex()))
				for _, s := range prof.Samples().All() {
					for _, v := range s.Values().All() {
						sums[typ] += v
					}
				}
			}
		}
	}
	return sums
}

// minTimestamp returns the earliest sample timestamp in p.
func minTimestamp(p pprofile.Profiles) (time.Time, bool) {
	var earliest time.Time
	found := false
	for _, rp := range p.ResourceProfiles().All() {
		for _, sp := range rp.ScopeProfiles().All() {
			for _, prof := range sp.Profiles().All() {
				for _, s := range prof.Samples().All() {
					for _, ts := range s.TimestampsUnixNano().All() {
						tt := time.Unix(0, int64(ts))
						if !found || tt.Before(earliest) {
							earliest, found = tt, true
						}
					}
				}
			}
		}
	}
	return earliest, found
}

func TestConvertOverlappingSnapshots(t *testing.T) {
	b1, b2 := flightRecorderSnapshots(t)
	logger := zap.NewNop()

	p1, _, last1, err := convert(t.Context(), logger, bytes.NewReader(b1), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	full2, _, _, err := convert(t.Context(), logger, bytes.NewReader(b2), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	p2, m2, last2, err := convert(t.Context(), logger, bytes.NewReader(b2), last1)
	if err != nil {
		t.Fatal(err)
	}

	if earliest, ok := minTimestamp(full2); !ok || !earliest.Before(last1) {
		t.Fatal("second snapshot does not overlap the first one")
	}
	if !last2.After(last1) {
		t.Fatalf("last event of second snapshot %v is not after the first %v", last2, last1)
	}

	// Nothing at or before the end of the first snapshot is reported again.
	if earliest, ok := minTimestamp(p2); ok && earliest.Before(last1) {
		t.Errorf("sample at %v reported again, first snapshot ended at %v", earliest, last1)
	}
	for _, rm := range m2.ResourceMetrics().All() {
		for _, sm := range rm.ScopeMetrics().All() {
			for _, m := range sm.Metrics().All() {
				for _, dp := range m.Gauge().DataPoints().All() {
					if !dp.Timestamp().AsTime().After(last1) {
						t.Errorf("%s: data point at %v reported again", m.Name(), dp.Timestamp().AsTime())
					}
				}
			}
		}
	}
	checkProfileShape(t, p2)

	// Both snapshots start at the same event, so together they must report
	// what the second snapshot holds on its own. The second snapshot converts
	// the seam with a newer clock snapshot, which shifts it by a few
	// nanoseconds.
	const tolerance = time.Microsecond
	t1, t2, tFull := totals(p1), totals(p2), totals(full2)
	for typ, want := range tFull {
		got := t1[typ] + t2[typ]
		if diff := time.Duration(got - want).Abs(); diff > tolerance {
			t.Errorf("%s: first + rest of second = %v, second alone = %v", typ, time.Duration(got), time.Duration(want))
		}
	}
}

func TestConvertGCAssist(t *testing.T) {
	var buf bytes.Buffer
	if err := trace.Start(&buf); err != nil {
		t.Fatal(err)
	}
	for i := range 4000 {
		allocSink = append(allocSink, make([]byte, 1<<14))
		if i%500 == 0 {
			allocSink = nil
		}
	}
	allocSink = nil
	trace.Stop()

	// Count completed mark assists in the raw trace.
	r, err := exptrace.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	assists := 0
	for {
		ev, err := r.ReadEvent()
		if err != nil {
			break
		}
		if ev.Kind() == exptrace.EventRangeEnd && ev.Range().Name == rangeGCMarkAssist {
			assists++
		}
	}
	if assists == 0 {
		t.Skip("trace contains no GC mark assists")
	}

	p, _, _, err := convert(t.Context(), zap.NewNop(), bytes.NewReader(buf.Bytes()), time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	prof, ok := profileByType(p, sampleTypeGCAssist)
	if !ok {
		t.Fatalf("trace has %d mark assists but no %s profile", assists, sampleTypeGCAssist)
	}
	n := 0
	for _, s := range prof.Samples().All() {
		n += s.Values().Len()
	}
	if n == 0 || n > assists {
		t.Errorf("got %d gc_assist observations for %d mark assists", n, assists)
	}
	checkProfileShape(t, p)
}

// profileByType returns the first Profile with the given sample type.
func profileByType(p pprofile.Profiles, sampleType string) (pprofile.Profile, bool) {
	strs := p.Dictionary().StringTable()
	for _, rp := range p.ResourceProfiles().All() {
		for _, sp := range rp.ScopeProfiles().All() {
			for _, prof := range sp.Profiles().All() {
				if strs.At(int(prof.SampleType().TypeStrindex())) == sampleType {
					return prof, true
				}
			}
		}
	}
	return pprofile.Profile{}, false
}

// attrValue returns the value of the sample attribute with the given key as string.
func attrValue(dic pprofile.ProfilesDictionary, s pprofile.Sample, key string) (string, bool) {
	for _, idx := range s.AttributeIndices().All() {
		attr := dic.AttributeTable().At(int(idx))
		if dic.StringTable().At(int(attr.KeyStrindex())) == key {
			return attr.Value().AsString(), true
		}
	}
	return "", false
}

func TestExtractMetricNameUnit(t *testing.T) {
	tests := []struct {
		in, name, unit string
	}{
		{"/gc/heap/goal:bytes", "/gc/heap/goal", "By"},
		{"/sched/gomaxprocs:threads", "/sched/gomaxprocs", "{thread}"},
		{"/memory/classes/heap/objects:bytes", "/memory/classes/heap/objects", "By"},
		{"/gc/pauses:seconds", "/gc/pauses", "s"},
		{"/some/metric:widgets", "/some/metric", "{widgets}"},
		{"/no/unit", "/no/unit", ""},
	}
	for _, tt := range tests {
		name, unit := extractMetricNameUnit(tt.in)
		if name != tt.name || unit != tt.unit {
			t.Errorf("extractMetricNameUnit(%q) = %q, %q, want %q, %q", tt.in, name, unit, tt.name, tt.unit)
		}
	}
}

func TestMetricValue(t *testing.T) {
	if v, ok := metricValue(exptrace.Uint64Value(42)); !ok || v != 42 {
		t.Errorf("metricValue(Uint64Value(42)) = %v, %v, want 42, true", v, ok)
	}
	if _, ok := metricValue(exptrace.StringValue("42")); ok {
		t.Error("metricValue(StringValue) reported a supported kind")
	}
	if _, ok := metricValue(exptrace.Value{}); ok {
		t.Error("metricValue(Value{}) reported a supported kind")
	}
}

func TestConvert(t *testing.T) {
	f, cleanup := generateFlightrecord(t)
	defer cleanup()

	logger := zap.NewNop()

	p, m, _, err := convert(t.Context(), logger, f, time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	// Verify both profiles and metrics were extracted
	if p.ResourceProfiles().Len() == 0 {
		t.Fatal("expected profiles to be extracted")
	}

	if m.ResourceMetrics().Len() > 0 {
		t.Logf("Extracted %d metrics", m.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().Len())
	}

	t.Run("ConformanceChecker", func(t *testing.T) {
		// We can not directly use ConformanceChecker on profiles,
		// so we first need to marshal and unmarshal the data
		// for the expected format.

		req := pprofileotlp.NewExportRequestFromProfiles(p)
		contents, err := req.MarshalProto()
		if err != nil {
			t.Fatalf("failed to marshal data: %v", err)
		}

		var data v1profiles.ProfilesData
		err = proto.Unmarshal(contents, &data)
		if err != nil {
			t.Fatalf("failed to unmarshal data: %v", err)
		}

		// Fix for protobuf unmarshaling for ConformanceChecker: The first attribute
		// table entry must have a nil Value,but protobuf unmarshaling creates a
		// non-nil but empty AnyValue. Explicitly set it to nil.
		if data.Dictionary != nil && len(data.Dictionary.AttributeTable) > 0 {
			firstAttr := data.Dictionary.AttributeTable[0]
			if firstAttr.KeyStrindex == 0 && firstAttr.UnitStrindex == 0 {
				firstAttr.Value = nil
			}
		}

		err = (profcheck.ConformanceChecker{
			CheckDictionaryDuplicates: true,
			CheckSampleTimestampShape: true,
			CheckDictionaryOrphans:    true,
		}).Check(&data)
		if err != nil {
			t.Fatalf("conformance check failed: %v", err)
		}
	})
	t.Run("OneProfilePerSnapshot", func(t *testing.T) {
		checkProfileShape(t, p)
	})
	t.Run("IntervalProfiles", func(t *testing.T) {
		for _, typ := range []string{sampleTypeOffCPU, sampleTypeSchedLatency, sampleTypeSyscall} {
			prof, ok := profileByType(p, typ)
			if !ok {
				t.Errorf("no %s profile", typ)
				continue
			}
			unit := p.Dictionary().StringTable().At(int(prof.SampleType().UnitStrindex()))
			if unit != unitNanoseconds {
				t.Errorf("%s: unit %q, want %q", typ, unit, unitNanoseconds)
			}
			for _, s := range prof.Samples().All() {
				if s.Values().Len() != s.TimestampsUnixNano().Len() {
					t.Errorf("%s: %d values but %d timestamps", typ, s.Values().Len(), s.TimestampsUnixNano().Len())
				}
				for _, v := range s.Values().All() {
					if v < 0 {
						t.Errorf("%s: negative duration %d", typ, v)
					}
				}
				if _, ok := attrValue(p.Dictionary(), s, attrGoID); !ok {
					t.Errorf("%s: sample without %s attribute", typ, attrGoID)
				}
			}
		}

		// The goroutine blocked in generateFlightrecord must show up with its full block time.
		offCPU, _ := profileByType(p, sampleTypeOffCPU)
		var longest int64
		for _, s := range offCPU.Samples().All() {
			if reason, _ := attrValue(p.Dictionary(), s, attrReason); reason != "chan receive" {
				continue
			}
			if _, truncated := attrValue(p.Dictionary(), s, attrTruncated); truncated {
				continue
			}
			for _, v := range s.Values().All() {
				longest = max(longest, v)
			}
		}
		if longest < blockedFor.Nanoseconds() {
			t.Errorf("longest chan receive block is %v, want at least %v", time.Duration(longest), blockedFor)
		}
	})
	t.Run("WindowEdges", func(t *testing.T) {
		offCPU, ok := profileByType(p, sampleTypeOffCPU)
		if !ok {
			t.Fatal("no off_cpu profile")
		}
		dic := p.Dictionary()
		start := offCPU.Time().AsTime()
		end := start.Add(time.Duration(offCPU.DurationNano()))

		var startClamped, endClamped bool
		for _, s := range offCPU.Samples().All() {
			flag, truncated := attrValue(dic, s, attrTruncated)
			if !truncated {
				continue
			}
			if flag != "true" {
				t.Errorf("%s = %q, want true", attrTruncated, flag)
			}
			reason, _ := attrValue(dic, s, attrReason)
			for i, ts := range s.TimestampsUnixNano().All() {
				intervalStart := time.Unix(0, int64(ts))
				intervalEnd := intervalStart.Add(time.Duration(s.Values().At(i)))
				// Goroutines blocked before the snapshot started enter it from an
				// undetermined state, which has no transition reason.
				if reason == "" && intervalStart.Equal(start) {
					startClamped = true
				}
				// The late goroutine is still blocked when the snapshot ends.
				if reason == "chan receive" && !intervalEnd.Before(end.Add(-time.Nanosecond)) {
					endClamped = true
				}
			}
		}
		if !startClamped {
			t.Error("no truncated interval for a goroutine blocked before the snapshot started")
		}
		if !endClamped {
			t.Error("no truncated interval for a goroutine still blocked when the snapshot ended")
		}
	})
	t.Run("UniqueFunctions", func(t *testing.T) {
		dic := p.Dictionary()
		seen := make(map[string]bool)
		for _, fn := range dic.FunctionTable().All() {
			name := dic.StringTable().At(int(fn.NameStrindex()))
			file := dic.StringTable().At(int(fn.FilenameStrindex()))
			key := name + "\x00" + file
			if seen[key] {
				t.Errorf("function %s (%s) appears more than once", name, file)
			}
			seen[key] = true
			if fn.StartLine() != 0 {
				t.Errorf("function %s has start line %d, want 0", name, fn.StartLine())
			}
		}
	})
	t.Run("Visual inspection", func(t *testing.T) {
		// Log the converted profiles for visual inspection
		for _, rp := range p.ResourceProfiles().All() {
			t.Logf("ResourceProfile: %+v\n", rp)
			for _, sp := range rp.ScopeProfiles().All() {
				t.Logf("  ScopeProfile: %+v\n", sp)
				for _, prof := range sp.Profiles().All() {
					t.Logf("    Profile:\n")
					t.Logf("      Timestamp : %s\n", prof.Time().String())
					t.Logf("      Duration: %d ns\n", prof.DurationNano())
					for _, sample := range prof.Samples().All() {
						t.Logf("      Sample:\n")
						var tsStr string
						for _, ts := range sample.TimestampsUnixNano().All() {
							if tsStr != "" {
								tsStr += ", "
							}
							tsStr += time.Unix(0, int64(ts)).String()
						}
						t.Logf("        Timestamps: [%s]\n", tsStr)
						t.Logf("        Values: %v\n", sample.Values().AsRaw())
						for _, li := range p.Dictionary().StackTable().At(int(sample.StackIndex())).LocationIndices().All() {
							loc := p.Dictionary().LocationTable().At(int(li))
							t.Logf("        Location: 0x%x\n", loc.Address())
							for _, ln := range loc.Lines().All() {
								fn := p.Dictionary().FunctionTable().At(int(ln.FunctionIndex()))
								funcName := p.Dictionary().StringTable().At(int(fn.NameStrindex()))
								fileName := p.Dictionary().StringTable().At(int(fn.FilenameStrindex()))
								t.Logf("          Line: %d, Function: %s, Filename: %s\n", ln.Line(), funcName, fileName)
							}
						}
						t.Logf("")
					}
				}
			}
		}
		t.Logf("")
		// Log the converted metrics for visual inspection
		for _, rp := range m.ResourceMetrics().All() {
			for _, sp := range rp.ScopeMetrics().All() {
				for i := 0; i < sp.Metrics().Len(); i++ {
					m := sp.Metrics().At(i)
					t.Logf("  Metric: %s (unit: %s, data points: %d)",
						m.Name(), m.Unit(), m.Gauge().DataPoints().Len())
				}
			}
		}
	})
}
