package flightrecorderreceiver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.uber.org/zap"

	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// flightRecorderReceiver is a custom receiver that parses flight recorder
// files and emits both profiles and metrics to their respective consumers.
type flightRecorderReceiver struct {
	cfg    *Config
	logger *zap.Logger

	profilesConsumer xconsumer.Profiles // may be nil
	metricsConsumer  consumer.Metrics   // may be nil

	// The receiver is shared between the profiles and metrics pipelines, so
	// Start and Shutdown are called once per pipeline. startOnce ensures the
	// scrape loop only runs once. ctx is created up front so a Shutdown
	// before Start still stops a loop started later.
	startOnce sync.Once
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup

	// files tracks every matched file. It is only accessed from the scrape loop.
	files map[string]trackedFile
}

// fileState identifies the content of a file without reading it.
type fileState struct {
	size    int64
	modTime time.Time
}

// trackedFile is the last observed state of a file and whether that state was processed.
type trackedFile struct {
	state     fileState
	processed bool
	// watermark is the wall time of the last event converted from this file.
	// It survives changes of the file, so a new snapshot written to the same
	// path does not report the overlap with the previous one again.
	watermark time.Time
}

// newFlightRecorderReceiver creates a new flight recorder receiver instance.
func newFlightRecorderReceiver(cfg *Config, settings component.TelemetrySettings) *flightRecorderReceiver {
	// The context passed to Start must not be used for long-running work.
	ctx, cancel := context.WithCancel(context.Background())
	return &flightRecorderReceiver{
		cfg:    cfg,
		logger: settings.Logger,
		ctx:    ctx,
		cancel: cancel,
		files:  make(map[string]trackedFile),
	}
}

// Start begins the receiver's scraping loop in a background goroutine on the first call.
func (r *flightRecorderReceiver) Start(_ context.Context, _ component.Host) error {
	r.startOnce.Do(func() {
		r.wg.Go(func() {
			r.run(r.ctx)
		})
	})
	return nil
}

// Shutdown stops the scraping loop and waits for it to exit. It is safe to call more than once.
func (r *flightRecorderReceiver) Shutdown(ctx context.Context) error {
	r.cancel()

	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// run is the main loop that periodically scrapes flight recorder files.
func (r *flightRecorderReceiver) run(ctx context.Context) {
	// Initial delay before first scrape
	select {
	case <-time.After(r.cfg.ControllerConfig.InitialDelay):
	case <-ctx.Done():
		return
	}

	// Perform immediate first scrape
	if err := r.scrapeAndEmit(ctx); err != nil {
		r.logger.Error("failed to scrape flight recorder files", zap.Error(err))
	}

	// Create ticker for periodic scraping
	ticker := time.NewTicker(r.cfg.ControllerConfig.CollectionInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if err := r.scrapeAndEmit(ctx); err != nil {
				r.logger.Error("failed to scrape flight recorder files", zap.Error(err))
			}
		case <-ctx.Done():
			return
		}
	}
}

// scrapeAndEmit reads all matching flight recorder files, parses them,
// and emits the results to the profiles and metrics consumers.
func (r *flightRecorderReceiver) scrapeAndEmit(ctx context.Context) error {
	matches, err := doublestar.FilepathGlob(r.cfg.Include)
	if err != nil {
		return err
	}

	var scrapeErrors []error
	profiles := pprofile.NewProfiles()
	metrics := pmetric.NewMetrics()

	matched := make(map[string]struct{}, len(matches))
	for _, match := range matches {
		matched[match] = struct{}{}
		if err := r.processFile(ctx, match, profiles, metrics); err != nil {
			scrapeErrors = append(scrapeErrors, err)
		}
	}

	// Forget files that no longer exist so the map does not grow unbounded.
	for path := range r.files {
		if _, ok := matched[path]; !ok {
			delete(r.files, path)
		}
	}

	// Emit profiles if consumer is configured
	if r.profilesConsumer != nil && profiles.ResourceProfiles().Len() > 0 {
		if err := r.profilesConsumer.ConsumeProfiles(ctx, profiles); err != nil {
			scrapeErrors = append(scrapeErrors, err)
		}
	}

	// Emit metrics if consumer is configured
	if r.metricsConsumer != nil && metrics.ResourceMetrics().Len() > 0 {
		if err := r.metricsConsumer.ConsumeMetrics(ctx, metrics); err != nil {
			scrapeErrors = append(scrapeErrors, err)
		}
	}

	if len(scrapeErrors) > 0 {
		return errors.Join(scrapeErrors...)
	}

	return nil
}

// processFile converts the file at path and merges the result into profiles
// and metrics once the file is stable, unless it was already processed in its
// current state.
//
// A file counts as stable once its size and modification time did not change
// since the previous scrape. This keeps files that are still being written
// from being converted only partially.
func (r *flightRecorderReceiver) processFile(ctx context.Context, path string, profiles pprofile.Profiles, metrics pmetric.Metrics) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	state := fileState{size: info.Size(), modTime: info.ModTime()}
	tf, ok := r.files[path]
	if !ok || tf.state != state {
		// New or changed file: wait until it is stable.
		r.files[path] = trackedFile{state: state, watermark: tf.watermark}
		return nil
	}
	if tf.processed {
		return nil
	}
	// Mark as processed before converting, so a stable file that fails to
	// convert is not retried on every scrape, only once it changes.
	r.files[path] = trackedFile{state: state, processed: true, watermark: tf.watermark}

	newProfiles, newMetrics, last, err := convert(ctx, r.logger, f, tf.watermark)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	r.files[path] = trackedFile{state: state, processed: true, watermark: latest(tf.watermark, last)}
	setSourceFile(path, newProfiles, newMetrics)

	if err := newProfiles.MergeTo(profiles); err != nil {
		return err
	}
	mergeMetrics(newMetrics, metrics)
	return nil
}

// setSourceFile records the file the data was read from on every resource,
// so data from different files stays distinguishable after merging.
func setSourceFile(path string, profiles pprofile.Profiles, metrics pmetric.Metrics) {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	for _, rp := range profiles.ResourceProfiles().All() {
		rp.Resource().Attributes().PutStr(string(semconv.FilePathKey), path)
	}
	for _, rm := range metrics.ResourceMetrics().All() {
		rm.Resource().Attributes().PutStr(string(semconv.FilePathKey), path)
	}
}

// mergeMetrics merges metrics from src into dst.
func mergeMetrics(src, dst pmetric.Metrics) {
	src.ResourceMetrics().MoveAndAppendTo(dst.ResourceMetrics())
}
