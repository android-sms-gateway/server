package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/android-sms-gateway/server/internal/config"
	"github.com/android-sms-gateway/server/internal/server"
	infraconfig "github.com/capcom6/go-infra-fx/config"
	"github.com/gofiber/fiber/v2"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

// TestHTTPBodyLimitDefault pins the default maximum accepted request body
// size to fiber's own default, so an unset value keeps today's 4 MB
// behavior exactly (A19i: zero behavior change until configured).
func TestHTTPBodyLimitDefault(t *testing.T) {
	t.Parallel()

	cfg := config.Default()

	if cfg.HTTP.BodyLimit != int64(fiber.DefaultBodyLimit) {
		t.Fatalf(
			"default body limit = %d, want %d (fiber.DefaultBodyLimit)",
			cfg.HTTP.BodyLimit,
			fiber.DefaultBodyLimit,
		)
	}
	if fiber.DefaultBodyLimit != 4194304 {
		t.Fatalf("fiber.DefaultBodyLimit = %d, want 4194304 (wave-1 ladder evidence)", fiber.DefaultBodyLimit)
	}
}

// TestHTTPBodyLimitFromEnv pins the env load of a custom byte value.
func TestHTTPBodyLimitFromEnv(t *testing.T) {
	t.Setenv("HTTP__BODY_LIMIT", "8388608")

	cfg := config.Default()
	if err := infraconfig.LoadConfig(&cfg); err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if cfg.HTTP.BodyLimit != 8388608 {
		t.Fatalf("body limit = %d, want 8388608", cfg.HTTP.BodyLimit)
	}
}

// TestHTTPBodyLimitFromYAML pins the yaml load of a custom byte value.
func TestHTTPBodyLimitFromYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte("http:\n  body_limit: 10485760\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("CONFIG_PATH", path)

	cfg := config.Default()
	if err := infraconfig.LoadConfig(&cfg); err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if cfg.HTTP.BodyLimit != 10485760 {
		t.Fatalf("body limit = %d, want 10485760", cfg.HTTP.BodyLimit)
	}
}

// TestModuleProvidesServerConfig pins the A20(ii) endorsed shape: the
// config module converts its private raw config into the consumer-owned
// server.Config at provide time as an inline struct literal - raw value
// pass-through, no constructor, no validation, no default logic here.
func TestModuleProvidesServerConfig(t *testing.T) {
	t.Parallel()

	var got server.Config

	app := fx.New(
		config.Module(),
		fx.Supply(zap.NewNop()),
		fx.Invoke(func(c server.Config) { got = c }),
	)
	if err := app.Err(); err != nil {
		t.Fatalf("config module must provide server.Config: %v", err)
	}

	if got.BodyLimit != int64(fiber.DefaultBodyLimit) {
		t.Fatalf(
			"mapped body limit = %d, want %d (load default passes through raw)",
			got.BodyLimit,
			int64(fiber.DefaultBodyLimit),
		)
	}
}

// TestModuleProvidesServerConfigFromEnv pins that a configured raw value
// reaches the consumer-owned server.Config byte-exact through the mapping.
func TestModuleProvidesServerConfigFromEnv(t *testing.T) {
	t.Setenv("HTTP__BODY_LIMIT", "8388608")

	var got server.Config

	app := fx.New(
		config.Module(),
		fx.Supply(zap.NewNop()),
		fx.Invoke(func(c server.Config) { got = c }),
	)
	if err := app.Err(); err != nil {
		t.Fatalf("config module must provide server.Config: %v", err)
	}

	if got.BodyLimit != 8388608 {
		t.Fatalf("mapped body limit = %d, want 8388608 (raw pass-through)", got.BodyLimit)
	}
}
