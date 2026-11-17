package flightrecorderreceiver

import (
	"io"
	"os"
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

func generateFlightrecord(t *testing.T) (io.Reader, func() error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "flightrecord-*.out")
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func() error {
		return f.Close()
	}

	if err := trace.Start(f); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup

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
	wg.Wait()

	trace.Stop()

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

	p, m, err := convert(t.Context(), logger, f)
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
