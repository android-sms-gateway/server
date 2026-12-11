package config_test

import (
	"testing"

	"github.com/android-sms-gateway/server/internal/worker/config"
)

// TestDefaultStorageURL pins the blob store default: the worker builds the
// same attachment store as the gateway, and the store rejects an
// unconfigured URL at construction, so the default has to be set here
// rather than inherited from a config file.
func TestDefaultStorageURL(t *testing.T) {
	t.Parallel()

	if got := config.Default().Storage.URL; got != "file://./data/attachments" {
		t.Fatalf("Default().Storage.URL = %q, want %q", got, "file://./data/attachments")
	}
}
