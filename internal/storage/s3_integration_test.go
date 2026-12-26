package storage_test

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/minio/minio-go/v7"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// TestS3Integration exercises the s3 driver against a live S3-compatible
// server (AWS, MinIO). It is gated on STORAGE_TEST_S3_URL and skips by
// default, so `make all` stays green without infrastructure. Example
// against a throwaway MinIO:
//
//	docker run -d --rm --name t3-minio -p 19000:9000 \
//	  -e MINIO_ROOT_USER=minioadmin -e MINIO_ROOT_PASSWORD=minioadmin \
//	  minio/minio server /data
//	STORAGE_TEST_S3_URL='s3://t3-blobs?region=eu-central-1&endpoint=http%3A%2F%2F127.0.0.1%3A19000&force_path_style=true&access_key_id=minioadmin&secret_access_key=minioadmin' \
//	  go test ./internal/storage/ -run TestS3Integration -v
//	docker stop t3-minio
func TestS3Integration(t *testing.T) {
	t.Parallel()

	raw := os.Getenv("STORAGE_TEST_S3_URL")
	if raw == "" {
		t.Skip("STORAGE_TEST_S3_URL not set; skipping s3 integration test")
	}

	store, client, bucket := newIntegrationS3(t, raw)
	ctx := context.Background()

	t.Run("round trip", func(t *testing.T) {
		t.Parallel()

		key := "inbox/90001/1"
		data := []byte("$rsa-oaep-aes-256-gcm$v=1$live-payload")

		require.NoError(t, store.Put(ctx, key, data))

		st, err := store.Stat(ctx, key)
		require.NoError(t, err)
		require.Equal(t, int64(len(data)), st.Size)

		rc, err := store.Open(ctx, key)
		require.NoError(t, err)
		got, readErr := io.ReadAll(rc)
		require.NoError(t, readErr)
		require.NoError(t, rc.Close())
		require.Equal(t, data, got)

		require.NoError(t, store.Delete(ctx, key))
		_, err = store.Stat(ctx, key)
		require.ErrorIs(t, err, storage.ErrNotFound)
		// S3 delete is idempotent: deleting a missing key is a no-op.
		require.NoError(t, store.Delete(ctx, key))
	})

	t.Run("overwrite is idempotent", func(t *testing.T) {
		t.Parallel()

		key := "inbox/90002/1"
		first := []byte("first-payload")
		second := []byte("second-payload-longer")

		require.NoError(t, store.Put(ctx, key, first))
		require.NoError(t, store.Put(ctx, key, second))

		rc, err := store.Open(ctx, key)
		require.NoError(t, err)
		got, readErr := io.ReadAll(rc)
		require.NoError(t, readErr)
		require.NoError(t, rc.Close())
		require.Equal(t, second, got)

		require.NoError(t, store.Delete(ctx, key))
	})

	t.Run("missing key is synchronous ErrNotFound", func(t *testing.T) {
		t.Parallel()

		rc, err := store.Open(ctx, "inbox/90003/1")
		require.ErrorIs(t, err, storage.ErrNotFound)
		require.Nil(t, rc)

		_, err = store.Stat(ctx, "inbox/90003/1")
		require.ErrorIs(t, err, storage.ErrNotFound)
	})

	t.Run("minio getobject is lazy", func(t *testing.T) {
		t.Parallel()

		// Empirical documentation of the library behaviour the driver
		// is built around: GetObject returns no error up front and
		// surfaces NoSuchKey only on the first Read.
		obj, getErr := client.GetObject(ctx, bucket, "inbox/90004/1", minio.GetObjectOptions{})
		require.NoError(t, getErr, "GetObject is lazy: no error before the first Read")
		_, readErr := obj.Read(make([]byte, 1))
		require.Error(t, readErr)

		var errResp minio.ErrorResponse
		require.ErrorAs(t, readErr, &errResp)
		require.Equal(t, minio.NoSuchKey, errResp.Code)
	})

	t.Run("missing bucket stays a plain error", func(t *testing.T) {
		t.Parallel()

		missingRaw := "s3://" + bucket + "-absent"
		if query := strings.Index(raw, "?"); query >= 0 {
			missingRaw += raw[query:]
		}
		absent, err := storage.NewS3(missingRaw)
		require.NoError(t, err)

		_, err = absent.Stat(ctx, "inbox/1/1")
		require.Error(t, err)
		require.NotErrorIs(t, err, storage.ErrNotFound)
		t.Logf("missing-bucket Stat classified as: %v", err)
	})

	t.Run("list streams put objects", func(t *testing.T) {
		t.Parallel()

		key := "inbox/90005/1"
		data := []byte("list-payload")
		require.NoError(t, store.Put(ctx, key, data))

		got := map[string]storage.ObjectInfo{}
		require.NoError(t, store.List(ctx, func(info storage.ObjectInfo) error {
			got[info.Key] = info
			return nil
		}))

		require.Contains(t, got, key)
		require.Equal(t, int64(len(data)), got[key].Size)
		require.False(t, got[key].ModTime.IsZero(), "s3 LastModified must be mapped to ModTime")

		require.NoError(t, store.Delete(ctx, key))
	})
}

// newIntegrationS3 builds the store under test from the gated URL,
// bootstrapping the bucket when the server does not have it yet, and
// returns the raw minio client plus the bucket name for the probes that
// need them.
func newIntegrationS3(t *testing.T, raw string) (storage.Store, *minio.Client, string) {
	t.Helper()

	parsed, err := storage.ParseS3URL(raw)
	require.NoError(t, err)

	opts, err := storage.BuildS3Options(raw)
	require.NoError(t, err)
	client, err := minio.New(opts.Endpoint, &minio.Options{
		Creds:        opts.Creds,
		Secure:       opts.Secure,
		Region:       opts.Region,
		BucketLookup: opts.Lookup,
	})
	require.NoError(t, err)

	ctx := context.Background()
	exists, err := client.BucketExists(ctx, parsed.Bucket)
	require.NoError(t, err)
	if !exists {
		require.NoError(t, client.MakeBucket(ctx, parsed.Bucket, minio.MakeBucketOptions{}))
	}

	store, err := storage.NewStore(
		storage.Config{URL: raw},
		storage.NewMetrics(prometheus.NewRegistry()),
	)
	require.NoError(t, err)
	return store, client, parsed.Bucket
}
