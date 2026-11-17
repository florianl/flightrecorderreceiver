package flightrecorderreceiver

import (
	"context"
	"io"
	"strings"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.uber.org/zap"
	"golang.org/x/exp/trace"

	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// extractMetricNameUnit extracts the name and unit from a flight recorder metric name.
// There is no 1:1 mapping between runtime/metrics and OTels semconv. Therefore,
// keep the naming of runtime/metrics.
// The unit is converted to UCUM, as expected by OpenTelemetry.
func extractMetricNameUnit(traceName string) (name, unit string) {
	name, unit, _ = strings.Cut(traceName, ":")
	return name, ucumUnit(unit)
}

// runtimeUnits maps runtime/metrics units to UCUM units.
var runtimeUnits = map[string]string{
	"bytes":       "By",
	"seconds":     "s",
	"cpu-seconds": "s",
	"percent":     "%",
	"objects":     "{object}",
	"threads":     "{thread}",
	"goroutines":  "{goroutine}",
	"gc-cycles":   "{gc-cycle}",
	"gc-cycle":    "{gc-cycle}",
	"events":      "{event}",
	"calls":       "{call}",
}

// ucumUnit converts a runtime/metrics unit to UCUM. Unknown units become annotations.
func ucumUnit(unit string) string {
	if unit == "" {
		return ""
	}
	if u, ok := runtimeUnits[unit]; ok {
		return u
	}
	return "{" + unit + "}"
}

// metricValue returns the numeric value of a metric and whether its kind is supported.
func metricValue(v trace.Value) (float64, bool) {
	if v.Kind() != trace.ValueUint64 {
		return 0, false
	}
	return float64(v.Uint64()), true
}

// convert converts a Flight Recorder trace from the provided reader into
// both OpenTelemetry Profiles and Metrics data structures.
//
// Snapshots of the same flight recorder overlap in time. Data at or before
// after, the wall time of the last event of the previous snapshot of the same
// source, is dropped so it is not reported twice. A zero after keeps all data.
// convert returns the wall time of the last event of this snapshot.
func convert(ctx context.Context, logger *zap.Logger, f io.Reader, after time.Time) (pprofile.Profiles, pmetric.Metrics, time.Time, error) {
	r, err := trace.NewReader(f)
	if err != nil {
		return pprofile.Profiles{}, pmetric.Metrics{}, time.Time{}, err
	}
	lt := createLookupTable()

	profiles := pprofile.NewProfiles()
	rpSlice := profiles.ResourceProfiles()
	currentResourceProfile := rpSlice.AppendEmpty()
	currentResourceProfile.SetSchemaUrl(semconv.SchemaURL)
	snapshot := newSnapshotProfiles(lt, currentResourceProfile.ScopeProfiles())
	intervals := newIntervalTracker(lt, snapshot)
	intervals.after = after

	metrics := pmetric.NewMetrics()
	rmSlice := metrics.ResourceMetrics()
	currentResourceMetric := rmSlice.AppendEmpty()
	currentResourceMetric.SetSchemaUrl(semconv.SchemaURL)
	smSlice := currentResourceMetric.ScopeMetrics()
	currentScopeMetric := smSlice.AppendEmpty()
	currentScopeMetric.SetSchemaUrl(semconv.SchemaURL)
	metricsMap := make(map[string]pmetric.Metric)

	// most recent clock information from sync events
	var clockSnap *trace.ClockSnapshot
	// wall time of the first and last event of the snapshot
	var first, last time.Time

eventLoop:
	for {
		select {
		case <-ctx.Done():
			break eventLoop
		default:
		}

		ev, err := r.ReadEvent()
		if err != nil {
			if err == io.EOF {
				break
			}
			return pprofile.Profiles{}, pmetric.Metrics{}, time.Time{}, err
		}
		if ev.Kind() == trace.EventSync {
			if s := ev.Sync(); s.ClockSnapshot != nil {
				clockSnap = s.ClockSnapshot
			}
		}
		if clockSnap != nil {
			ts := eventWallTime(ev.Time(), clockSnap)
			if first.IsZero() {
				first = ts
				intervals.windowStart = ts
			}
			last = ts
		}

		switch ev.Kind() {
		case trace.EventSync:
			continue eventLoop
		case trace.EventMetric:
			// Extract metrics from the event
			if clockSnap == nil {
				logger.Error("received EventMetric before clock synchronization")
				continue eventLoop
			}

			m := ev.Metric()
			value, ok := metricValue(m.Value)
			if !ok {
				logger.Debug("skipping metric with unsupported value kind",
					zap.String("name", m.Name), zap.Uint8("kind", uint8(m.Value.Kind())))
				continue eventLoop
			}
			ts := eventWallTime(ev.Time(), clockSnap)
			if !ts.After(after) {
				// Already reported with the previous snapshot.
				continue eventLoop
			}
			metricName, metricUnit := extractMetricNameUnit(m.Name)

			// Get or create metric
			metric, exists := metricsMap[metricName]
			if !exists {
				metric = currentScopeMetric.Metrics().AppendEmpty()
				metric.SetName(metricName)
				metric.SetUnit(metricUnit)
				metric.SetEmptyGauge()
				metricsMap[metricName] = metric
			}

			// Add data point
			dp := metric.Gauge().DataPoints().AppendEmpty()
			dp.SetTimestamp(pcommon.NewTimestampFromTime(ts))
			dp.SetDoubleValue(value)

			continue eventLoop
		case trace.EventLabel, trace.EventExperimental:
			// Skip these events for the moment.
			// TODO: Figure out if and how these can be represented in OTel Profiles
			continue eventLoop
		case trace.EventRangeBegin, trace.EventRangeActive, trace.EventRangeEnd, trace.EventStateTransition:
			if clockSnap == nil {
				logger.Error("received event before clock synchronization", zap.Stringer("kind", ev.Kind()))
				continue eventLoop
			}
			ts := eventWallTime(ev.Time(), clockSnap)
			switch ev.Kind() {
			case trace.EventRangeBegin, trace.EventRangeActive:
				intervals.rangeBegin(ev, ts)
			case trace.EventRangeEnd:
				intervals.rangeEnd(ev, ts)
			default:
				intervals.transition(ev, ts)
			}
		default:
			logger.Debug("skipping event", zap.Stringer("kind", ev.Kind()))
		}
	}

	intervals.finish(last)
	// Profiles only cover the part of the snapshot that was not reported before.
	snapshot.finish(latest(first, after), last)

	if err := populateDictionary(lt, profiles.Dictionary()); err != nil {
		return pprofile.Profiles{}, pmetric.Metrics{}, time.Time{}, err
	}

	return profiles, metrics, last, nil
}

// latest returns the later of a and b.
func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// eventWallTime calculates the absolute time.Time for a given event based
// on a reference trace.ClockSnapshot.
func eventWallTime(evTime trace.Time, snap *trace.ClockSnapshot) time.Time {
	diff := time.Duration(evTime - snap.Trace)
	return snap.Wall.Add(diff)
}

func populateDictionary(lt lookupTable, dic pprofile.ProfilesDictionary) error {
	// mappings - currently not used
	// As MappingTable is not initizalied in createLookupTable
	// create the empty element here.
	dic.MappingTable().AppendEmpty()

	// locations
	for range lt.locations {
		dic.LocationTable().AppendEmpty()
	}
	for _, l := range lt.locations {
		dic.LocationTable().At(int(l.locationTableIdx)).SetAddress(l.address)
		for _, line := range l.lines {
			ln := dic.LocationTable().At(int(l.locationTableIdx)).Lines().AppendEmpty()
			ln.SetFunctionIndex(line.functionIdx)
			ln.SetLine(line.line)
			ln.SetColumn(line.column)
		}
	}

	// functions
	for range lt.functions {
		dic.FunctionTable().AppendEmpty()
	}
	for a, idx := range lt.functions {
		dic.FunctionTable().At(int(idx)).SetNameStrindex(a.nameIdx)
		dic.FunctionTable().At(int(idx)).SetSystemNameStrindex(a.systemNameIdx)
		dic.FunctionTable().At(int(idx)).SetFilenameStrindex(a.fileNameIdx)
		dic.FunctionTable().At(int(idx)).SetStartLine(a.startLine)
	}

	// links - currently not used
	// As LinkTable is not initizalied in createLookupTable
	// create the empty element here.
	dic.LinkTable().AppendEmpty()

	// strings
	for range lt.strings {
		dic.StringTable().Append("")
	}
	for s, idx := range lt.strings {
		dic.StringTable().SetAt(int(idx), s)
	}

	// attributes
	for range lt.attributes {
		dic.AttributeTable().AppendEmpty()
	}
	for a, idx := range lt.attributes {
		dic.AttributeTable().At(int(idx)).SetKeyStrindex(a.keyIdx)
		dic.AttributeTable().At(int(idx)).SetUnitStrindex(a.unitIdx)
		if a.isBool {
			dic.AttributeTable().At(int(idx)).Value().SetBool(a.value == "true")
		} else {
			dic.AttributeTable().At(int(idx)).Value().SetStr(a.value)
		}
	}

	// stacks
	for range lt.stacks {
		dic.StackTable().AppendEmpty()
	}
	for _, s := range lt.stacks {
		dic.StackTable().At(int(s.stackTableIdx)).LocationIndices().Append(s.locationIndices...)
	}

	return nil
}
