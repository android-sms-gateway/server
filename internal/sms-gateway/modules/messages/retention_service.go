package messages

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/android-sms-gateway/server/internal/storage"
	"go.uber.org/zap"
)

// RetentionService applies the outbound retention policy: it destroys
// external attachment blobs before hashing processed unencrypted messages
// and deletes them together with the rows the cleanup task removes. The
// repository stays database-only; this service owns every blob interaction.
type RetentionService struct {
	messages *Repository

	store storage.Store

	logger *zap.Logger
}

// NewRetentionService creates the outbound retention service.
func NewRetentionService(
	messages *Repository,
	store storage.Store,
	logger *zap.Logger,
) *RetentionService {
	return &RetentionService{
		messages: messages,

		store: store,

		logger: logger,
	}
}

// HashProcessed destroys the external blobs of eligible rows and then
// hashes them. A row whose blob deletion fails permanently, or whose
// content cannot be parsed, is excluded from the hash update this cycle
// and reported by an error log naming it: the refs must never be erased
// while plaintext may still exist in the blob. The next cycle retries the
// row (the sweep is the backstop).
func (s *RetentionService) HashProcessed(ctx context.Context, ids []uint64) (int64, error) {
	candidates, unparsable, err := s.messages.listExternalHashCandidates(ctx, ids)
	if err != nil {
		return 0, err
	}

	failedIDs := make([]uint64, 0, len(unparsable))
	for _, row := range unparsable {
		// Skip, do not abort: the rest of the cycle must still run, and
		// the excluded row keeps its refs so its blobs stay recoverable.
		failedIDs = append(failedIDs, row.id)
		s.logger.Error(
			"skipping unparsable message content",
			zap.Uint64("message_id", row.id),
			zap.String("ext_id", row.extID),
		)
	}

	var blobErrs []error
	for _, candidate := range candidates {
		rowErrs := make([]error, 0, len(candidate.keys))
		for _, key := range candidate.keys {
			if delErr := s.deleteBlob(ctx, key); delErr != nil {
				rowErrs = append(rowErrs, delErr)
			}
		}
		if len(rowErrs) > 0 {
			failedIDs = append(failedIDs, candidate.id)
			blobErrs = append(blobErrs, rowErrs...)
		}
	}

	rows, hashErr := s.messages.HashProcessed(ctx, ids, failedIDs)
	if hashErr != nil {
		hashErr = fmt.Errorf("failed to hash processed messages: %w", hashErr)
	}
	return rows, errors.Join(hashErr, errors.Join(blobErrs...))
}

// Cleanup removes messages older than until and then the blobs their
// external attachments point at. Keys are collected before the delete
// because the content column dies with the row; rows go before blobs so a
// row never references a deleted blob. A blob that refuses to go is
// retried once immediately, and a key that still fails is reported by an
// error log naming it - the row is already gone by then, so the blob is an
// orphan until the sweep removes it. A marked row whose content cannot be
// parsed is skipped with an error log naming it and excluded from the
// delete, so its keys are never lost with it.
func (s *RetentionService) Cleanup(ctx context.Context, until time.Time) (int64, error) {
	byRow, unparsable, err := s.messages.storageKeysBefore(ctx, until)
	if err != nil {
		return 0, err
	}

	excludeIDs := make([]uint64, 0, len(unparsable))
	for _, row := range unparsable {
		excludeIDs = append(excludeIDs, row.id)
		s.logger.Error(
			"skipping unparsable message content",
			zap.Uint64("message_id", row.id),
			zap.String("ext_id", row.extID),
		)
	}

	rows, err := s.messages.Cleanup(ctx, until, excludeIDs)
	if err != nil {
		return 0, err
	}

	var (
		errs []error
		held []rowStorageKeys
	)
	for _, row := range byRow {
		if row.state == ProcessingStatePending || row.state == ProcessingStateCancelling {
			held = append(held, row)
			continue
		}
		for _, key := range row.keys {
			if delErr := s.deleteBlob(ctx, key); delErr != nil {
				errs = append(errs, delErr)
			}
		}
	}
	if len(held) > 0 {
		errs = append(errs, s.reapHeldBlobs(ctx, held)...)
	}
	return rows, errors.Join(errs...)
}

// deleteBlob removes one blob, retrying once immediately. A persistent
// failure is logged with the key and returned so the caller can exclude
// the row and surface the error.
func (s *RetentionService) deleteBlob(ctx context.Context, key string) error {
	if delErr := s.store.Delete(ctx, key); delErr != nil {
		if retryErr := s.store.Delete(ctx, key); retryErr != nil {
			s.logger.Error(
				"failed to delete attachment blob",
				zap.String("storage_key", key),
				zap.Error(retryErr),
			)
			return fmt.Errorf("failed to delete attachment blob %q: %w", key, retryErr)
		}
	}
	return nil
}

// reapHeldBlobs handles the keys of rows that were pending or cancelling
// when the key scan ran: the row delete above leaves those rows alone, so
// while the row still exists the blob must stay. A held row that is gone at
// blob-delete time lost its row outside this run's delete (a race or a
// crashed concurrent run) - the blob would be a silent orphan, so the log
// names the key as the signal and the blob is removed while the key is
// still known. The sweep remains the backstop for whatever slips through.
func (s *RetentionService) reapHeldBlobs(ctx context.Context, held []rowStorageKeys) []error {
	ids := make([]uint64, 0, len(held))
	for _, row := range held {
		ids = append(ids, row.id)
	}

	present, err := s.messages.existingIDs(ctx, ids)
	if err != nil {
		return []error{err}
	}

	var errs []error
	for _, row := range held {
		if slices.Contains(present, row.id) {
			continue
		}
		for _, key := range row.keys {
			s.logger.Error(
				"attachment blob orphan signal: message row gone at blob delete",
				zap.String("storage_key", key),
				zap.Uint64("message_id", row.id),
				zap.String("ext_id", row.extID),
			)
			if delErr := s.deleteBlob(ctx, key); delErr != nil {
				errs = append(errs, delErr)
			}
		}
	}
	return errs
}
