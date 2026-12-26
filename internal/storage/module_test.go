package storage_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/prometheus/client_golang/prometheus"
)

// TestNewStoreWithFSDriver pins that the filesystem backend is selected
// only when it is asked for, and that the store it returns actually
// round-trips.
func TestNewStoreWithFSDriver(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store, err := storage.NewStore(storage.Config{
		URL: "file://" + t.TempDir(),
	}, storage.NewMetrics(prometheus.NewRegistry()))
	if err != nil {
		t.Fatalf("NewStore(file): %v", err)
	}

	key := storage.Key(11, 2)
	want := []byte("$rsa-oaep-aes-256-gcm$v=1$payload")
	if putErr := store.Put(ctx, key, want); putErr != nil {
		t.Fatalf("Put: %v", putErr)
	}

	rc, openErr := store.Open(ctx, key)
	if openErr != nil {
		t.Fatalf("Open: %v", openErr)
	}
	defer func() {
		if cerr := rc.Close(); cerr != nil {
			t.Errorf("Close: %v", cerr)
		}
	}()
	got, readErr := io.ReadAll(rc)
	if readErr != nil {
		t.Fatalf("ReadAll: %v", readErr)
	}
	if string(got) != string(want) {
		t.Fatalf("round-trip mismatch: got %q, want %q", got, want)
	}
}

// TestNewStoreS3ConstructsWithoutNetwork pins that a valid s3 URL is
// accepted at construction with no network I/O: the configured endpoint
// refuses connections, so a successful construction proves the minio
// client is built lazily. Silently falling back to the filesystem store
// would write production data to an unconfigured directory, and a
// constructor that touched storage would break the lazy-root design.
func TestNewStoreS3ConstructsWithoutNetwork(t *testing.T) {
	t.Parallel()

	store, err := storage.NewStore(storage.Config{
		URL: "s3://blobs?region=eu-central-1&endpoint=http%3A%2F%2F127.0.0.1%3A1&force_path_style=true",
	}, storage.NewMetrics(prometheus.NewRegistry()))
	if err != nil {
		t.Fatalf("NewStore(s3): %v", err)
	}
	if store == nil {
		t.Fatal("NewStore(s3): store = nil, want non-nil")
	}
	if !storage.Enabled(store) {
		t.Fatal("NewStore(s3): store is disabled, want enabled")
	}
}

// TestNewStoreEmptyURLDisablesStorage pins the backward-compatibility
// contract: an instance upgraded without storage settings selects the
// disabled store - no backend, no error - so every attachment stays inline
// in the database exactly as before external storage existed.
func TestNewStoreEmptyURLDisablesStorage(t *testing.T) {
	t.Parallel()

	store, err := storage.NewStore(storage.Config{URL: ""}, storage.NewMetrics(prometheus.NewRegistry()))
	if err != nil {
		t.Fatalf("NewStore(empty): %v", err)
	}
	if storage.Enabled(store) {
		t.Fatal("NewStore(empty): store is enabled, want disabled")
	}
	putErr := store.Put(context.Background(), storage.Key(1, 1), []byte("x"))
	if !errors.Is(putErr, storage.ErrDisabled) {
		t.Fatalf("Put on disabled store: err = %v, want ErrDisabled", putErr)
	}
}

// TestNewStoreRejectsInvalidURL pins that an unusable blob-store URL -
// unknown scheme, missing scheme, malformed escape, s3 without a bucket -
// fails at construction with the consumer error instead of guessing a
// backend. (An empty URL is not invalid: it selects the disabled store.)
func TestNewStoreRejectsInvalidURL(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		url  string
	}{
		{name: "unknown scheme", url: "gcs://blobs"},
		{name: "minio scheme", url: "minio://blobs"},
		{name: "no scheme", url: "./data/attachments"},
		{name: "malformed", url: "s3://blobs/%zz"},
		{name: "s3 without bucket", url: "s3://?region=eu-central-1"},
		{name: "empty file root", url: "file://"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store, err := storage.NewStore(storage.Config{
				URL: tc.url,
			}, storage.NewMetrics(prometheus.NewRegistry()))
			if !errors.Is(err, storage.ErrInvalidConfig) {
				t.Fatalf("NewStore(%q): err = %v, want ErrInvalidConfig", tc.url, err)
			}
			if store != nil {
				t.Fatalf("NewStore(%q): store = %v, want nil", tc.url, store)
			}
		})
	}
}

// TestNewStoreFSRequiresRoot pins that the filesystem backend still
// validates its own settings when it is the selected driver: a file URL
// without a directory is rejected.
func TestNewStoreFSRequiresRoot(t *testing.T) {
	t.Parallel()

	if _, err := storage.NewStore(
		storage.Config{URL: "file://"},
		storage.NewMetrics(prometheus.NewRegistry()),
	); err == nil {
		t.Fatal("NewStore(file://): want error, got nil")
	}
}

// TestNewStoreErrorOmitsSecret pins the redaction rule on the consumer
// path: a rejected s3 URL carrying a known secret never leaks it through
// the construction error, whether the dispatch peek fails to parse the URL
// or the s3 grammar rejects it afterwards.
func TestNewStoreErrorOmitsSecret(t *testing.T) {
	t.Parallel()

	const secret = "SUPERSECRETVALUE"

	cases := []struct {
		name string
		url  string
	}{
		// The dispatch peek parses the URL first; url.Error echoes input.
		{name: "malformed", url: "s3://blobs/%zz?secret_access_key=" + secret},
		// The s3 grammar rejects the shape, never the query values.
		{name: "no bucket", url: "s3://?access_key_id=AK&secret_access_key=" + secret},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := storage.NewStore(
				storage.Config{URL: tc.url},
				storage.NewMetrics(prometheus.NewRegistry()),
			)
			if !errors.Is(err, storage.ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Fatalf("error text leaks the secret: %v", err)
			}
		})
	}
}
