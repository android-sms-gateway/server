package inbox

import (
	"io"
	"time"

	"gorm.io/gorm"
)

// MessageType represents the type of inbox message.
type MessageType string

const (
	MessageTypeSMS           MessageType = "SMS"
	MessageTypeDataSMS       MessageType = "DATA_SMS"
	MessageTypeMMS           MessageType = "MMS"
	MessageTypeMmsDownloaded MessageType = "MMS_DOWNLOADED"
)

type MessageBody struct {
	ExtID       string
	Type        MessageType
	Sender      string
	Recipient   *string
	SimNumber   *uint8
	Content     string
	IsEncrypted bool
	CreatedAt   time.Time
}

// pendingPut is an attachment payload waiting to be written to the blob
// store after its message row committed.
type pendingPut struct {
	msgIndex int
	partID   int64
	data     []byte
}

// MessageInput holds the data needed to create an inbox message.
type MessageInput struct {
	MessageBody

	Attachments []AttachmentInput
}

// AttachmentBase holds the fields shared by the attachment input and the
// stored attachment read-path type. Size is deliberately absent: no type on
// the write path carries a size, so the server measures it only where the
// bytes exist (model mapping for inline rows, blob link for external rows).
// StorageKey is deliberately absent too: the key embeds the DB-generated
// message id, so a valid key cannot exist before insert; the read path
// carries it as a direct field of Attachment.
type AttachmentBase struct {
	PartID      int64
	ContentType string
	Name        string
}

// AttachmentInput holds the data needed to create an inbox attachment.
// Data holds the inline payload; external rows have Data nil with the row's
// storage key set by the post-insert UPDATE. With no blob store configured,
// the service never splits a payload out - every row carries its bytes.
type AttachmentInput struct {
	AttachmentBase

	Data []byte
}

// Message represents a stored inbox message.
type Message struct {
	MessageBody

	ID          uint64
	DeviceID    string
	Attachments []Attachment
}

// Attachment represents a stored inbox attachment on the read path. Size is
// the server-measured byte length of the payload (NULL only while an
// external row is still unlinked from its blob). The payload never rides
// the struct: Service.GetAttachment always fills Reader (inline row bytes
// or the blob store) and frames it with StreamSize - the exact payload
// length for an inline row, -1 for an external row (the blob store is not
// Stat'ed, so the length stays unknown rather than framed). List responses
// carry metadata only, so Reader and StreamSize stay zero there.
type Attachment struct {
	AttachmentBase

	Size       *int64
	StorageKey *string
	Reader     io.ReadCloser
	StreamSize int64
	ID         uint64
}

// ListFilter defines filters for listing inbox messages.
type ListFilter struct {
	DeviceID  string
	Type      MessageType
	StartDate time.Time
	EndDate   time.Time
}

func (f ListFilter) apply(query *gorm.DB) *gorm.DB {
	if f.DeviceID != "" {
		query = query.Where("inbox.device_id = ?", f.DeviceID)
	}
	if f.Type != "" {
		query = query.Where("inbox.type = ?", f.Type)
	}
	if !f.StartDate.IsZero() {
		query = query.Where("inbox.received_at >= ?", f.StartDate)
	}
	if !f.EndDate.IsZero() {
		query = query.Where("inbox.received_at < ?", f.EndDate)
	}
	return query
}

// ListOptions defines pagination options for listing inbox messages.
type ListOptions struct {
	Limit  int
	Offset int

	// IncludeAttachments controls whether attachment metadata is loaded for the response.
	IncludeAttachments bool
}

func (o ListOptions) apply(query *gorm.DB) *gorm.DB {
	if o.Limit > 0 {
		query = query.Limit(o.Limit)
	}
	if o.Offset > 0 {
		query = query.Offset(o.Offset)
	}
	if o.IncludeAttachments {
		query = query.Preload("Attachments")
	}
	return query
}
