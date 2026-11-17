package flightrecorderreceiver

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.opentelemetry.io/collector/receiver/xreceiver"
)

// writeFlightrecord writes a generated trace to dir and returns its path.
func writeFlightrecord(t *testing.T, dir string) string {
	t.Helper()
	src, cleanup := generateFlightrecord(t)
	defer cleanup()

	path := filepath.Join(dir, "flightrecord.out")
	dst, err := os.Create(path)
	require.NoError(t, err)
	defer dst.Close()
	_, err = io.Copy(dst, src)
	require.NoError(t, err)
	return path
}

// newTestConfig returns a config that scrapes dir with a short interval.
func newTestConfig(dir string, interval time.Duration) *Config {
	cfg := createDefaultConfig().(*Config)
	cfg.Include = filepath.Join(dir, "*")
	cfg.InitialDelay = time.Millisecond
	cfg.CollectionInterval = interval
	return cfg
}

// newTestReceiver returns a receiver for dir that emits into the returned sinks.
func newTestReceiver(t *testing.T, dir string) (*flightRecorderReceiver, *consumertest.ProfilesSink, *consumertest.MetricsSink) {
	t.Helper()
	r := newFlightRecorderReceiver(newTestConfig(dir, time.Hour), componenttest.NewNopTelemetrySettings())
	r.profilesConsumer = new(consumertest.ProfilesSink)
	r.metricsConsumer = new(consumertest.MetricsSink)
	return r, r.profilesConsumer.(*consumertest.ProfilesSink), r.metricsConsumer.(*consumertest.MetricsSink)
}

func TestScrapeSkipsProcessedFiles(t *testing.T) {
	dir := t.TempDir()
	path := writeFlightrecord(t, dir)
	r, profilesSink, metricsSink := newTestReceiver(t, dir)

	// The first scrape only observes the file.
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Empty(t, profilesSink.AllProfiles())
	require.Empty(t, metricsSink.AllMetrics())

	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Len(t, profilesSink.AllProfiles(), 1)
	require.Len(t, metricsSink.AllMetrics(), 1)

	// An unchanged file must not be emitted again.
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Len(t, profilesSink.AllProfiles(), 1)
	require.Len(t, metricsSink.AllMetrics(), 1)

	// A file that was replaced with new content is processed again once stable.
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(path, later, later))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Len(t, profilesSink.AllProfiles(), 1)
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Len(t, profilesSink.AllProfiles(), 2)
	require.Len(t, metricsSink.AllMetrics(), 2)

	// Removed files are forgotten.
	require.NoError(t, os.Remove(path))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Empty(t, r.files)
}

func TestScrapeSetsSourceFile(t *testing.T) {
	dir := t.TempDir()
	first := writeFlightrecord(t, dir)
	second := filepath.Join(dir, "second.out")
	require.NoError(t, os.Rename(writeFlightrecord(t, t.TempDir()), second))
	r, profilesSink, metricsSink := newTestReceiver(t, dir)

	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Len(t, profilesSink.AllProfiles(), 1)
	require.Len(t, metricsSink.AllMetrics(), 1)

	want := []string{first, second}
	var gotProfiles []string
	for _, rp := range profilesSink.AllProfiles()[0].ResourceProfiles().All() {
		v, ok := rp.Resource().Attributes().Get("file.path")
		require.True(t, ok)
		gotProfiles = append(gotProfiles, v.Str())
	}
	require.ElementsMatch(t, want, gotProfiles)

	var gotMetrics []string
	for _, rm := range metricsSink.AllMetrics()[0].ResourceMetrics().All() {
		v, ok := rm.Resource().Attributes().Get("file.path")
		require.True(t, ok)
		gotMetrics = append(gotMetrics, v.Str())
	}
	require.ElementsMatch(t, want, gotMetrics)
}

func TestScrapeDropsOverlapOfRewrittenFile(t *testing.T) {
	b1, b2 := flightRecorderSnapshots(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "flightrecord.out")
	r, profilesSink, _ := newTestReceiver(t, dir)

	require.NoError(t, os.WriteFile(path, b1, 0o600))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Len(t, profilesSink.AllProfiles(), 1)
	watermark := r.files[path].watermark
	require.False(t, watermark.IsZero())

	// The producer writes the next snapshot to the same path.
	require.NoError(t, os.WriteFile(path, b2, 0o600))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Len(t, profilesSink.AllProfiles(), 2)

	earliest, ok := minTimestamp(profilesSink.AllProfiles()[1])
	require.True(t, ok)
	require.False(t, earliest.Before(watermark), "sample at %v is before the previous snapshot ended at %v", earliest, watermark)
	require.True(t, r.files[path].watermark.After(watermark))
}

func TestScrapeWaitsForCompleteFiles(t *testing.T) {
	dir := t.TempDir()
	full := writeFlightrecord(t, t.TempDir())
	data, err := os.ReadFile(full)
	require.NoError(t, err)

	r, profilesSink, _ := newTestReceiver(t, dir)

	// Simulate a writer that is still writing the file.
	path := filepath.Join(dir, "flightrecord.out")
	require.NoError(t, os.WriteFile(path, data[:len(data)/2], 0o600))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.NoError(t, os.WriteFile(path, data, 0o600))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Empty(t, profilesSink.AllProfiles())

	// Once the file is unchanged across two scrapes it is processed in full.
	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Len(t, profilesSink.AllProfiles(), 1)
}

func TestScrapeDoesNotRetryBrokenFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "broken.out"), []byte("not a trace"), 0o600))
	r, _, _ := newTestReceiver(t, dir)

	require.NoError(t, r.scrapeAndEmit(t.Context()))
	require.Error(t, r.scrapeAndEmit(t.Context()))
	require.NoError(t, r.scrapeAndEmit(t.Context()))
}

func TestSharedReceiverScrapesOnce(t *testing.T) {
	dir := t.TempDir()
	writeFlightrecord(t, dir)
	cfg := newTestConfig(dir, 20*time.Millisecond)

	factory := NewFactory()
	set := receivertest.NewNopSettings(typ)
	profilesSink := new(consumertest.ProfilesSink)
	metricsSink := new(consumertest.MetricsSink)

	pr, err := factory.(xreceiver.Factory).CreateProfiles(t.Context(), set, cfg, profilesSink)
	require.NoError(t, err)
	mr, err := factory.CreateMetrics(t.Context(), set, cfg, metricsSink)
	require.NoError(t, err)

	host := componenttest.NewNopHost()
	require.NoError(t, pr.Start(t.Context(), host))
	require.NoError(t, mr.Start(t.Context(), host))

	require.Eventually(t, func() bool {
		return len(profilesSink.AllProfiles()) > 0 && len(metricsSink.AllMetrics()) > 0
	}, 5*time.Second, 10*time.Millisecond)
	// Give a second scrape loop, if any, the chance to emit as well.
	time.Sleep(200 * time.Millisecond)

	require.Len(t, profilesSink.AllProfiles(), 1)
	require.Len(t, metricsSink.AllMetrics(), 1)

	require.NoError(t, pr.Shutdown(context.Background()))
	require.NoError(t, mr.Shutdown(context.Background()))
}
