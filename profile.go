package flightrecorderreceiver

import (
	"encoding/binary"
	"slices"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"golang.org/x/exp/trace"

	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// sampleKey is the identity of a Sample within a Profile.
// Samples with the same identity are merged.
type sampleKey struct {
	stack int32
	attrs string
}

// newSampleKey returns the identity of a Sample with the given stack and attributes.
func newSampleKey(stack int32, attrs []int32) sampleKey {
	sorted := slices.Clone(attrs)
	slices.Sort(sorted)
	b := make([]byte, 0, 4*len(sorted))
	for _, a := range sorted {
		b = binary.LittleEndian.AppendUint32(b, uint32(a))
	}
	return sampleKey{stack: stack, attrs: string(b)}
}

// profileBuilder collects the samples of one Profile.
type profileBuilder struct {
	profile pprofile.Profile
	samples map[sampleKey]pprofile.Sample
}

// add records value observed at ts for the given stack and attributes.
func (b *profileBuilder) add(stack int32, attrs []int32, ts time.Time, value int64) {
	key := newSampleKey(stack, attrs)
	s, ok := b.samples[key]
	if !ok {
		s = b.profile.Samples().AppendEmpty()
		s.SetStackIndex(stack)
		s.AttributeIndices().Append(attrs...)
		b.samples[key] = s
	}
	s.TimestampsUnixNano().Append(uint64(ts.UnixNano()))
	s.Values().Append(value)
}

// snapshotProfiles holds one Profile per sample type for a single snapshot.
type snapshotProfiles struct {
	lt       lookupTable
	scopes   pprofile.ScopeProfilesSlice
	scope    pprofile.ScopeProfiles
	hasScope bool
	builders map[string]*profileBuilder
}

// newSnapshotProfiles returns a snapshotProfiles that appends to scopes.
func newSnapshotProfiles(lt lookupTable, scopes pprofile.ScopeProfilesSlice) *snapshotProfiles {
	return &snapshotProfiles{
		lt:       lt,
		scopes:   scopes,
		builders: make(map[string]*profileBuilder),
	}
}

// builder returns the builder for the given sample type and unit, creating it on first use.
func (s *snapshotProfiles) builder(sampleType, unit string) *profileBuilder {
	if b, ok := s.builders[sampleType]; ok {
		return b
	}
	if !s.hasScope {
		s.scope = s.scopes.AppendEmpty()
		s.scope.SetSchemaUrl(semconv.SchemaURL)
		s.hasScope = true
	}
	p := s.scope.Profiles().AppendEmpty()
	p.SampleType().SetTypeStrindex(s.lt.AddString(sampleType))
	p.SampleType().SetUnitStrindex(s.lt.AddString(unit))
	b := &profileBuilder{profile: p, samples: make(map[sampleKey]pprofile.Sample)}
	s.builders[sampleType] = b
	return b
}

// finish sets the time range of every Profile to cover the snapshot from first to last.
func (s *snapshotProfiles) finish(first, last time.Time) {
	for _, b := range s.builders {
		b.profile.SetTime(pcommon.NewTimestampFromTime(first))
		// Use +1 so the half-open range [first, last+1) includes samples at last.
		b.profile.SetDurationNano(uint64(last.Sub(first).Nanoseconds()) + 1)
	}
}

// stackIndex adds stack to the lookup table and returns its index.
// It returns false if the stack has no frames.
func stackIndex(lt lookupTable, stack trace.Stack) (int32, bool) {
	var locs []int32
	for frame := range stack.Frames() {
		locs = append(locs, lt.AddLocation(frame))
	}
	if len(locs) == 0 {
		return 0, false
	}
	return lt.AddStack(locs), true
}
