package inbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	"github.com/android-sms-gateway/server/internal/storage"
	"go.uber.org/zap"
)

// Service provides business logic for inbox messages.
type Service struct {
	config Config

	eventsSvc *events.Service

	inbox *Repository

	store storage.Store

	logger *zap.Logger
}

// NewService creates a new Service.
func NewService(
	config Config,
	eventsSvc *events.Service,
	inbox *Repository,
	store storage.Store,
	logger *zap.Logger,
) *Service {
	return &Service{
		config: config,

		eventsSvc: eventsSvc,

		inbox: inbox,

		store: store,

		logger: logger,
	}
}

func (s *Service) Refresh(
	userID string,
	deviceID *string,
	since, until time.Time,
	types []smsgateway.IncomingMessageType,
	webhookDelivery smsgateway.WebhookDelivery,
) error {
	event := events.NewMessagesExportRequestedEvent(since, until, types, webhookDelivery)

	if err := s.eventsSvc.Notify(userID, deviceID, event); err != nil {
		return fmt.Errorf("failed to notify device: %w", err)
	}

	return nil
}

// InsertBatch stores a batch of encrypted inbox messages.
// Attachment payloads strictly above the configured inline threshold are
// written to the blob store after the rows commit and the rows then point at
// them; smaller payloads stay inline in the database. With no blob store
// configured the threshold is a hard cap instead: any payload the split
// would externalize rejects the whole batch before anything is inserted.
// Returns ErrNotEncrypted if any message has IsEncrypted=false.
// Returns ErrEmptyBatch if the slice is empty.
// Returns ErrAttachmentTooLarge if the store is disabled and any payload
// exceeds the inline limit.
func (s *Service) InsertBatch(ctx context.Context, deviceID string, msgs []MessageInput) error {
	if len(msgs) == 0 {
		return ErrEmptyBatch
	}

	for _, m := range msgs {
		if !m.IsEncrypted {
			return ErrNotEncrypted
		}
	}

	repoMsgs, pending := s.splitExternal(msgs)

	if err := s.rejectOverLimitPending(pending); err != nil {
		return err
	}

	ids, err := s.inbox.InsertBatch(ctx, deviceID, repoMsgs)
	if err != nil {
		return fmt.Errorf("failed to insert inbox messages: %w", err)
	}

	for _, p := range pending {
		if linkErr := s.linkPending(ctx, deviceID, msgs, ids, p); linkErr != nil {
			return linkErr
		}
	}

	return nil
}

// linkPending writes one externalized payload and points its row at the blob.
// For a message that already existed (id 0) it first checks whether the row
// still needs the link: a row left with neither inline data nor a storage key
// (a blob write that failed after the insert) would otherwise stay broken
// forever because the duplicate-key guard skips the message on every re-POST.
func (s *Service) linkPending(
	ctx context.Context,
	deviceID string,
	msgs []MessageInput,
	ids []uint64,
	p pendingPut,
) error {
	msgID := ids[p.msgIndex]
	if msgID != 0 {
		return s.linkBlob(ctx, msgID, p)
	}
	existingID, err := s.inbox.findMessageIDByExtID(ctx, deviceID, msgs[p.msgIndex].ExtID)
	if err != nil {
		return err
	}
	needsLink, err := s.attachmentNeedsLink(ctx, existingID, p)
	if err != nil {
		return err
	}
	if !needsLink {
		return nil
	}
	return s.linkBlob(ctx, existingID, p)
}

// List returns inbox messages for a user.
func (s *Service) List(userID string, filter ListFilter, opts ListOptions) ([]Message, int64, error) {
	return s.inbox.list(userID, filter, opts)
}

// GetAttachment returns a single attachment, verifying user ownership of the
// parent message. The Reader is always non-nil on success: inline payloads
// are served from the row bytes, external payloads from the blob store.
// StreamSize frames the reader with the server-owned row size (exact payload
// length), or -1 when an external row has NULL size (no blob Stat is made).
// The caller must not close the reader itself when it hands it to a response
// body writer that closes it after the write.
func (s *Service) GetAttachment(
	ctx context.Context,
	userID string,
	messageExtID string,
	partID int64,
) (*Attachment, error) {
	row, candidates, err := s.inbox.findAttachmentByExtID(ctx, messageExtID, userID, partID)
	if err != nil {
		return nil, err
	}

	if candidates > 1 {
		s.logger.Warn(
			"ambiguous attachment part across devices; serving lowest message id",
			zap.String("ext_id", messageExtID),
			zap.Int64("part_id", partID),
			zap.Uint64("chosen_message_id", row.MessageID),
			zap.Int("candidates", candidates),
		)
	}

	att := row.toDomain()
	switch {
	case row.StorageKey != nil:
		reader, openErr := s.store.Open(ctx, *row.StorageKey)
		if openErr != nil {
			if errors.Is(openErr, storage.ErrNotFound) {
				s.logger.Error(
					"attachment blob missing",
					zap.Uint64("message_id", row.MessageID),
					zap.Int64("part_id", partID),
					zap.String("storage_key", *row.StorageKey),
					zap.Error(openErr),
				)
				return nil, fmt.Errorf("%w: %s", ErrBlobMissing, *row.StorageKey)
			}
			return nil, fmt.Errorf("failed to open attachment blob: %w", openErr)
		}
		att.Reader = reader
		att.StreamSize = -1 // external with NULL size: blob not Stat'ed, length unknown
		if att.Size != nil {
			att.StreamSize = *att.Size
		}
	case row.Data == nil:
		s.logger.Error(
			"attachment row has no payload",
			zap.Uint64("message_id", row.MessageID),
			zap.Int64("part_id", partID),
		)
		return nil, fmt.Errorf("%w: row has no inline data and no storage key", ErrBlobMissing)
	default:
		att.Reader = io.NopCloser(bytes.NewReader(row.Data))
		att.StreamSize = int64(len(row.Data))
	}
	return &att, nil
}

// splitExternal copies the batch for the repository: every attachment payload
// strictly above the inline threshold is moved aside for the blob store so
// the row is inserted with a NULL data column. The payloads come back with
// the index of their message, ready to be written after the transaction.
// With no blob store configured the caller rejects a non-empty pending list
// before inserting (the threshold is a hard cap there), so the split itself
// stays mode-agnostic.
func (s *Service) splitExternal(msgs []MessageInput) ([]MessageInput, []pendingPut) {
	repoMsgs := make([]MessageInput, len(msgs))
	pending := make([]pendingPut, 0)

	for i, m := range msgs {
		repoMsgs[i] = m
		if len(m.Attachments) == 0 {
			continue
		}

		atts := make([]AttachmentInput, len(m.Attachments))
		for j, a := range m.Attachments {
			atts[j] = a
			if int64(len(a.Data)) <= s.config.InlineMaxBytes {
				continue
			}
			pending = append(pending, pendingPut{
				msgIndex: i,
				partID:   a.PartID,
				data:     a.Data,
			})
			atts[j].Data = nil
		}
		repoMsgs[i].Attachments = atts
	}

	return repoMsgs, pending
}

// attachmentNeedsLink reports whether the attachment row still carries neither
// inline data nor a storage key, i.e. its blob write was interrupted between
// the row insert and the link. Rows already linked (or still inline) are left
// alone so a re-POST never rewrites a healthy payload.
func (s *Service) attachmentNeedsLink(
	ctx context.Context,
	msgID uint64,
	p pendingPut,
) (bool, error) {
	att, err := s.inbox.findAttachment(ctx, msgID, p.partID)
	if err != nil {
		return false, fmt.Errorf("failed to load existing attachment: %w", err)
	}
	return att.StorageKey == nil && att.Data == nil, nil
}

// rejectOverLimitPending is the disabled-store hard cap: with no blob store
// configured, any payload the split externalized has nowhere to go, so the
// batch rejects before anything is inserted. A nil error means the batch
// may proceed - either nothing was split out, or a store is configured to
// hold what was.
func (s *Service) rejectOverLimitPending(pending []pendingPut) error {
	if len(pending) == 0 || storage.Enabled(s.store) {
		return nil
	}

	p := pending[0]
	return fmt.Errorf(
		"%w: part %d is %d bytes, limit %d bytes",
		ErrAttachmentTooLarge, p.partID, len(p.data), s.config.InlineMaxBytes,
	)
}

// linkBlob writes the payload to the blob store and only then points the row
// at it with its storage key and byte length, so a row never references a
// blob whose write failed. The heal/re-POST path re-enters here, so a row
// interrupted between insert and link gains both values on the retry.
func (s *Service) linkBlob(ctx context.Context, msgID uint64, p pendingPut) error {
	key := storage.Key(msgID, p.partID)
	if err := s.store.Put(ctx, key, p.data); err != nil {
		return fmt.Errorf("failed to store attachment blob: %w", err)
	}

	if err := s.inbox.setAttachmentStorageKey(ctx, msgID, p.partID, key, int64(len(p.data))); err != nil {
		return fmt.Errorf("failed to reference attachment blob: %w", err)
	}
	return nil
}
