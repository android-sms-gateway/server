package inbox

import "errors"

var (
	ErrNotEncrypted = errors.New("inbox messages must be encrypted")
	ErrNotFound     = errors.New("inbox message not found")
	ErrEmptyBatch   = errors.New("batch must contain at least one message")
	// ErrBlobMissing indicates an attachment row exists but its payload is
	// neither inline nor retrievable from the blob store.
	ErrBlobMissing = errors.New("inbox attachment blob missing")
	// ErrAttachmentTooLarge indicates an attachment payload exceeds the
	// inline size limit while no blob store is configured to hold it.
	ErrAttachmentTooLarge = errors.New("inbox attachment exceeds the inline size limit")
)
