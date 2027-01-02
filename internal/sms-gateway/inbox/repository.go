package inbox

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/android-sms-gateway/server/pkg/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// candidateProbeLimit caps how many competing attachment rows
// findAttachmentByExtID fetches: 1 proves existence, 2 proves ambiguity.
const candidateProbeLimit = 2

// Repository provides data access for inbox messages. It touches only the
// database: the blob store and its metrics stay out of this layer, and the
// retention orchestration that needs them lives at service level.
type Repository struct {
	db *gorm.DB
}

// NewRepository creates a new Repository.
func NewRepository(db *gorm.DB) *Repository {
	return &Repository{db: db}
}

// InsertBatch stores multiple inbox messages in a single transaction.
// Uses OnConflict{DoNothing: true} for idempotency on the (ext_id, device_id) unique index.
// Returns the database ID of each message in input order; a message that
// already existed yields 0.
func (r *Repository) InsertBatch(
	ctx context.Context,
	deviceID string,
	msgs []MessageInput,
) ([]uint64, error) {
	if len(msgs) == 0 {
		return nil, nil
	}

	models := make([]*messageModel, 0, len(msgs))
	for _, msg := range msgs {
		models = append(models, newMessageModel(deviceID, msg))
	}

	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, msg := range models {
			if err := insertMessageWithAttachments(tx, msg); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to insert inbox message batch: %w", err)
	}

	ids := make([]uint64, len(models))
	for i, msg := range models {
		ids[i] = msg.ID
	}
	return ids, nil
}

// StorageKeys lists every non-null storage key in inbox_attachments. The
// orphan sweep loads the whole referenced set in one query: storage_key has
// no index, so per-key lookups would each be a table scan.
func (r *Repository) StorageKeys(ctx context.Context) ([]string, error) {
	var keys []string
	err := r.db.WithContext(ctx).
		Table("inbox_attachments").
		Where("storage_key IS NOT NULL").
		Pluck("storage_key", &keys).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list attachment storage keys: %w", err)
	}
	return keys, nil
}

// deleteMessagesBefore removes the inbox messages older than the given time.
// Their attachments go with them through the foreign-key cascade; external
// blobs are not reachable from the database and are removed by the
// service-level cleanup that calls this.
func (r *Repository) deleteMessagesBefore(ctx context.Context, until time.Time) (int64, error) {
	result := r.db.WithContext(ctx).
		Where("received_at < ?", until).
		Delete(new(messageModel))
	if result.Error != nil {
		return 0, fmt.Errorf("failed to delete inbox messages: %w", result.Error)
	}
	return result.RowsAffected, nil
}

// list returns inbox messages for a user with filtering and pagination.
func (r *Repository) list(userID string, filter ListFilter, opts ListOptions) ([]Message, int64, error) {
	query := r.db.Model((*messageModel)(nil)).
		Joins("JOIN devices ON inbox.device_id = devices.id").
		Where("devices.user_id = ?", userID)

	query = filter.apply(query)

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("failed to count inbox messages: %w", err)
	}

	query = opts.apply(query)

	query = query.Order("inbox.received_at DESC, inbox.id DESC")

	var messages []messageModel
	if err := query.Find(&messages).Error; err != nil {
		return nil, 0, fmt.Errorf("failed to list inbox messages: %w", err)
	}

	result := make([]Message, 0, len(messages))
	for i := range messages {
		result = append(result, messages[i].toDomain())
	}

	return result, total, nil
}

// findAttachmentByExtID resolves an attachment by external message ID,
// part ID and owning user, across every device row carrying that ext_id.
// Since d5c5a11 the same MMS carries the same public ID on every handset
// while partIds stay handset-local, so the ext_id alone is ambiguous:
// the row that actually owns the part must win. Ties (same partId on
// several handsets, different bytes) resolve deterministically to the
// lowest inbox id; there is no device signal in the request to do
// better (option B, logged conflict C1). Two rows are fetched so the
// caller can warn when a tie exists: candidates > 1 means the ext_id +
// partId pair is ambiguous across the user's devices. Returns the
// winning attachment row (its MessageID is the parent message id) and
// the candidate count capped at 2.
func (r *Repository) findAttachmentByExtID(
	ctx context.Context,
	extID string,
	userID string,
	partID int64,
) (*attachmentModel, int, error) {
	var atts []attachmentModel
	err := r.db.WithContext(ctx).
		Table("inbox_attachments").
		Select("inbox_attachments.*, inbox.id AS message_id").
		Joins("JOIN inbox ON inbox.id = inbox_attachments.message_id").
		Joins("JOIN devices ON inbox.device_id = devices.id").
		Where("inbox.ext_id = ? AND devices.user_id = ? AND inbox_attachments.part_id = ?", extID, userID, partID).
		Order("inbox.id ASC").
		Limit(candidateProbeLimit).
		Scan(&atts).Error
	if err != nil {
		return nil, 0, fmt.Errorf("failed to find attachment: %w", err)
	}
	if len(atts) == 0 {
		return nil, 0, ErrNotFound
	}
	return &atts[0], len(atts), nil
}

// findMessageIDByExtID returns the database id of an inbox message by its
// device-scoped external id. It is the lookup a re-POST needs to reach rows
// that already exist, because the insert reports them as skipped.
func (r *Repository) findMessageIDByExtID(
	ctx context.Context,
	deviceID string,
	extID string,
) (uint64, error) {
	var id uint64
	err := r.db.WithContext(ctx).
		Raw("SELECT id FROM inbox WHERE ext_id = ? AND device_id = ?", extID, deviceID).
		Scan(&id).Error
	if err != nil {
		return 0, fmt.Errorf("failed to find inbox message id: %w", err)
	}
	if id == 0 {
		return 0, ErrNotFound
	}
	return id, nil
}

// findAttachment returns the attachment row for a message part. The row is
// the source of truth the read path is built from: inline bytes, storage
// key and metadata, from which the service constructs the domain
// attachment.
func (r *Repository) findAttachment(
	ctx context.Context,
	messageID uint64,
	partID int64,
) (*attachmentModel, error) {
	var att attachmentModel
	err := r.db.WithContext(ctx).
		Where("message_id = ? AND part_id = ?", messageID, partID).
		First(&att).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("failed to find attachment: %w", err)
	}
	return &att, nil
}

// setAttachmentStorageKey points an already-inserted attachment row at its
// blob and records the payload length the blob holds. It runs after the
// blob was written so a row never references a blob that is not stored,
// and so the size it writes is the length of bytes that actually exist.
func (r *Repository) setAttachmentStorageKey(
	ctx context.Context,
	messageID uint64,
	partID int64,
	key string,
	size int64,
) error {
	result := r.db.WithContext(ctx).
		Model((*attachmentModel)(nil)).
		Where("message_id = ? AND part_id = ?", messageID, partID).
		Updates(map[string]any{"storage_key": key, "size": size})
	if result.Error != nil {
		return fmt.Errorf("failed to set attachment storage key: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		// MySQL reports zero changed rows when the row already carries
		// this exact key and size (a concurrent duplicate upload linked
		// it first). Only a genuinely missing row is ErrNotFound.
		if _, err := r.findAttachment(ctx, messageID, partID); err != nil {
			return fmt.Errorf("failed to set attachment storage key: %w", err)
		}
	}
	return nil
}

// storageKeysBefore lists the storage keys of the external attachments that
// belong to messages older than the given time.
func (r *Repository) storageKeysBefore(ctx context.Context, until time.Time) ([]string, error) {
	var keys []string
	err := r.db.WithContext(ctx).
		Table("inbox_attachments").
		Joins("JOIN inbox ON inbox.id = inbox_attachments.message_id").
		Where("inbox.received_at < ?", until).
		Where("inbox_attachments.storage_key IS NOT NULL").
		Pluck("inbox_attachments.storage_key", &keys).Error
	if err != nil {
		return nil, fmt.Errorf("failed to list attachment storage keys: %w", err)
	}
	return keys, nil
}

func insertMessageWithAttachments(tx *gorm.DB, msg *messageModel) error {
	result := tx.Omit("Device", "Attachments").Clauses(
		clause.OnConflict{DoNothing: true},
	).Create(msg)
	if result.Error != nil {
		return fmt.Errorf("failed to insert inbox message: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		// The row already existed: zero any stale id so callers can tell the
		// message was skipped.
		msg.ID = 0
		return nil
	}
	if len(msg.Attachments) > 0 {
		for i := range msg.Attachments {
			msg.Attachments[i].MessageID = msg.ID
		}
		if err := tx.Create(&msg.Attachments).Error; err != nil {
			// DoNothing is not observable at the message level on every
			// driver (RETURNING reports the existing row for a conflict), so
			// a duplicate on the attachment unique key is the reliable signal
			// that this message was posted before: keep the re-POST
			// idempotent instead of failing the batch.
			if errors.Is(err, gorm.ErrDuplicatedKey) || mysql.IsDuplicateKeyViolation(err) {
				msg.ID = 0
				return nil
			}
			return fmt.Errorf("failed to insert attachments: %w", err)
		}
	}
	return nil
}
