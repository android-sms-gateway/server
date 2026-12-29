package config_test

import (
	"testing"

	"github.com/android-sms-gateway/server/internal/worker/config"
)

// TestDefaultStorageURL pins the blob store default: empty, so a worker
// upgraded without storage settings keeps every attachment inline in the
// database and the sweep has nothing to scan - external storage is opt-in.
func TestDefaultStorageURL(t *testing.T) {
	t.Parallel()

	if got := config.Default().Storage.URL; got != "" {
		t.Fatalf("Default().Storage.URL = %q, want empty (external storage opt-in)", got)
	}
}
