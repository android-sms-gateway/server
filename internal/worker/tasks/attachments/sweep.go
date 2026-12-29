package attachments

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/android-sms-gateway/server/internal/worker/executor"
	"go.uber.org/zap"
)

// errNonPositiveGrace marks an unsafe sweep configuration: a non-positive
// grace leaves no window for the insert-row -> Put -> update-key gap, so an
// in-flight upload's blob can be deleted before it is linked.
var errNonPositiveGrace = errors.New("attachment sweep grace must be positive")

type sweepTask struct {
	config    SweepConfig
	inboxRepo *inbox.Repository

	store storage.Store

	metrics *metrics
	logger  *zap.Logger
}

// NewSweepTask builds the orphan-blob sweep: it loads the referenced key set
// from the inbox, streams the store, and deletes unreferenced inbox/ blobs
// past the grace cutoff.
func NewSweepTask(
	config SweepConfig,
	inboxRepo *inbox.Repository,
	store storage.Store,
	metrics *metrics,
	logger *zap.Logger,
) executor.PeriodicTask {
	return &sweepTask{
		config:    config,
		inboxRepo: inboxRepo,

		store: store,

		metrics: metrics,
		logger:  logger,
	}
}

// Interval implements executor.PeriodicTask.
func (s *sweepTask) Interval() time.Duration {
	return s.config.Interval
}

// Name implements executor.PeriodicTask. It is also the MySQL GET_LOCK name
// the executor takes around every run.
func (s *sweepTask) Name() string {
	return "attachments:sweep"
}

// Run implements executor.PeriodicTask. One cycle: load the referenced set,
// stream the store, delete qualifying orphans. Any store or key-load failure
// is logged, counted and returned so the executor records the failed result
// and the next interval retries - the task never panics and never retries a
// delete inside the same cycle.
func (s *sweepTask) Run(ctx context.Context) error {
	s.metrics.IncCycles()
	if err := s.sweep(ctx); err != nil {
		s.metrics.IncErrors()
		return err
	}
	return nil
}

func (s *sweepTask) sweep(ctx context.Context) error {
	// With no blob store configured there is nothing to scan: skip the
	// referenced-key load entirely instead of listing an empty store.
	if !storage.Enabled(s.store) {
		return nil
	}

	// A non-positive grace would put the cutoff at or after now, so a blob
	// written after the referenced-key snapshot but before setAttachmentStorageKey
	// could pass the age check and be deleted while still in flight. Fail the
	// cycle instead of sweeping without a grace window.
	if s.config.Grace <= 0 {
		return fmt.Errorf("%w: %s", errNonPositiveGrace, s.config.Grace)
	}

	// Capture the cutoff before the referenced-key load: the load is a
	// full-table scan and must not consume the grace window, or a blob
	// linked during the query could age past the cutoff and be deleted
	// while still referenced.
	cutoff := time.Now().Add(-s.config.Grace)

	referenced, err := s.inboxRepo.StorageKeys(ctx)
	if err != nil {
		return fmt.Errorf("failed to load referenced storage keys: %w", err)
	}
	refSet := make(map[string]struct{}, len(referenced))
	for _, key := range referenced {
		refSet[key] = struct{}{}
	}

	err = s.store.List(ctx, func(info storage.ObjectInfo) error {
		if _, ok := refSet[info.Key]; ok {
			return nil
		}
		if !strings.HasPrefix(info.Key, storage.Prefix) {
			s.logger.Warn(
				"skipping foreign storage key",
				zap.String("key", info.Key),
			)
			return nil
		}
		// Directory pseudo-keys (S3 CommonPrefix style) end in '/' and
		// carry a zero ModTime that passes the grace cutoff below; they
		// are not blobs and Delete would reject them (ErrInvalidKey),
		// aborting the cycle. Recursive listing never yields them on s3,
		// but skip them here as defense in depth.
		if strings.HasSuffix(info.Key, "/") {
			s.logger.Warn(
				"skipping directory storage key",
				zap.String("key", info.Key),
			)
			return nil
		}
		if !info.ModTime.Before(cutoff) {
			return nil
		}
		if delErr := s.store.Delete(ctx, info.Key); delErr != nil {
			s.logger.Error(
				"failed to delete orphan attachment blob",
				zap.String("key", info.Key),
				zap.Error(delErr),
			)
			return fmt.Errorf("failed to delete orphan blob %q: %w", info.Key, delErr)
		}
		s.metrics.IncRemovals()
		s.logger.Info(
			"removed orphan attachment blob",
			zap.String("key", info.Key),
		)
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to list attachment blobs: %w", err)
	}
	return nil
}

var _ executor.PeriodicTask = (*sweepTask)(nil)
