package storage_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/android-sms-gateway/server/internal/storage"
)

func TestFSRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, newErr := storage.NewFS(t.TempDir())
	if newErr != nil {
		t.Fatalf("NewFS: %v", newErr)
	}

	key := storage.Key(42, 1)
	want := []byte("$rsa-oaep-aes-256-gcm$v=1$opaque-payload")
	if putErr := store.Put(ctx, key, want); putErr != nil {
		t.Fatalf("Put: %v", putErr)
	}

	got, openErr := readAll(t, store, key)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	if string(got) != string(want) {
		t.Fatalf("round-trip mismatch: got %q, want %q", got, want)
	}

	st, statErr := store.Stat(ctx, key)
	if statErr != nil {
		t.Fatalf("Stat: %v", statErr)
	}
	if st.Size != int64(len(want)) {
		t.Fatalf("Stat size = %d, want %d", st.Size, len(want))
	}
}

func TestFSOpenMissingReturnsErrNotFound(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, newErr := storage.NewFS(t.TempDir())
	if newErr != nil {
		t.Fatalf("NewFS: %v", newErr)
	}

	if _, err := store.Open(ctx, storage.Key(1, 1)); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Open missing: err = %v, want ErrNotFound", err)
	}

	if _, err := store.Stat(ctx, storage.Key(1, 1)); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat missing: err = %v, want ErrNotFound", err)
	}
}

func TestFSDeleteIdempotent(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, newErr := storage.NewFS(t.TempDir())
	if newErr != nil {
		t.Fatalf("NewFS: %v", newErr)
	}

	key := storage.Key(7, 3)
	if putErr := store.Put(ctx, key, []byte("blob")); putErr != nil {
		t.Fatalf("Put: %v", putErr)
	}
	if delErr := store.Delete(ctx, key); delErr != nil {
		t.Fatalf("Delete: %v", delErr)
	}
	if delErr := store.Delete(ctx, key); delErr != nil {
		t.Fatalf("Delete missing (second): err = %v, want nil", delErr)
	}
	if _, err := store.Open(ctx, key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Open after delete: err = %v, want ErrNotFound", err)
	}
}

func TestFSPutOverwrites(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, newErr := storage.NewFS(t.TempDir())
	if newErr != nil {
		t.Fatalf("NewFS: %v", newErr)
	}

	key := storage.Key(9, 9)
	if putErr := store.Put(ctx, key, []byte("v1")); putErr != nil {
		t.Fatalf("Put v1: %v", putErr)
	}
	if putErr := store.Put(ctx, key, []byte("v2-longer")); putErr != nil {
		t.Fatalf("Put v2: %v", putErr)
	}

	got, openErr := readAll(t, store, key)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	if string(got) != "v2-longer" {
		t.Fatalf("after overwrite got %q, want %q", got, "v2-longer")
	}
}

func TestFSRejectsTraversalKeys(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, newErr := storage.NewFS(t.TempDir())
	if newErr != nil {
		t.Fatalf("NewFS: %v", newErr)
	}

	badKeys := []string{
		"",
		"..",
		"../etc/passwd",
		"inbox/../../etc/passwd",
		"/etc/passwd",
		"inbox/./1",
		"inbox//1",
		"inbox\\1",
		"inbox/1/..",
		".",
	}
	for _, key := range badKeys {
		if err := store.Put(ctx, key, []byte("x")); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Put(%q): err = %v, want ErrInvalidKey", key, err)
		}
		if _, err := store.Open(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Open(%q): err = %v, want ErrInvalidKey", key, err)
		}
		if err := store.Delete(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Delete(%q): err = %v, want ErrInvalidKey", key, err)
		}
		if _, err := store.Stat(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Stat(%q): err = %v, want ErrInvalidKey", key, err)
		}
	}
}

func TestKeyIsPathSafe(t *testing.T) {
	t.Parallel()

	key := storage.Key(123456789, 42)
	if key != "inbox/123456789/42" {
		t.Fatalf("Key = %q, want inbox/123456789/42", key)
	}
	if err := storage.ValidateKey(key); err != nil {
		t.Fatalf("ValidateKey(%q): %v", key, err)
	}
}

func TestNewFSRequiresRoot(t *testing.T) {
	t.Parallel()

	if _, err := storage.NewFS(""); err == nil {
		t.Fatal("NewFS(\"\"): want error, got nil")
	}
}

// TestNewFSFileURL pins the file URL grammar: the path after file:// is
// taken verbatim, whether relative or absolute, and resolves to the same
// directory as a bare path.
func TestNewFSFileURL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "relative", raw: "file://./data/attachments", want: "./data/attachments"},
		{name: "absolute", raw: "file:///var/lib/attachments", want: "/var/lib/attachments"},
		{name: "no leading dot", raw: "file://data/attachments", want: "data/attachments"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store, err := storage.NewFS(tc.raw)
			if err != nil {
				t.Fatalf("NewFS(%q): %v", tc.raw, err)
			}
			want, absErr := filepath.Abs(tc.want)
			if absErr != nil {
				t.Fatalf("Abs(%q): %v", tc.want, absErr)
			}
			if got := store.Root(); got != want {
				t.Fatalf("NewFS(%q) root = %q, want %q", tc.raw, got, want)
			}
		})
	}
}

// TestNewFSFileRequiresRoot pins that a file URL without a directory after
// the prefix is rejected as a configuration error.
func TestNewFSFileRequiresRoot(t *testing.T) {
	t.Parallel()

	if _, err := storage.NewFS("file://"); !errors.Is(err, storage.ErrInvalidConfig) {
		t.Fatalf("NewFS(\"file://\"): err = %v, want ErrInvalidConfig", err)
	}
}

// TestFSCreatesRootOnFirstPut pins that construction never touches the disk:
// a nonexistent root must not fail NewFS, and the directory tree appears only
// on the first Put. Containers run the app as a non-root user that cannot
// create directories under the root-owned app directory, so an eager MkdirAll
// at startup crashes the whole process.
func TestFSCreatesRootOnFirstPut(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "nested", "attachments")

	store, newErr := storage.NewFS(root)
	if newErr != nil {
		t.Fatalf("NewFS on nonexistent root: %v", newErr)
	}
	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("root after NewFS: stat err = %v, want ErrNotExist (root must not be created eagerly)", err)
	}

	key := storage.Key(5, 2)
	want := []byte("lazy-blob")
	if putErr := store.Put(ctx, key, want); putErr != nil {
		t.Fatalf("Put: %v", putErr)
	}

	got, openErr := readAll(t, store, key)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	if string(got) != string(want) {
		t.Fatalf("round-trip mismatch: got %q, want %q", got, want)
	}
}

func readAll(t *testing.T, store storage.Store, key string) ([]byte, error) {
	t.Helper()

	rc, err := store.Open(context.Background(), key)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cerr := rc.Close(); cerr != nil {
			t.Errorf("Close: %v", cerr)
		}
	}()
	return io.ReadAll(rc)
}
