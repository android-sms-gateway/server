package messages

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/models"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/samber/lo"
	"gorm.io/gorm"
)

type ProcessingState string
type MessageType string

const (
	ProcessingStatePending    ProcessingState = "Pending"
	ProcessingStateCancelling ProcessingState = "Cancelling"
	ProcessingStateCancelled  ProcessingState = "Cancelled"
	ProcessingStateProcessed  ProcessingState = "Processed"
	ProcessingStateSent       ProcessingState = "Sent"
	ProcessingStateDelivered  ProcessingState = "Delivered"
	ProcessingStateFailed     ProcessingState = "Failed"

	MessageTypeText MessageType = "Text"
	MessageTypeData MessageType = "Data"
	MessageTypeMms  MessageType = "Mms"
)

// mmsContentRecord is the internal JSON shape of the content column for MMS
// rows. Legacy rows carry the inline payload in Data; rows written above the
// inline threshold carry StorageKey instead. It exists because
// MultimediaContent is an alias of the wire smsgateway.MmsMessage: refs must
// never be unmarshalled through that alias (unknown fields are dropped) nor
// marshalled through it (internal fields would leak into wire JSON).
type mmsContentRecord struct {
	Subject     *string               `json:"subject,omitempty"`
	Text        *string               `json:"text,omitempty"`
	Attachments []mmsAttachmentRecord `json:"attachments,omitempty"`
}

// mmsAttachmentRecord is one attachment of mmsContentRecord. Data holds the
// inline payload; StorageKey holds the blob-store reference of a payload
// moved out of the row. A ref row carries StorageKey with Data empty.
type mmsAttachmentRecord struct {
	ContentType string  `json:"contentType"`
	Name        *string `json:"name,omitempty"`
	Data        string  `json:"data,omitempty"`
	StorageKey  string  `json:"storageKey,omitempty"`
}

type messageModel struct {
	models.SoftDeletableModel

	ID                 uint64          `gorm:"primaryKey;type:BIGINT UNSIGNED;autoIncrement"`
	UserID             string          `gorm:"not null;type:varchar(32);index:idx_messages_user_created_at,priority:1"`
	DeviceID           string          `gorm:"not null;type:char(21);uniqueIndex:unq_messages_id_device,priority:2;index:idx_messages_device_state;index:idx_messages_device_created_at,priority:1"`
	ExtID              string          `gorm:"not null;type:varchar(36);uniqueIndex:unq_messages_id_device,priority:1"`
	Type               MessageType     `gorm:"not null;type:enum('Text','Data','Mms');default:Text"`
	Content            string          `gorm:"not null;type:mediumtext"`
	State              ProcessingState `gorm:"not null;type:enum('Pending','Cancelling','Cancelled','Processed','Sent','Delivered','Failed');default:Pending;index:idx_messages_device_state"`
	ValidUntil         *time.Time      `gorm:"type:datetime"`
	ScheduleAt         *time.Time      `gorm:"type:datetime"`
	SimNumber          *uint8          `gorm:"type:tinyint(1) unsigned"`
	WithDeliveryReport bool            `gorm:"not null;type:tinyint(1) unsigned"`
	Priority           int8            `gorm:"not null;type:tinyint;default:0"`

	IsHashed    bool `gorm:"not null;type:tinyint(1) unsigned;default:0"`
	IsEncrypted bool `gorm:"not null;type:tinyint(1) unsigned;default:0"`

	Device     devices.DeviceModel     `gorm:"foreignKey:DeviceID;constraint:OnDelete:CASCADE"`
	Recipients []messageRecipientModel `gorm:"foreignKey:MessageID;constraint:OnDelete:CASCADE"`
	States     []messageStateModel     `gorm:"foreignKey:MessageID;constraint:OnDelete:CASCADE"`
}

func newMessageModel(
	userID string,
	extID string,
	deviceID string,
	phoneNumbers []string,
	priority int8,
	simNumber *uint8,
	validUntil *time.Time,
	scheduleAt *time.Time,
	withDeliveryReport bool,
	isEncrypted bool,
) *messageModel {
	//nolint:exhaustruct_v5 // partial constructor
	return &messageModel{
		ExtID:    extID,
		UserID:   userID,
		DeviceID: deviceID,
		Recipients: lo.Map(phoneNumbers, func(item string, _ int) messageRecipientModel {
			return newMessageRecipient(item, ProcessingStatePending, nil)
		}),
		States: []messageStateModel{
			{
				State:     ProcessingStatePending,
				UpdatedAt: time.Now(),
			},
		},
		Priority:           priority,
		SimNumber:          simNumber,
		ValidUntil:         validUntil,
		ScheduleAt:         scheduleAt,
		WithDeliveryReport: withDeliveryReport,
		IsEncrypted:        isEncrypted,

		State: ProcessingStatePending,
	}
}

func (*messageModel) TableName() string {
	return "messages"
}

func (m *messageModel) SetTextContent(content TextContent) error {
	contentJSON, err := json.Marshal(content)
	if err != nil {
		return fmt.Errorf("failed to marshal: %w", err)
	}

	m.Type = MessageTypeText
	m.Content = string(contentJSON)

	return nil
}

func (m *messageModel) GetTextContent() (*TextContent, error) {
	if m.Type != MessageTypeText || m.Content == "" || m.IsHashed {
		return nil, nil //nolint:nilnil // special meaning
	}

	content := new(TextContent)

	err := json.Unmarshal([]byte(m.Content), content)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal text content: %w", err)
	}

	return content, nil
}

func (m *messageModel) SetDataContent(content DataContent) error {
	contentJSON, err := json.Marshal(content)
	if err != nil {
		return fmt.Errorf("failed to marshal: %w", err)
	}

	m.Type = MessageTypeData
	m.Content = string(contentJSON)

	return nil
}

func (m *messageModel) GetDataContent() (*DataContent, error) {
	if m.Type != MessageTypeData || m.Content == "" || m.IsHashed {
		return nil, nil //nolint:nilnil // special meaning
	}

	content := new(DataContent)

	err := json.Unmarshal([]byte(m.Content), content)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal data content: %w", err)
	}

	return content, nil
}

func (m *messageModel) SetMultimediaContent(content MultimediaContent) error {
	contentJSON, err := json.Marshal(content)
	if err != nil {
		return fmt.Errorf("failed to marshal: %w", err)
	}

	m.Type = MessageTypeMms
	m.Content = string(contentJSON)

	return nil
}

func (m *messageModel) GetMultimediaContent() (*MultimediaContent, error) {
	if m.Type != MessageTypeMms || m.Content == "" || m.IsHashed {
		return nil, nil //nolint:nilnil // special meaning
	}

	content := new(MultimediaContent)

	err := json.Unmarshal([]byte(m.Content), content)
	if err != nil {
		return nil, fmt.Errorf("failed to unmarshal mms content: %w", err)
	}

	return content, nil
}

func (m *messageModel) GetHashedContent() (*HashedMessageContent, error) {
	if !m.IsHashed || m.Content == "" {
		return nil, nil //nolint:nilnil // special meaning
	}

	return &smsgateway.HashedMessage{
		Hash: m.Content,
	}, nil
}

func (m *messageModel) toStateDomain() (*MessageState, error) {
	textContent, err := m.GetTextContent()
	if err != nil {
		return nil, fmt.Errorf("failed to decode text content: %w", err)
	}

	dataContent, err := m.GetDataContent()
	if err != nil {
		return nil, fmt.Errorf("failed to decode data content: %w", err)
	}

	mmsContent, err := m.GetMultimediaContent()
	if err != nil {
		return nil, fmt.Errorf("failed to decode mms content: %w", err)
	}

	hashedContent, err := m.GetHashedContent()
	if err != nil {
		return nil, fmt.Errorf("failed to decode hashed content: %w", err)
	}

	content := MessageStateContent{
		MessageContent: MessageContent{
			TextContent: textContent,
			DataContent: dataContent,
			MmsContent:  mmsContent,
		},
		HashedContent: hashedContent,
	}

	return &MessageState{
		MessageStateInput: MessageStateInput{
			ID:    m.ExtID,
			State: m.State,
			Recipients: lo.Map(
				m.Recipients,
				func(item messageRecipientModel, _ int) smsgateway.RecipientState {
					return item.toDomain()
				},
			),
			States: lo.Associate(
				m.States,
				func(item messageStateModel) (string, time.Time) { return string(item.State), item.UpdatedAt },
			),
		},
		MessageStateContent: content,

		DeviceID:    m.DeviceID,
		IsHashed:    m.IsHashed,
		IsEncrypted: m.IsEncrypted,

		ScheduleAt: m.ScheduleAt,
		CreatedAt:  m.CreatedAt,
	}, nil
}

// setMultimediaRecord writes the internal content record (inline payloads
// plus blob references) into the row instead of the wire alias.
func (m *messageModel) setMultimediaRecord(content mmsContentRecord) error {
	contentJSON, err := json.Marshal(content)
	if err != nil {
		return fmt.Errorf("failed to marshal: %w", err)
	}

	m.Type = MessageTypeMms
	m.Content = string(contentJSON)

	return nil
}

type messageRecipientModel struct {
	ID          uint64          `gorm:"primaryKey;type:BIGINT UNSIGNED;autoIncrement"`
	MessageID   uint64          `gorm:"uniqueIndex:unq_message_recipients_message_id_phone_number,priority:1;type:BIGINT UNSIGNED"`
	PhoneNumber string          `gorm:"uniqueIndex:unq_message_recipients_message_id_phone_number,priority:2;type:varchar(512)"`
	State       ProcessingState `gorm:"not null;type:enum('Pending','Cancelling','Cancelled','Processed','Sent','Delivered','Failed');default:Pending"`
	Error       *string         `gorm:"type:varchar(256)"`
}

func newMessageRecipient(phoneNumber string, state ProcessingState, err *string) messageRecipientModel {
	return messageRecipientModel{
		ID:          0,
		MessageID:   0,
		PhoneNumber: phoneNumber,
		State:       state,
		Error:       err,
	}
}

func (m *messageRecipientModel) TableName() string {
	return "message_recipients"
}

func (m *messageRecipientModel) toDomain() smsgateway.RecipientState {
	return smsgateway.RecipientState{
		PhoneNumber: m.PhoneNumber,
		State:       smsgateway.ProcessingState(m.State),
		Error:       m.Error,
	}
}

type messageStateModel struct {
	ID        uint64          `gorm:"primaryKey;type:BIGINT UNSIGNED;autoIncrement"`
	MessageID uint64          `gorm:"not null;type:BIGINT UNSIGNED;uniqueIndex:unq_message_states_message_id_state,priority:1"`
	State     ProcessingState `gorm:"not null;type:enum('Pending','Cancelling','Cancelled','Processed','Sent','Delivered','Failed');uniqueIndex:unq_message_states_message_id_state,priority:2"`
	UpdatedAt time.Time       `gorm:"<-:create;not null;autoupdatetime:false"`
}

func (m *messageStateModel) TableName() string {
	return "message_states"
}

func Migrate(db *gorm.DB) error {
	if err := db.AutoMigrate(new(messageModel), new(messageRecipientModel), new(messageStateModel)); err != nil {
		return fmt.Errorf("messages migration failed: %w", err)
	}
	return nil
}

// parseMmsRecord decodes the content column into the internal MMS record.
// Rows written before refs existed decode unchanged, which is the dual read
// path the storage split relies on.
func parseMmsRecord(content string) (mmsContentRecord, error) {
	record := new(mmsContentRecord)
	if err := json.Unmarshal([]byte(content), record); err != nil {
		return mmsContentRecord{}, fmt.Errorf("failed to unmarshal mms content: %w", err)
	}

	return *record, nil
}

// mmsRecordToMultimedia projects a record onto the wire alias. StorageKey is
// deliberately not part of the projection: refs never reach wire JSON, and
// the caller has already rehydrated every external payload into Data.
func mmsRecordToMultimedia(record mmsContentRecord) MultimediaContent {
	attachments := make([]smsgateway.MmsAttachment, len(record.Attachments))
	for i, attachment := range record.Attachments {
		attachments[i] = smsgateway.MmsAttachment{
			ContentType: attachment.ContentType,
			Name:        attachment.Name,
			Data:        attachment.Data,
		}
	}

	return MultimediaContent{
		Subject:     record.Subject,
		Text:        record.Text,
		Attachments: attachments,
	}
}
