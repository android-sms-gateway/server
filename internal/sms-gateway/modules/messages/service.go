package messages

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/db"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/capcom6/go-helpers/anys"
	"github.com/capcom6/go-helpers/slices"
	"github.com/nyaruka/phonenumbers"
	"github.com/samber/lo"
	"go.uber.org/zap"
)

// blobKeyRandomBytes is the entropy of the random component of an outbound
// attachment key.
const blobKeyRandomBytes = 16

type EnqueueOptions struct {
	SkipPhoneValidation bool
}

type Service struct {
	config Config

	limiter   *Limiter
	messages  *Repository
	eventsSvc *events.Service
	store     storage.Store

	metrics       *metrics
	cache         *stateCache
	countCache    *countCache
	hashingWorker *hashingWorker

	logger *zap.Logger
	idgen  func() string
}

func NewService(
	config Config,

	limiter *Limiter,
	messages *Repository,
	eventsSvc *events.Service,
	store storage.Store,

	metrics *metrics,
	cache *stateCache,
	countCache *countCache,
	hashingTask *hashingWorker,

	logger *zap.Logger,
	idgen db.IDGen,
) *Service {
	return &Service{
		config: config,

		limiter:   limiter,
		messages:  messages,
		eventsSvc: eventsSvc,
		store:     store,

		metrics:       metrics,
		cache:         cache,
		countCache:    countCache,
		hashingWorker: hashingTask,

		logger: logger,
		idgen:  idgen,
	}
}

func (s *Service) RunBackgroundTasks(ctx context.Context, wg *sync.WaitGroup) {
	wg.Go(func() {
		s.hashingWorker.Run(ctx)
	})
	wg.Go(func() {
		s.limiter.Run(ctx)
	})
}

func (s *Service) SelectPending(ctx context.Context, deviceID string, order Order) ([]Message, error) {
	if order == "" {
		order = MessagesOrderLIFO
	}

	messages, err := s.messages.listPending(deviceID, order)
	if err != nil {
		return nil, err
	}

	// One unreadable row must not take the whole batch down: skip it with
	// an error log naming it (the row stays pending - its blob is already
	// gone, so the log is the signal) and serve the rest.
	readable := make([]messageModel, 0, len(messages))
	for i := range messages {
		if reErr := s.rehydrateContent(ctx, &messages[i]); reErr != nil {
			s.logger.Error(
				"skipping pending message with unreadable content",
				zap.String("id", messages[i].ExtID),
				zap.String("device_id", deviceID),
				zap.Error(reErr),
			)
			continue
		}
		readable = append(readable, messages[i])
	}

	return slices.MapOrError(readable, messageToDomain) //nolint:wrapcheck // already wrapped
}

func (s *Service) UpdateState(ctx context.Context, device *devices.Device, message MessageStateInput) error {
	existing, err := s.messages.get(
		*new(SelectFilter).WithExtID(message.ID).WithDeviceID(device.ID),
		*new(SelectOptions).IncludeContent(),
	)
	if err != nil {
		return err
	}

	if message.State == ProcessingStatePending {
		message.State = ProcessingStateProcessed
	}

	existing.State = message.State
	existing.States = lo.MapToSlice(
		message.States,
		func(key string, value time.Time) messageStateModel {
			return messageStateModel{
				ID:        0,
				MessageID: existing.ID,
				State:     ProcessingState(key),
				UpdatedAt: value,
			}
		},
	)
	existing.Recipients = s.recipientsStateToModel(message.Recipients, existing.IsHashed)

	// The state transition is persisted first and is never gated on blob
	// readability: a missing attachment blob must not keep a good row in
	// Pending.
	if updErr := s.messages.UpdateState(&existing); updErr != nil {
		return updErr
	}

	s.hashingWorker.Enqueue(existing.ID)
	s.metrics.IncTotal(string(existing.State))

	// The cache is fed only with fully rehydrated content: when
	// rehydration fails the write is skipped (a hit may never carry a ref
	// or an empty payload) and the read path rehydrates - and fails
	// honestly - on its own.
	if reErr := s.rehydrateContent(ctx, &existing); reErr != nil {
		s.logger.Warn(
			"failed to rehydrate message content for cache",
			zap.String("id", existing.ExtID),
			zap.Error(reErr),
		)
		return nil
	}
	state, err := existing.toStateDomain()
	if err != nil {
		s.logger.Warn(
			"failed to build message state for cache",
			zap.String("id", existing.ExtID),
			zap.Error(err),
		)
		return nil
	}

	if cacheErr := s.cache.Set(
		context.Background(),
		device.UserID,
		existing.ExtID,
		state,
	); cacheErr != nil {
		s.logger.Warn("failed to cache message", zap.String("id", existing.ExtID), zap.Error(cacheErr))
	}

	return nil
}

func (s *Service) SelectStates(
	ctx context.Context,
	userID string,
	filter SelectFilter,
	options SelectOptions,
) ([]MessageState, int64, error) {
	filter.UserID = userID

	total, hit, err := s.countCache.Count(filter.hash(), func() (int64, error) {
		return s.messages.count(filter)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("failed to count messages: %w", err)
	}
	s.metrics.IncCountCache(hit)

	messages, err := s.messages.find(filter, options)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to select messages: %w", err)
	}

	result, err := slices.MapOrError(
		messages,
		func(m messageModel) (*MessageState, error) {
			if reErr := s.rehydrateContent(ctx, &m); reErr != nil {
				return nil, reErr
			}
			return m.toStateDomain()
		},
	)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to map messages: %w", err)
	}

	return lo.FromSlicePtr(result), total, nil
}

func (s *Service) GetState(ctx context.Context, userID string, id string) (*MessageState, error) {
	state, err := s.cache.Get(context.Background(), userID, id)
	if err == nil {
		s.metrics.IncCache(true)

		// Cache nil entries represent "not found" and prevent repeated lookups
		if state == nil {
			return nil, ErrMessageNotFound
		}
		return state, nil
	}
	s.metrics.IncCache(false)

	message, err := s.messages.get(
		*new(SelectFilter).WithExtID(id).WithUserID(userID),
		*new(SelectOptions).IncludeRecipients().IncludeDevice().IncludeStates().IncludeContent(),
	)
	if err != nil {
		if errors.Is(err, ErrMessageNotFound) {
			if cacheErr := s.cache.Set(context.Background(), userID, id, nil); cacheErr != nil {
				s.logger.Warn("failed to cache message", zap.String("id", id), zap.Error(cacheErr))
			}
		}

		return nil, err
	}

	if reErr := s.rehydrateContent(ctx, &message); reErr != nil {
		return nil, reErr
	}

	state, err = message.toStateDomain()
	if err != nil {
		return nil, err
	}

	if cacheErr := s.cache.Set(context.Background(), userID, id, state); cacheErr != nil {
		s.logger.Warn("failed to cache message", zap.String("id", id), zap.Error(cacheErr))
	}

	return state, nil
}

// CancelMessage transitions a pending message to Cancelling state.
// Returns an error if the message is not in Pending state.
func (s *Service) CancelMessage(ctx context.Context, userID string, id string) (*MessageState, error) {
	message, err := s.messages.get(
		*new(SelectFilter).WithExtID(id).WithUserID(userID),
		*new(SelectOptions).IncludeDevice().IncludeStates(),
	)
	if err != nil {
		return nil, err
	}

	if cancelErr := s.messages.CancelMessage(userID, id); cancelErr != nil {
		return nil, cancelErr
	}

	if cacheErr := s.cache.Delete(context.Background(), userID, id); cacheErr != nil {
		s.logger.Warn("failed to invalidate message cache", zap.String("id", id), zap.Error(cacheErr))
	}

	// Notify device about cancellation
	go func(userID, deviceID, messageID string) {
		if ntfErr := s.eventsSvc.Notify(userID, &deviceID, events.NewMessageCancelledEvent(messageID)); ntfErr != nil {
			s.logger.Error(
				"failed to notify device about cancellation",
				zap.Error(ntfErr),
				zap.String("user_id", userID),
				zap.String("device_id", deviceID),
			)
		}
	}(userID, message.DeviceID, id)

	return s.GetState(ctx, userID, id)
}

func (s *Service) Enqueue(
	ctx context.Context,
	device devices.Device,
	message MessageInput,
	opts EnqueueOptions,
) (*MessageState, error) {
	// Trigger async queue stats refresh for this device
	if err := s.limiter.Refresh(ctx, device.ID); err != nil {
		s.logger.Error("failed to refresh queue stats", zap.String("device_id", device.ID), zap.Error(err))
	}

	if err := s.limiter.Check(ctx, device.ID); err != nil {
		return nil, err
	}

	msg, err := s.prepareMessage(ctx, device, message, opts)
	if err != nil {
		return nil, err
	}

	if insErr := s.messages.Insert(msg); insErr != nil {
		return nil, insErr
	}

	// The row may reference blob-store payloads; the response and the cache
	// must carry the posted wire strings, not the refs.
	if reErr := s.rehydrateContent(ctx, msg); reErr != nil {
		return nil, reErr
	}

	state, err := msg.toStateDomain()
	if err != nil {
		return nil, err
	}

	if cacheErr := s.cache.Set(
		context.Background(),
		device.UserID,
		msg.ExtID,
		state,
	); cacheErr != nil {
		s.logger.Warn("failed to cache message", zap.String("id", msg.ExtID), zap.Error(cacheErr))
	}
	s.metrics.IncTotal(string(msg.State))

	go func(userID, deviceID string) {
		if ntfErr := s.eventsSvc.Notify(userID, &deviceID, events.NewMessageEnqueuedEvent()); ntfErr != nil {
			s.logger.Error(
				"failed to notify device",
				zap.Error(ntfErr),
				zap.String("user_id", userID),
				zap.String("device_id", deviceID),
			)
		}
	}(device.UserID, device.ID)

	return state, nil
}

func (s *Service) prepareMessage(
	ctx context.Context,
	device devices.Device,
	message MessageInput,
	opts EnqueueOptions,
) (*messageModel, error) {
	var phone string
	var err error
	for i, v := range message.PhoneNumbers {
		if message.IsEncrypted || opts.SkipPhoneValidation {
			phone = v
		} else {
			if phone, err = cleanPhoneNumber(v); err != nil {
				return nil, fmt.Errorf("failed to use phone in row %d: %w", i+1, err)
			}
		}

		message.PhoneNumbers[i] = phone
	}

	seen := make(map[string]struct{}, len(message.PhoneNumbers))
	for _, phone := range message.PhoneNumbers {
		if _, ok := seen[phone]; ok {
			return nil, ValidationError("phone numbers must be unique")
		}
		seen[phone] = struct{}{}
	}

	validUntil := message.ValidUntil
	if message.TTL != nil && *message.TTL > 0 {
		//nolint:gosec // not a problem
		validUntil = new(
			time.Now().Add(time.Duration(*message.TTL) * time.Second),
		)
	}

	if message.ScheduleAt != nil && validUntil != nil && message.ScheduleAt.After(*validUntil) {
		return nil, ValidationError("scheduleAt must be less than or equal to validUntil")
	}

	msg := newMessageModel(
		device.UserID,
		message.ID,
		device.ID,
		message.PhoneNumbers,
		int8(message.Priority),
		message.SimNumber,
		validUntil,
		message.ScheduleAt,
		anys.OrDefault(message.WithDeliveryReport, true),
		message.IsEncrypted,
	)

	if setErr := s.setMessageContent(ctx, msg, message); setErr != nil {
		return nil, setErr
	}

	if msg.ExtID == "" {
		msg.ExtID = s.idgen()
	}

	return msg, nil
}

func (s *Service) setMessageContent(ctx context.Context, msg *messageModel, message MessageInput) error {
	switch {
	case message.TextContent != nil:
		if setErr := msg.SetTextContent(*message.TextContent); setErr != nil {
			return fmt.Errorf("failed to set text content: %w", setErr)
		}
	case message.DataContent != nil:
		if setErr := msg.SetDataContent(*message.DataContent); setErr != nil {
			return fmt.Errorf("failed to set data content: %w", setErr)
		}
	case message.MmsContent != nil:
		if setErr := s.setMultimediaContent(ctx, msg, *message.MmsContent); setErr != nil {
			return fmt.Errorf("failed to set mms content: %w", setErr)
		}
	default:
		return ErrNoContent
	}

	return nil
}

// setMultimediaContent stores the MMS content. Every attachment whose posted
// wire string is strictly above the inline threshold is written to the blob
// store first and the content keeps a reference; the rest stay inline and the
// content is marshalled from the wire alias exactly as before. Put runs
// before the row insert: a blob whose insert never lands is an accepted
// crash-orphan for the GC sweep.
func (s *Service) setMultimediaContent(ctx context.Context, msg *messageModel, content MultimediaContent) error {
	external := false
	for _, attachment := range content.Attachments {
		if int64(len(attachment.Data)) > s.config.InlineMaxBytes {
			external = true
			break
		}
	}
	if !external {
		return msg.SetMultimediaContent(content)
	}

	record := mmsContentRecord{
		Subject:     content.Subject,
		Text:        content.Text,
		Attachments: make([]mmsAttachmentRecord, len(content.Attachments)),
	}
	for i, attachment := range content.Attachments {
		record.Attachments[i] = mmsAttachmentRecord{
			ContentType: attachment.ContentType,
			Name:        attachment.Name,
			Data:        attachment.Data,
			StorageKey:  "",
		}
		if int64(len(attachment.Data)) <= s.config.InlineMaxBytes {
			continue
		}

		key, keyErr := newAttachmentKey(i)
		if keyErr != nil {
			return keyErr
		}
		if putErr := s.store.Put(ctx, key, []byte(attachment.Data)); putErr != nil {
			return fmt.Errorf("failed to store attachment blob: %w", putErr)
		}
		record.Attachments[i].Data = ""
		record.Attachments[i].StorageKey = key
	}

	return msg.setMultimediaRecord(record)
}

// rehydrateContent replaces blob references in the in-memory content with
// the stored payload, so every serving surface sees the exact posted wire
// string. A missing or unreadable blob aborts the read with ErrBlobMissing
// instead of serving truncated content; the database row keeps its refs.
func (s *Service) rehydrateContent(ctx context.Context, msg *messageModel) error {
	if msg.Type != MessageTypeMms || msg.Content == "" || msg.IsHashed {
		return nil
	}

	record, err := parseMmsRecord(msg.Content)
	if err != nil {
		return err
	}

	external := false
	for i := range record.Attachments {
		if record.Attachments[i].StorageKey == "" {
			continue
		}
		external = true

		data, readErr := s.readBlob(ctx, record.Attachments[i].StorageKey)
		if readErr != nil {
			return readErr
		}
		record.Attachments[i].Data = string(data)
	}
	if !external {
		return nil
	}

	contentJSON, err := json.Marshal(mmsRecordToMultimedia(record))
	if err != nil {
		return fmt.Errorf("failed to marshal rehydrated mms content: %w", err)
	}
	msg.Content = string(contentJSON)

	return nil
}

// readBlob loads one attachment payload from the blob store. A missing blob
// is logged as an error and surfaced as ErrBlobMissing; callers must fail
// the whole read rather than serve partial content.
func (s *Service) readBlob(ctx context.Context, key string) ([]byte, error) {
	reader, err := s.store.Open(ctx, key)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			s.logger.Error(
				"attachment blob missing",
				zap.String("storage_key", key),
				zap.Error(err),
			)
			return nil, fmt.Errorf("%w: %s", ErrBlobMissing, key)
		}
		return nil, fmt.Errorf("failed to open attachment blob: %w", err)
	}
	defer func() { _ = reader.Close() }()

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("failed to read attachment blob: %w", err)
	}

	return data, nil
}

/////////////////////////////////////////////////////////////////////////////

func (s *Service) recipientsStateToModel(input []smsgateway.RecipientState, hash bool) []messageRecipientModel {
	output := make([]messageRecipientModel, len(input))

	for i, v := range input {
		phoneNumber := v.PhoneNumber
		if len(phoneNumber) > 0 && phoneNumber[0] != '+' {
			// compatibility with Android app before 1.1.1
			phoneNumber = "+" + phoneNumber
		}

		if v.State == smsgateway.ProcessingStatePending {
			v.State = smsgateway.ProcessingStateProcessed
		}

		if hash {
			phoneNumber = fmt.Sprintf("%x", sha256.Sum256([]byte(phoneNumber)))[:16]
		}

		output[i] = newMessageRecipient(
			phoneNumber,
			ProcessingState(v.State),
			v.Error,
		)
	}

	return output
}

func cleanPhoneNumber(input string) (string, error) {
	phone, err := phonenumbers.Parse(input, "RU")
	if err != nil {
		return input, ValidationError(fmt.Sprintf("failed to parse phone number: %s", err.Error()))
	}

	if !phonenumbers.IsValidNumber(phone) {
		return input, ValidationError("invalid phone number")
	}

	phoneNumberType := phonenumbers.GetNumberType(phone)
	if phoneNumberType != phonenumbers.MOBILE && phoneNumberType != phonenumbers.FIXED_LINE_OR_MOBILE {
		return input, ValidationError("not mobile phone number")
	}

	return phonenumbers.Format(phone, phonenumbers.E164), nil
}

// newAttachmentKey builds the blob-store key for one outbound attachment
// part. The random component is server-generated, so the key never carries
// user input and does not need the database id, which lets Put run before
// the insert. The part index keeps the key stable per message instance and
// part.
func newAttachmentKey(part int) (string, error) {
	var random [blobKeyRandomBytes]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("failed to generate attachment key: %w", err)
	}

	return fmt.Sprintf("out/%s/%d", hex.EncodeToString(random[:]), part), nil
}
