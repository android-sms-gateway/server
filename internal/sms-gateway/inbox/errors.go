package inbox

import "errors"

var (
	ErrNotEncrypted = errors.New("inbox messages must be encrypted")
	ErrNotFound     = errors.New("inbox message not found")
	ErrEmptyBatch   = errors.New("batch must contain at least one message")
	// ErrBlobMissing indicates an attachment row exists but its payload is
	// neither inline nor retrievable from the blob store.
	ErrBlobMissing = errors.New("inbox attachment blob missing")
)
