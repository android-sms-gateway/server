package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
)

var (
	// ErrNotFound is returned when a blob does not exist under the given key.
	ErrNotFound = errors.New("attachment blob not found")
	// ErrInvalidKey is returned when a key is empty or not path-safe.
	ErrInvalidKey = errors.New("invalid storage key")
)

// Prefix is the key namespace every inbox attachment blob lives under
// (keys are inbox/{message_id}/{part_id}). The orphan sweep only considers
// keys with this prefix; anything else in the store is foreign and is
// never touched.
const Prefix = "inbox/"

// Stat describes a stored blob.
type Stat struct {
	Size int64
}

// ObjectInfo is one entry from a streaming Store.List: the slash-separated
// key, the backend's modification time (used by the orphan sweep's grace
// cutoff) and the blob size.
type ObjectInfo struct {
	Key     string
	ModTime time.Time
	Size    int64
}

// Store persists opaque attachment blobs under server-generated, path-safe keys.
// Bytes written with Put are returned unchanged by Open. The threshold split
// (inline vs external) is the caller's rule; Store does not know about sizes
// beyond reporting them in Stat.
type Store interface {
	// Put stores data under key, replacing any existing blob (idempotent overwrite).
	Put(ctx context.Context, key string, data []byte) error
	// Open returns a reader over the blob; ErrNotFound if the key is missing.
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	// Delete removes the blob; deleting a missing key is a no-op (idempotent).
	Delete(ctx context.Context, key string) error
	// Stat returns the blob size; ErrNotFound if the key is missing.
	Stat(ctx context.Context, key string) (Stat, error)
	// List streams every blob to fn in unspecified order. A failing fn
	// aborts the walk and is returned as-is; a partial listing is a valid
	// outcome (callers must treat unlisted keys as untouched).
	List(ctx context.Context, fn func(ObjectInfo) error) error
}

// ValidateKey reports whether key is non-empty and path-safe for use as a
// storage path segment chain: no absolute paths, no ".." or "." segments,
// no backslashes, no NUL, and no redundant separators.
func ValidateKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: empty", ErrInvalidKey)
	}
	if strings.ContainsRune(key, 0) || strings.Contains(key, "\\") {
		return fmt.Errorf("%w: contains illegal character", ErrInvalidKey)
	}
	if strings.HasPrefix(key, "/") || path.IsAbs(key) {
		return fmt.Errorf("%w: absolute path", ErrInvalidKey)
	}
	if path.Clean(key) != key || key == "." {
		return fmt.Errorf("%w: not in clean form", ErrInvalidKey)
	}
	for part := range strings.SplitSeq(key, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("%w: contains illegal segment", ErrInvalidKey)
		}
	}
	return nil
}

// Key builds the storage key for an inbox attachment part. The message id is
// database-generated, so callers must insert the row before Put and update
// storage_key after (see plan contract T2). User input never enters the key.
func Key(messageID uint64, partID int64) string {
	return fmt.Sprintf("%s%d/%d", Prefix, messageID, partID)
}
