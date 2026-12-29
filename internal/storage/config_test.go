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

	require.Equal(t, "file", string(storage.DriverFS))
	require.Equal(t, "s3", string(storage.DriverS3))
}
