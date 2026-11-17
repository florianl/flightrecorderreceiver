package flightrecorderreceiver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/bmatcuk/doublestar/v4"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/xconsumer"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.uber.org/zap"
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

	// processed holds the state of each file at the time it was converted.
	// It is only accessed from the scrape loop.
	processed map[string]fileState
}

// fileState identifies the content of a file without reading it.
type fileState struct {
	size    int64
	modTime time.Time
}

// newFlightRecorderReceiver creates a new flight recorder receiver instance.
func newFlightRecorderReceiver(cfg *Config, settings component.TelemetrySettings) *flightRecorderReceiver {
	// The context passed to Start must not be used for long-running work.
	ctx, cancel := context.WithCancel(context.Background())
	return &flightRecorderReceiver{
		cfg:       cfg,
		logger:    settings.Logger,
		ctx:       ctx,
		cancel:    cancel,
		processed: make(map[string]fileState),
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
	for path := range r.processed {
		if _, ok := matched[path]; !ok {
			delete(r.processed, path)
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
// and metrics, unless the file was already processed in its current state.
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
	if prev, ok := r.processed[path]; ok && prev == state {
		return nil
	}

	newProfiles, newMetrics, err := convert(ctx, r.logger, f)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	r.processed[path] = state

	if err := newProfiles.MergeTo(profiles); err != nil {
		return err
	}
	mergeMetrics(newMetrics, metrics)
	return nil
}

// mergeMetrics merges metrics from src into dst.
func mergeMetrics(src, dst pmetric.Metrics) {
	src.ResourceMetrics().MoveAndAppendTo(dst.ResourceMetrics())
}
