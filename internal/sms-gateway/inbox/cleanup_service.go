package inbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/android-sms-gateway/server/internal/storage"
	"go.uber.org/zap"
)

// CleanupService removes expired inbox messages together with their external
// blobs. Retention is its own service-level entry point: the repository is
// database-only, and the worker runs retention without the event bus the full
// Service depends on.
type CleanupService struct {
	inbox *Repository

	store storage.Store

	logger *zap.Logger
}

// NewCleanupService creates the retention service.
func NewCleanupService(
	inbox *Repository,
	store storage.Store,
	logger *zap.Logger,
) *CleanupService {
	return &CleanupService{
		inbox: inbox,

		store: store,

		logger: logger,
	}
}

// Cleanup deletes the inbox messages older than until and then the blobs their
// external attachments point at. Rows go first so the foreign-key cascade
// never leaves a row referencing a deleted blob; a blob that refuses to go is
// retried once immediately, and a key that still fails is reported by an error
// log naming it - the row is already gone by then, so the blob is an orphan
// until the GC sweep removes it. With no blob store configured there is
// nothing to delete - rows still go, and the keys are left untouched rather
// than failing retention on a store that was never set up.
func (s *CleanupService) Cleanup(ctx context.Context, until time.Time) (int64, error) {
	keys := []string(nil)
	if storage.Enabled(s.store) {
		var err error
		keys, err = s.inbox.storageKeysBefore(ctx, until)
		if err != nil {
			return 0, err
		}
	}

	rows, err := s.inbox.deleteMessagesBefore(ctx, until)
	if err != nil {
		return 0, err
	}

	var errs []error
	for _, key := range keys {
		if delErr := s.store.Delete(ctx, key); delErr != nil {
			if retryErr := s.store.Delete(ctx, key); retryErr != nil {
				s.logger.Error(
					"failed to delete attachment blob",
					zap.String("storage_key", key),
					zap.Error(retryErr),
				)
				errs = append(errs, fmt.Errorf("failed to delete attachment blob %q: %w", key, retryErr))
			}
		}
	}
	if joinErr := errors.Join(errs...); joinErr != nil {
		return rows, joinErr
	}
	return rows, nil
}
