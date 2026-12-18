package messages

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/android-sms-gateway/server/pkg/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const maxPendingBatch = 100

// externalKeyMarker matches content rows that still carry external blob
// references: the JSON field name of the storage key, quoted as it appears
// in the content column.
const externalKeyMarker = `%"storageKey"%`

// externalHashCandidate is one eligible row whose content still references
// external blobs that must be destroyed before the row hashes.
type externalHashCandidate struct {
	id   uint64
	keys []string
}

// unparsableContentRow is a marked row whose content column could not be
// parsed: its keys are unreadable, so the caller skips it with an error log
// naming it instead of aborting the whole cycle.
type unparsableContentRow struct {
	id    uint64
	extID string
}

// rowStorageKeys is the external blob keys of one aged message row together
// with the state the row had when the scan ran. Doomed rows (not pending)
// are deleted by the cleanup that follows; held rows (pending or
// cancelling) must keep their blobs unless they transition mid-run, which
// the caller re-checks at blob-delete time.
type rowStorageKeys struct {
	id    uint64
	extID string
	state ProcessingState
	keys  []string
}

type Repository struct {
	db *gorm.DB
}

func NewRepository(db *gorm.DB) *Repository {
	return &Repository{
		db: db,
	}
}

func (r *Repository) count(filter SelectFilter) (int64, error) {
	var total int64
	if err := filter.apply(r.db.Model((*messageModel)(nil))).Count(&total).Error; err != nil {
		return 0, err
	}

	return total, nil
}

func (r *Repository) find(filter SelectFilter, options SelectOptions) ([]messageModel, error) {
	query := filter.apply(r.db.Model((*messageModel)(nil)))

	// Apply pagination
	if options.Limit > 0 {
		query = query.Limit(options.Limit)
	}
	if options.Offset > 0 {
		query = query.Offset(options.Offset)
	}

	// Apply ordering
	switch {
	case options.SortField == SortFieldCreatedAtAsc:
		query = query.Order("messages.created_at ASC, messages.id ASC")
	case options.SortField == SortFieldCreatedAtDesc:
		query = query.Order("messages.created_at DESC, messages.id DESC")
	case options.OrderBy == MessagesOrderFIFO:
		query = query.Order("messages.schedule_at ASC, messages.priority DESC, messages.id ASC")
	default:
		query = query.Order("messages.schedule_at ASC, messages.priority DESC, messages.id DESC")
	}

	// Preload related data
	if options.WithRecipients {
		query = query.Preload("Recipients")
	}
	if filter.UserID == "" && options.WithDevice {
		query = query.Joins("Device")
	}
	if options.WithStates {
		query = query.Preload("States")
	}

	// Apply content filter
	if !options.WithContent {
		query = query.Omit("Content")
	}

	messages := make([]messageModel, 0, options.Limit)
	if err := query.Find(&messages).Error; err != nil {
		return nil, fmt.Errorf("failed to select messages: %w", err)
	}

	return messages, nil
}

func (r *Repository) list(filter SelectFilter, options SelectOptions) ([]messageModel, int64, error) {
	total, err := r.count(filter)
	if err != nil {
		return nil, 0, err
	}

	messages, err := r.find(filter, options)
	if err != nil {
		return nil, 0, err
	}

	return messages, total, nil
}

func (r *Repository) listPending(deviceID string, order Order) ([]messageModel, error) {
	messages, err := r.find(
		*new(SelectFilter).WithDeviceID(deviceID).WithState(ProcessingStatePending).WithState(ProcessingStateCancelling),
		*new(SelectOptions).IncludeContent().IncludeRecipients().WithLimit(maxPendingBatch).WithOrderBy(order),
	)
	if err != nil {
		return nil, err
	}

	return messages, nil
}

func (r *Repository) get(filter SelectFilter, options SelectOptions) (messageModel, error) {
	messages, _, err := r.list(filter, options)
	if err != nil {
		return messageModel{}, fmt.Errorf("failed to get message: %w", err)
	}

	if len(messages) == 0 {
		return messageModel{}, ErrMessageNotFound
	}

	if len(messages) > 1 {
		return messageModel{}, ErrMultipleMessagesFound
	}

	return messages[0], nil
}

func (r *Repository) Insert(message *messageModel) error {
	if err := r.db.Omit("Device").Create(message).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) || mysql.IsDuplicateKeyViolation(err) {
			return ErrMessageAlreadyExists
		}

		return fmt.Errorf("failed to insert message: %w", err)
	}

	return r.loadCreatedAt(message)
}

// loadCreatedAt reads the creation time assigned by the database back into the message.
//
// `created_at` is read-only for GORM (`gorm:"->"`), so the column is excluded from the INSERT and
// is filled in by its `DEFAULT CURRENT_TIMESTAMP(3)`. GORM reads such DB-generated columns back
// only through RETURNING, which the MySQL driver enables for MariaDB >= 10.5 only - on MySQL the
// in-memory value stays zero. Reading the column keeps the state returned by Enqueue identical to
// the one every later read observes.
func (r *Repository) loadCreatedAt(message *messageModel) error {
	if !message.CreatedAt.IsZero() {
		return nil
	}

	if err := r.db.
		Model(message).
		Select("created_at").
		Where("id = ?", message.ID).
		Take(message).Error; err != nil {
		return fmt.Errorf("failed to read created_at of inserted message: %w", err)
	}

	return nil
}

func (r *Repository) UpdateState(message *messageModel) error {
	err := r.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(message).Select("State").Updates(message).Error; err != nil {
			return err
		}

		for _, v := range message.States {
			v.MessageID = message.ID
			if err := tx.Model(&v).Clauses(clause.OnConflict{
				DoNothing: true,
			}).Create(&v).Error; err != nil {
				return err
			}
		}

		for _, v := range message.Recipients {
			if err := tx.Model((*messageRecipientModel)(nil)).
				Where("message_id = ? AND phone_number = ?", message.ID, v.PhoneNumber).
				Select("state", "error").
				Updates(map[string]any{"state": v.State, "error": v.Error}).Error; err != nil {
				return err
			}
		}

		return nil
	})

	if err != nil {
		return fmt.Errorf("failed to update message state: %w", err)
	}

	return nil
}

// HashProcessed hashes eligible rows, skipping every id in excludeIDs -
// rows whose external blobs could not be destroyed this cycle, or whose
// content could not be parsed. The update
// covers both content shapes: the COALESCE reads the first present scalar
// field and falls back to the attachments JSON, which is NULL for rows
// without attachments.
func (r *Repository) HashProcessed(ctx context.Context, ids, excludeIDs []uint64) (int64, error) {
	rawSQL := "UPDATE `messages` `m`, `message_recipients` `r`\n" +
		"SET `m`.`is_hashed` = true, `m`.`content` = SHA2(COALESCE(JSON_VALUE(`content`, '$.text'), JSON_VALUE(`content`, '$.data'), JSON_VALUE(`content`, '$.subject'), JSON_EXTRACT(`content`, '$.attachments')), 256), `r`.`phone_number` = LEFT(SHA2(phone_number, 256), 16)\n" +
		"WHERE `m`.`id` = `r`.`message_id` AND `m`.`is_hashed` = false AND `m`.`is_encrypted` = false AND `m`.`state` NOT IN ('Pending', 'Cancelling')"
	params := []any{}
	if len(ids) > 0 {
		rawSQL += " AND `m`.`id` IN (?)"
		params = append(params, ids)
	}
	if len(excludeIDs) > 0 {
		rawSQL += " AND `m`.`id` NOT IN (?)"
		params = append(params, excludeIDs)
	}

	res := r.db.WithContext(ctx).
		Exec(rawSQL, params...)
	if res.Error != nil {
		return 0, fmt.Errorf("sql error: %w", res.Error)
	}

	return res.RowsAffected, nil
}

// listExternalHashCandidates returns the eligible rows whose content still
// carries external blob references, with the keys the caller must destroy
// before hashing each row, plus the marked rows whose content could not be
// parsed. An unparsable row never aborts the scan: it is reported so the
// caller can log it and exclude it from the hash, keeping its refs (and
// therefore its blobs) recoverable.
func (r *Repository) listExternalHashCandidates(
	ctx context.Context,
	ids []uint64,
) ([]externalHashCandidate, []unparsableContentRow, error) {
	query := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Select("id", "ext_id", "content").
		Where("is_hashed = ?", false).
		Where("is_encrypted = ?", false).
		Where("state NOT IN ?", []ProcessingState{ProcessingStatePending, ProcessingStateCancelling}).
		Where("type = ?", MessageTypeMms).
		Where("content LIKE ?", externalKeyMarker)
	if len(ids) > 0 {
		query = query.Where("id IN ?", ids)
	}

	var rows []struct {
		ID      uint64
		ExtID   string
		Content string
	}
	if err := query.Find(&rows).Error; err != nil {
		return nil, nil, fmt.Errorf("failed to list messages with external attachments: %w", err)
	}

	candidates := make([]externalHashCandidate, 0, len(rows))
	unparsable := make([]unparsableContentRow, 0)
	for _, row := range rows {
		keys, err := externalKeys(row.Content)
		if err != nil {
			unparsable = append(unparsable, unparsableContentRow{id: row.ID, extID: row.ExtID})
			continue
		}
		if len(keys) == 0 {
			continue
		}
		candidates = append(candidates, externalHashCandidate{id: row.ID, keys: keys})
	}
	return candidates, unparsable, nil
}

func (r *Repository) CancelMessage(userID string, id string) error {
	res := r.db.Model((*messageModel)(nil)).
		Where("ext_id = ? AND state = ? AND user_id = ?", id, ProcessingStatePending, userID).
		Update("state", ProcessingStateCancelling)
	if res.Error != nil {
		return fmt.Errorf("failed to cancel message: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrMessageNotPending
	}
	return nil
}

// Cleanup removes aged messages that are not pending or cancelling, never
// touching the rows in excludeIDs (marked rows whose content could not be
// parsed - their keys are unreadable, so deleting the row would orphan
// their blobs with nothing to name).
func (r *Repository) Cleanup(ctx context.Context, until time.Time, excludeIDs []uint64) (int64, error) {
	query := r.db.
		WithContext(ctx).
		Where("state NOT IN ?", []ProcessingState{ProcessingStatePending, ProcessingStateCancelling}).
		Where("created_at < ?", until)
	if len(excludeIDs) > 0 {
		query = query.Where("id NOT IN ?", excludeIDs)
	}
	res := query.Delete(new(messageModel))
	return res.RowsAffected, res.Error
}

// storageKeysBefore lists the blob keys of the external attachments that
// belong to messages older than the given time, per row and with the state
// each row had when the scan ran. Every aged marked row is returned
// regardless of state: a row that is pending when the scan runs but
// processed by the delete that follows is exactly the race that used to
// orphan its blob silently. Marked rows whose content cannot be parsed are
// reported separately so the caller can log and skip them.
func (r *Repository) storageKeysBefore(
	ctx context.Context,
	until time.Time,
) ([]rowStorageKeys, []unparsableContentRow, error) {
	var rows []struct {
		ID      uint64
		ExtID   string
		State   ProcessingState
		Content string
	}
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Select("id", "ext_id", "state", "content").
		Where("created_at < ?", until).
		Where("type = ?", MessageTypeMms).
		Where("content LIKE ?", externalKeyMarker).
		Find(&rows).Error
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list attachment storage keys: %w", err)
	}

	var (
		byRow      []rowStorageKeys
		unparsable []unparsableContentRow
	)
	for _, row := range rows {
		rowKeys, parseErr := externalKeys(row.Content)
		if parseErr != nil {
			unparsable = append(unparsable, unparsableContentRow{id: row.ID, extID: row.ExtID})
			continue
		}
		if len(rowKeys) == 0 {
			continue
		}
		byRow = append(byRow, rowStorageKeys{
			id:    row.ID,
			extID: row.ExtID,
			state: row.State,
			keys:  rowKeys,
		})
	}
	return byRow, unparsable, nil
}

// existingIDs returns the subset of the given ids that still have a message
// row, so the caller can tell the rows it deleted from the rows a racing
// actor removed.
func (r *Repository) existingIDs(ctx context.Context, ids []uint64) ([]uint64, error) {
	var found []uint64
	if err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Where("id IN ?", ids).
		Pluck("id", &found).Error; err != nil {
		return nil, fmt.Errorf("failed to check message rows: %w", err)
	}
	return found, nil
}

func (r *Repository) CountPending(ctx context.Context, deviceID string) (int64, error) {
	var count int64
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Where("device_id = ?", deviceID).
		Where("state = ?", ProcessingStatePending).
		Where("schedule_at IS NULL OR schedule_at <= ?", time.Now()).
		Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("failed to count pending messages: %w", err)
	}
	return count, nil
}

func (r *Repository) GetOldestPendingTime(ctx context.Context, deviceID string) (*time.Time, error) {
	var msg messageModel
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Select("created_at").
		Where("device_id = ?", deviceID).
		Where("state = ?", ProcessingStatePending).
		Where("schedule_at IS NULL OR schedule_at <= ?", time.Now()).
		Order("id ASC").
		First(&msg).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil //nolint:nilnil // special meaning
		}
		return nil, fmt.Errorf("failed to get oldest pending message: %w", err)
	}
	return &msg.CreatedAt, nil
}

func (r *Repository) GetStatesInTimeWindow(
	ctx context.Context,
	deviceID string,
	since time.Time,
	limit int,
) ([]ProcessingState, error) {
	var states []ProcessingState
	err := r.db.WithContext(ctx).
		Model((*messageModel)(nil)).
		Select("state").
		Where("device_id = ? AND created_at >= ?", deviceID, since).
		Order("id DESC").
		Limit(limit).
		Pluck("state", &states).Error
	if err != nil {
		return nil, fmt.Errorf("failed to get failed message states in time window: %w", err)
	}
	return states, nil
}

// externalKeys extracts the external blob keys from one content column
// value. Rows without attachments yield no keys; a value that is not a
// record (for example already-hashed content) returns an error so the
// caller can skip and log that row instead of silently dropping keys it
// failed to read.
func externalKeys(content string) ([]string, error) {
	record, err := parseMmsRecord(content)
	if err != nil {
		return nil, err
	}

	var keys []string
	for _, attachment := range record.Attachments {
		if attachment.StorageKey != "" {
			keys = append(keys, attachment.StorageKey)
		}
	}
	return keys, nil
}
