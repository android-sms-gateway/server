package inbox

import (
	"fmt"
	"time"

	"github.com/samber/lo"
	"gorm.io/gorm"
)

type messageModel struct {
	ID          uint64      `gorm:"primaryKey;type:BIGINT UNSIGNED;autoIncrement"`
	ExtID       string      `gorm:"not null;type:varchar(36);uniqueIndex:unq_inbox_ext_device,priority:1"`
	DeviceID    string      `gorm:"not null;type:char(21);uniqueIndex:unq_inbox_ext_device,priority:2;index:idx_inbox_device_created"`
	Type        MessageType `gorm:"not null;type:enum('SMS','DATA_SMS','MMS','MMS_DOWNLOADED')"`
	Sender      string      `gorm:"not null;type:varchar(512)"`
	Recipient   *string     `gorm:"type:varchar(512)"`
	SimNumber   *uint8      `gorm:"type:tinyint(1) unsigned"`
	Content     string      `gorm:"not null;type:text"`
	IsEncrypted bool        `gorm:"not null;type:tinyint(1) unsigned;default:1"`
	ReceivedAt  time.Time   `gorm:"not null;type:datetime"`
	UploadedAt  time.Time   `gorm:"->;not null;type:datetime;autocreatetime:false;default:CURRENT_TIMESTAMP(3)"`

	Attachments []attachmentModel `gorm:"foreignKey:MessageID;constraint:OnDelete:CASCADE"`
}

func newMessageModel(deviceID string, input MessageInput) *messageModel {
	return &messageModel{
		ID:          0,
		ExtID:       input.ExtID,
		DeviceID:    deviceID,
		Type:        input.Type,
		Sender:      input.Sender,
		Recipient:   input.Recipient,
		SimNumber:   input.SimNumber,
		Content:     input.Content,
		IsEncrypted: input.IsEncrypted,
		ReceivedAt:  input.CreatedAt,
		UploadedAt:  time.Now(),

		Attachments: lo.Map(
			input.Attachments,
			func(item AttachmentInput, _ int) attachmentModel { return newAttachmentModel(item) },
		),
	}
}

// newAttachmentModel maps an input to its row. Size is derived here, never
// carried: when the payload is present (inline row) it is the byte length
// of these bytes; when it is nil (external insert, or a future phase-1 row
// with no payload yet) the column stays NULL until the blob link records
// the length. StorageKey is never set here either: it stays nil (NULL at
// insert), and the key arrives only via the post-insert UPDATE.
func newAttachmentModel(input AttachmentInput) attachmentModel {
	var size *int64
	if input.Data != nil {
		sz := int64(len(input.Data))
		size = &sz
	}
	return attachmentModel{
		ID:          0,
		MessageID:   0,
		PartID:      input.PartID,
		ContentType: input.ContentType,
		Name:        input.Name,
		Size:        size,
		Data:        input.Data,
		StorageKey:  nil,
	}
}

func (*messageModel) TableName() string {
	return "inbox"
}

func (m *messageModel) toDomain() Message {
	return Message{
		MessageBody: MessageBody{
			ExtID:       m.ExtID,
			Type:        m.Type,
			Sender:      m.Sender,
			Recipient:   m.Recipient,
			SimNumber:   m.SimNumber,
			Content:     m.Content,
			IsEncrypted: m.IsEncrypted,
			CreatedAt:   m.ReceivedAt,
		},

		ID:       m.ID,
		DeviceID: m.DeviceID,
		Attachments: lo.Map(
			m.Attachments,
			func(item attachmentModel, _ int) Attachment { return item.toDomain() },
		),
	}
}

type attachmentModel struct {
	ID          uint64  `gorm:"primaryKey;type:BIGINT UNSIGNED;autoIncrement"`
	MessageID   uint64  `gorm:"not null;type:BIGINT UNSIGNED;uniqueIndex:unq_inbox_att_msg_part,priority:1"`
	PartID      int64   `gorm:"not null;type:BIGINT;uniqueIndex:unq_inbox_att_msg_part,priority:2"`
	ContentType string  `gorm:"not null;type:varchar(128)"`
	Name        string  `gorm:"not null;type:varchar(512)"`
	Size        *int64  `gorm:"type:BIGINT"`
	Data        []byte  `gorm:"type:LONGBLOB"`
	StorageKey  *string `gorm:"type:varchar(512)"`
}

func (*attachmentModel) TableName() string {
	return "inbox_attachments"
}

func (m *attachmentModel) toDomain() Attachment {
	return Attachment{
		AttachmentBase: AttachmentBase{
			PartID:      m.PartID,
			ContentType: m.ContentType,
			Name:        m.Name,
		},
		Size:       m.Size,
		StorageKey: m.StorageKey,
		Reader:     nil,
		StreamSize: 0,
		ID:         m.ID,
	}
}

func Migrate(db *gorm.DB) error {
	if err := db.AutoMigrate(new(messageModel), new(attachmentModel)); err != nil {
		return fmt.Errorf("inbox migration failed: %w", err)
	}
	return nil
}
