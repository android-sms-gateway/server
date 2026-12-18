package storage_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/minio/minio-go/v7"
	"github.com/stretchr/testify/require"
)

// TestParseS3URL pins the s3 URL shapes: the host is the bucket, the
// query carries the backend settings, and a minimal URL is accepted.
func TestParseS3URL(t *testing.T) {
	t.Parallel()

	t.Run("full", func(t *testing.T) {
		t.Parallel()

		got, err := storage.ParseS3URL(
			"s3://blobs?region=eu-central-1&endpoint=http%3A%2F%2Fminio%3A9000" +
				"&force_path_style=true&access_key_id=key-id&secret_access_key=secret",
		)
		require.NoError(t, err)
		require.Equal(t, "blobs", got.Bucket)
		require.Equal(t, "eu-central-1", got.Region)
		require.Equal(t, "http://minio:9000", got.Endpoint)
		require.True(t, got.ForcePathStyle)
	})

	t.Run("minimal", func(t *testing.T) {
		t.Parallel()

		got, err := storage.ParseS3URL("s3://blobs")
		require.NoError(t, err)
		require.Equal(t, "blobs", got.Bucket)
		require.Empty(t, got.Region)
		require.Empty(t, got.Endpoint)
		require.False(t, got.ForcePathStyle)
	})
}

// TestParseS3Rejects pins the s3 grammar errors: a URL without a bucket, a
// half-supplied credential and a non-boolean force_path_style all fail at
// parse time with the consumer error.
func TestParseS3Rejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "s3 without bucket", raw: "s3://?region=eu-central-1", wantErr: "bucket host"},
		{name: "s3 path only", raw: "s3:///blobs", wantErr: "bucket host"},
		{
			name:    "half credential",
			raw:     "s3://blobs?access_key_id=key-id",
			wantErr: "both access key id and secret",
		},
		{
			name:    "bad force_path_style",
			raw:     "s3://blobs?force_path_style=maybe",
			wantErr: "force_path_style must be a boolean",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := storage.ParseS3URL(tc.raw)
			require.ErrorIs(t, err, storage.ErrInvalidConfig)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// TestParseS3StaticCreds pins the credential choice: URL credential
// query parameters select the minio-go static provider, which returns
// exactly those values.
func TestParseS3StaticCreds(t *testing.T) {
	t.Parallel()

	got, err := storage.ParseS3URL(
		"s3://blobs?access_key_id=key-id&secret_access_key=secret",
	)
	require.NoError(t, err)
	require.NotNil(t, got.Creds)

	value, err := got.Creds.GetWithContext(nil)
	require.NoError(t, err)
	require.Equal(t, "key-id", value.AccessKeyID)
	require.Equal(t, "secret", value.SecretAccessKey)
}

// TestParseS3EnvCredsFallback pins that a URL without credential
// parameters falls back to the minio-go environment providers: values
// the library reads from its own env vars surface through Get, and this
// package performs no env reading of its own.
func TestParseS3EnvCredsFallback(t *testing.T) {
	got, err := storage.ParseS3URL("s3://blobs")
	require.NoError(t, err)
	require.NotNil(t, got.Creds)

	t.Setenv("AWS_ACCESS_KEY_ID", "env-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")

	value, err := got.Creds.GetWithContext(nil)
	require.NoError(t, err)
	require.Equal(t, "env-key-id", value.AccessKeyID)
	require.Equal(t, "env-secret", value.SecretAccessKey)
}

// TestParseS3ErrorOmitsSecret pins the redaction rule: a secret that
// travels inside a rejected URL never reaches the error text, whether the
// URL fails to parse or fails validation after parsing.
func TestParseS3ErrorOmitsSecret(t *testing.T) {
	t.Parallel()

	const secret = "SUPERSECRETVALUE"

	cases := []struct {
		name string
		raw  string
	}{
		// url.Parse echoes its input on failure (invalid path escape);
		// the parser must not, even though the secret rides along.
		{name: "malformed", raw: "s3://blobs/%zz?secret_access_key=" + secret},
		// Validation failures name the shape, never the query values.
		{name: "no bucket", raw: "s3://?access_key_id=AK&secret_access_key=" + secret},
		{name: "half credential", raw: "s3://blobs?secret_access_key=" + secret},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := storage.ParseS3URL(tc.raw)
			require.Error(t, err)
			require.NotContains(t, err.Error(), secret)
		})
	}
}

// TestNewS3Constructs pins the constructor contract behind NewStore's
// s3 dispatch: a grammatically valid URL yields a store without any
// network I/O - the endpoint refuses connections on purpose, so success
// proves the minio client is built lazily - and a grammar violation
// still fails at parse time.
func TestNewS3Constructs(t *testing.T) {
	t.Parallel()

	t.Run("valid url", func(t *testing.T) {
		t.Parallel()

		store, err := storage.NewS3(
			"s3://blobs?region=eu-central-1&endpoint=http%3A%2F%2F127.0.0.1%3A1",
		)
		require.NoError(t, err)
		require.NotNil(t, store)
	})

	t.Run("grammar rejected", func(t *testing.T) {
		t.Parallel()

		store, err := storage.NewS3("s3://?region=eu-central-1")
		require.ErrorIs(t, err, storage.ErrInvalidConfig)
		require.Nil(t, store)
	})
}

// TestBuildS3Options pins every branch of the pure URL -> client-options
// builder: the default AWS endpoint, TLS derivation from the endpoint
// scheme, region pass-through and the bucket-lookup selection.
func TestBuildS3Options(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		raw          string
		wantEndpoint string
		wantSecure   bool
		wantRegion   string
		wantLookup   minio.BucketLookupType
	}{
		{
			name:         "default endpoint",
			raw:          "s3://blobs",
			wantEndpoint: "s3.amazonaws.com",
			wantSecure:   true,
			wantLookup:   minio.BucketLookupAuto,
		},
		{
			name:         "http endpoint disables TLS",
			raw:          "s3://blobs?endpoint=http%3A%2F%2Fminio%3A9000",
			wantEndpoint: "http://minio:9000",
			wantSecure:   false,
			wantLookup:   minio.BucketLookupAuto,
		},
		{
			name:         "https endpoint keeps TLS",
			raw:          "s3://blobs?endpoint=https%3A%2F%2Fs3.example.com",
			wantEndpoint: "https://s3.example.com",
			wantSecure:   true,
			wantLookup:   minio.BucketLookupAuto,
		},
		{
			name:         "scheme-less endpoint defaults to TLS",
			raw:          "s3://blobs?endpoint=minio%3A9000",
			wantEndpoint: "minio:9000",
			wantSecure:   true,
			wantLookup:   minio.BucketLookupAuto,
		},
		{
			name:         "force_path_style selects path lookup",
			raw:          "s3://blobs?force_path_style=true&region=eu-central-1",
			wantEndpoint: "s3.amazonaws.com",
			wantSecure:   true,
			wantRegion:   "eu-central-1",
			wantLookup:   minio.BucketLookupPath,
		},
		{
			name:         "force_path_style false keeps auto lookup",
			raw:          "s3://blobs?force_path_style=false",
			wantEndpoint: "s3.amazonaws.com",
			wantSecure:   true,
			wantLookup:   minio.BucketLookupAuto,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, err := storage.BuildS3Options(tc.raw)
			require.NoError(t, err)
			require.Equal(t, tc.wantEndpoint, got.Endpoint)
			require.Equal(t, tc.wantSecure, got.Secure)
			require.Equal(t, tc.wantRegion, got.Region)
			require.Equal(t, tc.wantLookup, got.Lookup)
			require.NotNil(t, got.Creds)
		})
	}
}

// TestBuildS3OptionsStaticCreds pins that the builder carries a URL
// credential pair through untouched as the static provider.
func TestBuildS3OptionsStaticCreds(t *testing.T) {
	t.Parallel()

	got, err := storage.BuildS3Options(
		"s3://blobs?access_key_id=key-id&secret_access_key=secret",
	)
	require.NoError(t, err)

	value, err := got.Creds.GetWithContext(nil)
	require.NoError(t, err)
	require.Equal(t, "key-id", value.AccessKeyID)
	require.Equal(t, "secret", value.SecretAccessKey)
}

// TestBuildS3OptionsEnvCreds pins that an uncredentialled URL keeps the
// minio-go environment chain in the builder output. Like its parse-level
// twin it does not run in parallel: t.Setenv owns the process env.
func TestBuildS3OptionsEnvCreds(t *testing.T) {
	got, err := storage.BuildS3Options("s3://blobs")
	require.NoError(t, err)

	t.Setenv("AWS_ACCESS_KEY_ID", "env-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")

	value, err := got.Creds.GetWithContext(nil)
	require.NoError(t, err)
	require.Equal(t, "env-key-id", value.AccessKeyID)
	require.Equal(t, "env-secret", value.SecretAccessKey)
}

// TestMapS3Error pins the error-mapping contract against synthetic
// minio-go error values: a missing key becomes ErrNotFound so callers
// can [errors.Is] it, while a missing bucket and server faults stay plain
// errors (a missing bucket is a configuration fault and must surface as
// a 5xx, never as a clean 404).
func TestMapS3Error(t *testing.T) {
	t.Parallel()

	t.Run("missing key becomes ErrNotFound", func(t *testing.T) {
		t.Parallel()

		err := storage.MapS3Error(
			minio.ErrorResponse{StatusCode: http.StatusNotFound, Code: minio.NoSuchKey},
			"stat",
			"inbox/1/2",
		)
		require.ErrorIs(t, err, storage.ErrNotFound)
		require.ErrorContains(t, err, "inbox/1/2")
	})

	t.Run("missing bucket stays a plain error", func(t *testing.T) {
		t.Parallel()

		orig := minio.ErrorResponse{
			StatusCode: http.StatusNotFound,
			Code:       minio.NoSuchBucket,
		}
		err := storage.MapS3Error(orig, "stat", "inbox/1/2")
		require.NotErrorIs(t, err, storage.ErrNotFound)

		var got minio.ErrorResponse
		require.ErrorAs(t, err, &got)
		require.Equal(t, orig, got)
	})

	t.Run("server fault stays a plain error", func(t *testing.T) {
		t.Parallel()

		orig := minio.ErrorResponse{
			StatusCode: http.StatusInternalServerError,
			Code:       "InternalError",
		}
		err := storage.MapS3Error(orig, "put", "inbox/1/2")
		require.NotErrorIs(t, err, storage.ErrNotFound)

		var got minio.ErrorResponse
		require.ErrorAs(t, err, &got)
		require.Equal(t, orig, got)
	})

	t.Run("non-s3 error stays a plain error", func(t *testing.T) {
		t.Parallel()

		err := storage.MapS3Error(io.ErrUnexpectedEOF, "open", "inbox/1/2")
		require.NotErrorIs(t, err, storage.ErrNotFound)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})

	t.Run("nil stays nil", func(t *testing.T) {
		t.Parallel()

		require.NoError(t, storage.MapS3Error(nil, "stat", "inbox/1/2"))
	})
}

// TestS3StoreAgainstSyntheticServer pins the store contract end to end
// against a synthetic S3 endpoint: round-trip, synchronous ErrNotFound
// on Open, delete idempotency, key validation, and the missing-bucket
// classification. It also pins the empirical minio-go behaviour Open is
// built around: GetObject defers its HTTP round-trip to the first Read.
func TestS3StoreAgainstSyntheticServer(t *testing.T) {
	t.Parallel()

	t.Run("round trip", func(t *testing.T) {
		t.Parallel()

		fake := newFakeS3Server()
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)

		key := "inbox/1/1"
		data := []byte("$rsa-oaep-aes-256-gcm$v=1$payload")
		fake.seed(key, data)

		store, err := storage.NewS3(s3SyntheticURL(srv.URL, ""))
		require.NoError(t, err)

		ctx := context.Background()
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
		// S3 delete is idempotent: a second delete of a missing key is a no-op.
		require.NoError(t, store.Delete(ctx, key))
	})

	t.Run("open misses synchronously", func(t *testing.T) {
		t.Parallel()

		fake := newFakeS3Server()
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)

		store, err := storage.NewS3(s3SyntheticURL(srv.URL, ""))
		require.NoError(t, err)

		rc, err := store.Open(context.Background(), "inbox/404/1")
		require.ErrorIs(t, err, storage.ErrNotFound)
		require.Nil(t, rc)
	})

	t.Run("getobject is lazy, open hides it", func(t *testing.T) {
		t.Parallel()

		fake := newFakeS3Server()
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)

		raw := s3SyntheticURL(srv.URL, "")
		opts, err := storage.BuildS3Options(raw)
		require.NoError(t, err)
		client, err := minio.New(opts.Endpoint, &minio.Options{
			Creds:        opts.Creds,
			Secure:       opts.Secure,
			Region:       opts.Region,
			BucketLookup: opts.Lookup,
		})
		require.NoError(t, err)

		// Empirical pin: minio-go's GetObject performs no request up
		// front; NoSuchKey surfaces on the first Read instead.
		obj, getErr := client.GetObject(
			context.Background(), "t3-blobs", "inbox/404/9", minio.GetObjectOptions{},
		)
		require.NoError(t, getErr, "GetObject is lazy: no error before the first Read")
		_, readErr := obj.Read(make([]byte, 1))
		require.Error(t, readErr)

		var errResp minio.ErrorResponse
		require.ErrorAs(t, readErr, &errResp)
		require.Equal(t, minio.NoSuchKey, errResp.Code)

		// The store preserves the synchronous ErrNotFound contract by
		// stat-ing before handing the reader out.
		store, err := storage.NewS3(raw)
		require.NoError(t, err)
		rc, err := store.Open(context.Background(), "inbox/404/9")
		require.ErrorIs(t, err, storage.ErrNotFound)
		require.Nil(t, rc)
	})

	t.Run("missing bucket stays a plain error", func(t *testing.T) {
		t.Parallel()

		fake := newFakeS3Server()
		srv := httptest.NewServer(fake.handler())
		t.Cleanup(srv.Close)

		// No region: the client probes the bucket location first, which
		// is where a missing bucket surfaces as NoSuchBucket even before
		// any object request runs.
		raw := "s3://t3-absent?endpoint=" + url.QueryEscape(srv.URL) +
			"&force_path_style=true&access_key_id=test-key&secret_access_key=test-secret"
		store, err := storage.NewS3(raw)
		require.NoError(t, err)

		_, err = store.Stat(context.Background(), "inbox/1/1")
		require.Error(t, err)
		require.NotErrorIs(t, err, storage.ErrNotFound)

		var errResp minio.ErrorResponse
		require.ErrorAs(t, err, &errResp)
		require.Equal(t, minio.NoSuchBucket, errResp.Code)
	})

	t.Run("invalid key rejected before any request", func(t *testing.T) {
		t.Parallel()

		store, err := storage.NewS3("s3://t3-blobs?region=eu-central-1")
		require.NoError(t, err)

		ctx := context.Background()
		require.ErrorIs(t, store.Put(ctx, "../escape", []byte("x")), storage.ErrInvalidKey)
		_, err = store.Open(ctx, "")
		require.ErrorIs(t, err, storage.ErrInvalidKey)
		_, err = store.Stat(ctx, "inbox//1")
		require.ErrorIs(t, err, storage.ErrInvalidKey)
		require.ErrorIs(t, store.Delete(ctx, "/abs"), storage.ErrInvalidKey)
	})
}

// s3SyntheticURL builds a region-pinned, path-style s3 URL pointing at
// the synthetic endpoint.
func s3SyntheticURL(endpoint, extraQuery string) string {
	return "s3://t3-blobs?region=eu-central-1&endpoint=" + url.QueryEscape(endpoint) +
		"&force_path_style=true&access_key_id=test-key&secret_access_key=test-secret" + extraQuery
}

// fakeS3Server is a synthetic path-style S3 endpoint: one in-memory
// object map, a HEAD/GET/DELETE surface, and a bucket-location probe
// that always reports the bucket missing.
type fakeS3Server struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func newFakeS3Server() *fakeS3Server {
	return &fakeS3Server{objects: map[string][]byte{}}
}

func (f *fakeS3Server) seed(key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.objects[key] = data
}

func (f *fakeS3Server) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Bucket location probe: reached only when the client has no
		// region configured; the bucket never exists here.
		if r.URL.Query().Has("location") {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w,
				"<Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist.</Message></Error>",
			)
			return
		}

		// Path-style addressing: /<bucket>/<key>.
		bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if bucket == "" || key == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		f.mu.Lock()
		data, ok := f.objects[key]
		f.mu.Unlock()

		switch r.Method {
		case http.MethodHead:
			if !ok {
				// HEAD has no body; minio-go falls back to NoSuchKey
				// for a 404 with a non-empty object name.
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.Header().Set("ETag", `"fake-etag"`)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			if !ok {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w,
					"<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>",
				)
				return
			}
			w.Header().Set("Last-Modified", time.Now().UTC().Format(http.TimeFormat))
			w.Header().Set("ETag", `"fake-etag"`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodDelete:
			delete(f.objects, key)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}
}
