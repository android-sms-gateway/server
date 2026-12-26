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

// Put stores data under key, creating parent directories as needed. The
// payload is written to a temporary file in the same directory and renamed
// into place only once complete, so a concurrent reader or a failed
// overwrite never observes a truncated blob.
func (s *FS) Put(ctx context.Context, key string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("put canceled: %w", err)
	}
	full, err := s.resolve(key)
	if err != nil {
		return err
	}
	dir := filepath.Dir(full)
	if mkdirErr := os.MkdirAll(dir, 0o750); mkdirErr != nil {
		return fmt.Errorf("failed to create blob directory: %w", mkdirErr)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create blob temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, writeErr := tmp.Write(data); writeErr != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write blob: %w", writeErr)
	}
	if chmodErr := os.Chmod(tmpPath, 0o600); chmodErr != nil {
		_ = tmp.Close()
		return fmt.Errorf("failed to write blob: %w", chmodErr)
	}
	if closeErr := tmp.Close(); closeErr != nil {
		return fmt.Errorf("failed to write blob: %w", closeErr)
	}
	if renameErr := os.Rename(tmpPath, full); renameErr != nil {
		return fmt.Errorf("failed to write blob: %w", renameErr)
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

// List streams every regular file under the root to fn with its
// slash-separated key, mod time and size. A root that was never written to
// (the tree appears lazily on the first Put) lists as empty rather than an
// error, so a fresh install does not fail every sweep cycle. A failing fn
// aborts the walk and is returned as-is per the Store.List contract; only
// driver/infrastructure failures keep the wrap.
func (s *FS) List(ctx context.Context, fn func(ObjectInfo) error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("list canceled: %w", err)
	}
	if _, err := os.Stat(s.root); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to stat storage root: %w", err)
	}
	var fnErr error
	err := filepath.WalkDir(s.root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".tmp-") {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("list canceled: %w", ctxErr)
		}
		rel, relErr := filepath.Rel(s.root, path)
		if relErr != nil {
			return fmt.Errorf("failed to resolve blob path: %w", relErr)
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return fmt.Errorf("failed to stat blob: %w", infoErr)
		}
		fnErr = fn(ObjectInfo{
			Key:     filepath.ToSlash(rel),
			ModTime: info.ModTime(),
			Size:    info.Size(),
		})
		return fnErr
	})
	if err != nil {
		if fnErr != nil {
			return fnErr
		}
		return fmt.Errorf("failed to list blobs: %w", err)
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
