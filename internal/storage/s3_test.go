package storage_test

import (
	"testing"

	"github.com/android-sms-gateway/server/internal/storage"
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

// TestNewS3NotImplemented pins the constructor contract behind NewStore's
// s3 dispatch: grammar is validated first, then the stub reports the
// missing driver with a nil store until T3 lands the minio client.
func TestNewS3NotImplemented(t *testing.T) {
	t.Parallel()

	t.Run("valid url", func(t *testing.T) {
		t.Parallel()

		store, err := storage.NewS3("s3://blobs?region=eu-central-1")
		require.ErrorIs(t, err, storage.ErrUnsupportedDriver)
		require.Nil(t, store)
	})

	t.Run("grammar rejected", func(t *testing.T) {
		t.Parallel()

		store, err := storage.NewS3("s3://?region=eu-central-1")
		require.ErrorIs(t, err, storage.ErrInvalidConfig)
		require.Nil(t, store)
	})
}
