package config_test

import (
	"testing"

	"github.com/android-sms-gateway/server/internal/config"
	infraconfig "github.com/capcom6/go-infra-fx/config"
)

func TestLoadConfigAttachmentsDefaults(t *testing.T) {
	t.Parallel()

	cfg := config.Default()

	if cfg.Attachments.InlineMaxBytes != 1048576 {
		t.Fatalf("expected default inline_max_bytes 1048576, got %d", cfg.Attachments.InlineMaxBytes)
	}
	if cfg.Storage.URL != "file://./data/attachments" {
		t.Fatalf("expected default storage url file://./data/attachments, got %q", cfg.Storage.URL)
	}
}

func TestLoadConfigAttachmentsFromEnv(t *testing.T) {
	t.Setenv("ATTACHMENTS__INLINE_MAX_BYTES", "2048")
	t.Setenv("STORAGE__URL", "s3://blobs?region=eu-central-1")

	cfg := config.Default()
	if err := infraconfig.LoadConfig(&cfg); err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if cfg.Attachments.InlineMaxBytes != 2048 {
		t.Fatalf("inline_max_bytes = %d, want 2048", cfg.Attachments.InlineMaxBytes)
	}
	if cfg.Storage.URL != "s3://blobs?region=eu-central-1" {
		t.Fatalf("storage url = %q, want s3 url", cfg.Storage.URL)
	}
}
