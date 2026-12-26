package storage_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/stretchr/testify/require"
)

// TestFSListStreamsBlobs pins the fs List contract: every regular file under
// the root is streamed once with its slash-separated key, mod time and size;
// directories are not reported.
func TestFSListStreamsBlobs(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	store, err := storage.NewFS(root)
	require.NoError(t, err)

	keyA := storage.Key(1, 1)
	keyB := storage.Key(2, 3)
	require.NoError(t, store.Put(ctx, keyA, []byte("aaa")))
	require.NoError(t, store.Put(ctx, keyB, []byte("bbbbb")))

	// A stray directory must not appear as a blob.
	require.NoError(t, os.MkdirAll(filepath.Join(root, "inbox", "9"), 0o750))

	got := map[string]storage.ObjectInfo{}
	require.NoError(t, store.List(ctx, func(info storage.ObjectInfo) error {
		got[info.Key] = info
		return nil
	}))

	require.Len(t, got, 2)
	require.Contains(t, got, keyA)
	require.Contains(t, got, keyB)
	require.Equal(t, int64(3), got[keyA].Size)
	require.Equal(t, int64(5), got[keyB].Size)
	require.False(t, got[keyA].ModTime.IsZero(), "ModTime must come from the file info")
}

// TestFSPutLeavesNoTempFiles pins that the temp+rename write completes
// cleanly: once Put returns, the directory holds exactly the blob and no
// leftover temp file a later sweep would mistake for a blob.
func TestFSPutLeavesNoTempFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	store, err := storage.NewFS(root)
	require.NoError(t, err)

	key := storage.Key(7, 1)
	require.NoError(t, store.Put(ctx, key, []byte("v1")))
	require.NoError(t, store.Put(ctx, key, []byte("v2-longer")))

	entries, err := os.ReadDir(filepath.Join(root, "inbox", "7"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "1", entries[0].Name())

	listed := 0
	require.NoError(t, store.List(ctx, func(storage.ObjectInfo) error {
		listed++
		return nil
	}))
	require.Equal(t, 1, listed)
}

// TestFSListMissingRootIsEmpty pins that a store which never saw a Put has
// nothing to list: the root appears lazily, so a missing root is an empty
// listing, not an error loop every sweep interval.
func TestFSListMissingRootIsEmpty(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := storage.NewFS(filepath.Join(t.TempDir(), "absent"))
	require.NoError(t, err)

	calls := 0
	require.NoError(t, store.List(ctx, func(storage.ObjectInfo) error {
		calls++
		return nil
	}))
	require.Zero(t, calls)
}

// TestFSListCallbackErrorAborts pins that a failing callback stops the walk
// and surfaces the error to the caller - the sweep relies on this to abort
// a cycle on the first delete failure.
func TestFSListCallbackErrorAborts(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := storage.NewFS(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, store.Put(ctx, storage.Key(1, 1), []byte("a")))
	require.NoError(t, store.Put(ctx, storage.Key(2, 1), []byte("b")))

	wantErr := errors.New("stop walk")
	calls := 0
	listErr := store.List(ctx, func(storage.ObjectInfo) error {
		calls++
		return wantErr
	})
	require.ErrorIs(t, listErr, wantErr)
	require.EqualError(t, listErr, wantErr.Error(), "fn error must be returned as-is, not wrapped")
	require.Equal(t, 1, calls, "walk must stop at the first callback error")
}

// TestFSListReportsModTimeForAging pins that List surfaces the on-disk mod
// time the sweep compares against the grace cutoff - the fixture ages a file
// into the past so the sweep test can pin deletion of aged orphans.
func TestFSListReportsModTimeForAging(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	store, err := storage.NewFS(root)
	require.NoError(t, err)

	key := storage.Key(3, 1)
	require.NoError(t, store.Put(ctx, key, []byte("aged")))

	past := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	full := filepath.Join(root, filepath.FromSlash(key))
	require.NoError(t, os.Chtimes(full, past, past))

	var info storage.ObjectInfo
	require.NoError(t, store.List(ctx, func(i storage.ObjectInfo) error {
		info = i
		return nil
	}))
	require.Equal(t, key, info.Key)
	require.WithinDuration(t, past, info.ModTime, 2*time.Second)
}

// TestFSListSkipsTempFiles pins that in-flight Put temp files are never
// reported as blobs: FS.Put creates .tmp-* files in the same directories
// List walks, and a rename landing mid-walk must not fail or pollute the
// listing (the sweep would otherwise abort the whole cycle). An aged temp
// file is skipped too - temp files are not blobs at any age.
func TestFSListSkipsTempFiles(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := t.TempDir()
	store, err := storage.NewFS(root)
	require.NoError(t, err)

	key := storage.Key(5, 1)
	require.NoError(t, store.Put(ctx, key, []byte("blob")))

	dir := filepath.Join(root, "inbox", "5")
	freshTmp := filepath.Join(dir, ".tmp-fresh")
	require.NoError(t, os.WriteFile(freshTmp, []byte("partial"), 0o600))
	agedTmp := filepath.Join(dir, ".tmp-aged")
	require.NoError(t, os.WriteFile(agedTmp, []byte("partial"), 0o600))
	past := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	require.NoError(t, os.Chtimes(agedTmp, past, past))

	got := []string{}
	require.NoError(t, store.List(ctx, func(info storage.ObjectInfo) error {
		got = append(got, info.Key)
		return nil
	}))
	require.Equal(t, []string{key}, got)
}
