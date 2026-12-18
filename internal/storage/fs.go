package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// FS is a Store backed by a directory tree. Blobs live under Root as files
// whose relative path equals the storage key (slash-separated).
type FS struct {
	root string
}

// NewFS creates an fs-backed Store from a blob-store URL. The file grammar
// is an optional case-insensitive file:// prefix followed by the directory
// path, taken verbatim whether relative or absolute; a bare path is
// accepted for direct construction. The root is resolved to an absolute
// path but not created: the directory tree appears lazily on the first
// Put, so construction never fails on a read-only or unwritable root.
func NewFS(rawURL string) (*FS, error) {
	const filePrefix = "file://"
	root := rawURL
	if len(rawURL) >= len(filePrefix) && strings.EqualFold(rawURL[:len(filePrefix)], filePrefix) {
		root = rawURL[len(filePrefix):]
		if root == "" {
			return nil, fmt.Errorf(
				"%w: file url requires a directory after %q",
				ErrInvalidConfig,
				filePrefix,
			)
		}
	}
	if root == "" {
		return nil, fmt.Errorf("%w: storage root is required", ErrInvalidKey)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve storage root: %w", err)
	}
	return &FS{root: abs}, nil
}

// Put stores data under key, creating parent directories as needed.
func (s *FS) Put(ctx context.Context, key string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("put canceled: %w", err)
	}
	full, err := s.resolve(key)
	if err != nil {
		return err
	}
	if mkdirErr := os.MkdirAll(filepath.Dir(full), 0o750); mkdirErr != nil {
		return fmt.Errorf("failed to create blob directory: %w", mkdirErr)
	}
	if writeErr := os.WriteFile(full, data, 0o600); writeErr != nil {
		return fmt.Errorf("failed to write blob: %w", writeErr)
	}
	return nil
}

// Open returns a reader over the blob at key.
func (s *FS) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("open canceled: %w", err)
	}
	full, err := s.resolve(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return nil, fmt.Errorf("failed to open blob: %w", err)
	}
	return f, nil
}

// Delete removes the blob at key. A missing key is a no-op.
func (s *FS) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("delete canceled: %w", err)
	}
	full, err := s.resolve(key)
	if err != nil {
		return err
	}
	if removeErr := os.Remove(full); removeErr != nil {
		if errors.Is(removeErr, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to delete blob: %w", removeErr)
	}
	return nil
}

// Stat returns the size of the blob at key.
func (s *FS) Stat(ctx context.Context, key string) (Stat, error) {
	if err := ctx.Err(); err != nil {
		return Stat{}, fmt.Errorf("stat canceled: %w", err)
	}
	full, err := s.resolve(key)
	if err != nil {
		return Stat{}, err
	}
	fi, err := os.Stat(full)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Stat{}, fmt.Errorf("%w: %s", ErrNotFound, key)
		}
		return Stat{}, fmt.Errorf("failed to stat blob: %w", err)
	}
	return Stat{Size: fi.Size()}, nil
}

// resolve validates key and maps it to an absolute path under the root,
// rejecting any key that would escape the storage directory.
func (s *FS) resolve(key string) (string, error) {
	if err := ValidateKey(key); err != nil {
		return "", err
	}
	full := filepath.Join(s.root, filepath.FromSlash(key))
	rel, err := filepath.Rel(s.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: escapes storage root", ErrInvalidKey)
	}
	return full, nil
}
