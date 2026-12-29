package config_test

import (
	"testing"

	"github.com/android-sms-gateway/server/internal/config"
	"github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	infraconfig "github.com/capcom6/go-infra-fx/config"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

// inboxConfigFromGraph builds the typed inbox configuration the config
// module hands to the inbox service, so a test can pin what the graph
// actually maps.
func inboxConfigFromGraph(t *testing.T) inbox.Config {
	t.Helper()

	var mapped inbox.Config
	app := fx.New(
		config.Module(),
		fx.Supply(zap.NewNop()),
		fx.Invoke(func(cfg inbox.Config) {
			mapped = cfg
		}),
		fx.NopLogger,
	)
	if err := app.Err(); err != nil {
		t.Fatalf("config module: %v", err)
	}
	return mapped
}

func TestLoadConfigAttachmentsDefaults(t *testing.T) {
	t.Parallel()

	cfg := config.Default()

	if cfg.Attachments.InlineMaxBytes != 0 {
		t.Fatalf("expected unset default inline_max_bytes 0, got %d", cfg.Attachments.InlineMaxBytes)
	}
	if cfg.Storage.URL != "" {
		t.Fatalf("expected empty default storage url (external storage opt-in), got %q", cfg.Storage.URL)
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

// TestInboxConfigInlineMaxDefaultsToBodyLimit pins the hybrid resolution: an
// unset inline limit follows the HTTP body limit, which defaults to fiber's
// own 4194304 - so an upgraded instance caps inline attachments exactly
// where its request body was already capped.
func TestInboxConfigInlineMaxDefaultsToBodyLimit(t *testing.T) {
	t.Parallel()

	if got := inboxConfigFromGraph(t).InlineMaxBytes; got != 4194304 {
		t.Fatalf("mapped inline_max_bytes = %d, want 4194304", got)
	}
}

// TestInboxConfigInlineMaxFollowsRaisedBodyLimit pins that raising only the
// body limit raises the resolved inline limit with it.
func TestInboxConfigInlineMaxFollowsRaisedBodyLimit(t *testing.T) {
	t.Setenv("HTTP__BODY_LIMIT", "8388608")

	if got := inboxConfigFromGraph(t).InlineMaxBytes; got != 8388608 {
		t.Fatalf("mapped inline_max_bytes = %d, want 8388608", got)
	}
}

// TestInboxConfigExplicitInlineMaxWins pins that an explicit inline limit
// is never overridden by a different body limit.
func TestInboxConfigExplicitInlineMaxWins(t *testing.T) {
	t.Setenv("ATTACHMENTS__INLINE_MAX_BYTES", "2048")
	t.Setenv("HTTP__BODY_LIMIT", "8388608")

	if got := inboxConfigFromGraph(t).InlineMaxBytes; got != 2048 {
		t.Fatalf("mapped inline_max_bytes = %d, want 2048", got)
	}
}

// TestInboxConfigExplicitZeroInlineMaxFollowsBodyLimit pins that an explicit
// zero counts as unset.
func TestInboxConfigExplicitZeroInlineMaxFollowsBodyLimit(t *testing.T) {
	t.Setenv("ATTACHMENTS__INLINE_MAX_BYTES", "0")
	t.Setenv("HTTP__BODY_LIMIT", "8388608")

	if got := inboxConfigFromGraph(t).InlineMaxBytes; got != 8388608 {
		t.Fatalf("mapped inline_max_bytes = %d, want 8388608", got)
	}
}

// TestInboxConfigBodyLimitZeroFallsBackToFiberDefault pins the last
// fallback: a zero body limit (explicitly configured over Default()) still
// resolves the inline limit to fiber's default.
func TestInboxConfigBodyLimitZeroFallsBackToFiberDefault(t *testing.T) {
	t.Setenv("HTTP__BODY_LIMIT", "0")

	if got := inboxConfigFromGraph(t).InlineMaxBytes; got != 4194304 {
		t.Fatalf("mapped inline_max_bytes = %d, want 4194304", got)
	}
}
