package storage_test

import (
	"testing"

	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/stretchr/testify/require"
)

// TestDriverValues pins the wire values of the typed driver enum: they are
// the scheme names operators write in the blob-store URL.
func TestDriverValues(t *testing.T) {
	t.Parallel()

	require.Equal(t, "fs", string(storage.DriverFS))
	require.Equal(t, "s3", string(storage.DriverS3))
}

// TestParseConfigFile pins the filesystem URL shapes: the path after
// file:// is taken verbatim, whether it is relative or absolute.
func TestParseConfigFile(t *testing.T) {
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

			got, err := storage.ParseConfigURL(tc.raw)
			require.NoError(t, err)
			require.Equal(t, storage.DriverFS, got.Driver)
			require.Equal(t, tc.want, got.Root)
		})
	}
}

// TestParseConfigS3 pins the s3 URL shapes: the host is the bucket, the
// query carries the backend settings, and a minimal URL is accepted.
func TestParseConfigS3(t *testing.T) {
	t.Parallel()

	t.Run("full", func(t *testing.T) {
		t.Parallel()

		got, err := storage.ParseConfigURL(
			"s3://blobs?region=eu-central-1&endpoint=http%3A%2F%2Fminio%3A9000" +
				"&force_path_style=true&access_key_id=key-id&secret_access_key=secret",
		)
		require.NoError(t, err)
		require.Equal(t, storage.DriverS3, got.Driver)
		require.Equal(t, "blobs", got.Bucket)
		require.Equal(t, "eu-central-1", got.Region)
		require.Equal(t, "http://minio:9000", got.Endpoint)
		require.True(t, got.ForcePathStyle)
	})

	t.Run("minimal", func(t *testing.T) {
		t.Parallel()

		got, err := storage.ParseConfigURL("s3://blobs")
		require.NoError(t, err)
		require.Equal(t, storage.DriverS3, got.Driver)
		require.Equal(t, "blobs", got.Bucket)
		require.Empty(t, got.Region)
		require.Empty(t, got.Endpoint)
		require.False(t, got.ForcePathStyle)
	})
}

// TestParseConfigRejects pins the consumer errors: an empty URL, an
// unknown scheme, an s3 URL without a bucket, a half-supplied credential
// and a non-boolean force_path_style all fail at parse time.
func TestParseConfigRejects(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		raw     string
		wantErr string
	}{
		{name: "empty", raw: "", wantErr: "url is required"},
		{name: "unknown scheme", raw: "gcs://blobs", wantErr: "unknown scheme"},
		{name: "minio scheme", raw: "minio://blobs", wantErr: "unknown scheme"},
		{name: "no scheme", raw: "./data/attachments", wantErr: "unknown scheme"},
		{name: "empty file root", raw: "file://", wantErr: "requires a directory"},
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

			_, err := storage.ParseConfigURL(tc.raw)
			require.ErrorIs(t, err, storage.ErrInvalidConfig)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// TestParseConfigStaticCreds pins the credential choice: URL credential
// query parameters select the minio-go static provider, which returns
// exactly those values.
func TestParseConfigStaticCreds(t *testing.T) {
	t.Parallel()

	got, err := storage.ParseConfigURL(
		"s3://blobs?access_key_id=key-id&secret_access_key=secret",
	)
	require.NoError(t, err)
	require.NotNil(t, got.Creds)

	value, err := got.Creds.GetWithContext(nil)
	require.NoError(t, err)
	require.Equal(t, "key-id", value.AccessKeyID)
	require.Equal(t, "secret", value.SecretAccessKey)
}

// TestParseConfigEnvCredsFallback pins that a URL without credential
// parameters falls back to the minio-go environment providers: values
// the library reads from its own env vars surface through Get, and this
// package performs no env reading of its own.
func TestParseConfigEnvCredsFallback(t *testing.T) {
	got, err := storage.ParseConfigURL("s3://blobs")
	require.NoError(t, err)
	require.NotNil(t, got.Creds)

	t.Setenv("AWS_ACCESS_KEY_ID", "env-key-id")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")

	value, err := got.Creds.GetWithContext(nil)
	require.NoError(t, err)
	require.Equal(t, "env-key-id", value.AccessKeyID)
	require.Equal(t, "env-secret", value.SecretAccessKey)
}

// TestParseConfigErrorOmitsSecret pins the redaction rule: a secret that
// travels inside a rejected URL never reaches the error text, whether the
// URL fails to parse or fails validation after parsing.
func TestParseConfigErrorOmitsSecret(t *testing.T) {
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

			_, err := storage.ParseConfigURL(tc.raw)
			require.Error(t, err)
			require.NotContains(t, err.Error(), secret)
		})
	}
}
