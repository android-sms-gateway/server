package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/android-sms-gateway/server/internal/server"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers"
	"github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/android-sms-gateway/server/internal/sms-gateway/jwt"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/auth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/messages"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/settings"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/sse"
	"github.com/android-sms-gateway/server/internal/sms-gateway/otp"
	"github.com/android-sms-gateway/server/internal/sms-gateway/pubsub"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/capcom6/go-infra-fx/config"
	"github.com/capcom6/go-infra-fx/db"
	"github.com/capcom6/go-infra-fx/http"
	"github.com/go-core-fx/cachefx"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

//nolint:funlen // long function
func Module() fx.Option {
	return fx.Module(
		"appconfig",
		fx.Provide(
			func(log *zap.Logger) Config {
				defaultConfig := Default()

				if err := config.LoadConfig(&defaultConfig); err != nil {
					log.Error("Error loading config", zap.Error(err))
				}

				return defaultConfig
			},
			fx.Private,
		),
		fx.Provide(func(cfg Config) http.Config {
			const writeTimeout = 30 * time.Minute

			return http.Config{
				Listen:  cfg.HTTP.Listen,
				Proxies: cfg.HTTP.Proxies,

				WriteTimeout: writeTimeout, // SSE requires longer timeout
			}
		}),
		fx.Provide(func(cfg Config) server.Config {
			return server.Config{BodyLimit: cfg.HTTP.BodyLimit}
		}),
		fx.Provide(func(cfg Config) db.Config {
			return db.Config{
				Dialect:  db.DialectMySQL,
				Host:     cfg.Database.Host,
				Port:     cfg.Database.Port,
				User:     cfg.Database.User,
				Password: cfg.Database.Password,
				Database: cfg.Database.Database,
				Timezone: cfg.Database.Timezone,
				Debug:    cfg.Database.Debug,

				MaxOpenConns: cfg.Database.MaxOpenConns,
				MaxIdleConns: cfg.Database.MaxIdleConns,

				DSN:             "",
				ConnMaxIdleTime: 0,
				ConnMaxLifetime: 0,
			}
		}),
		fx.Provide(func(cfg Config) (push.Config, error) {
			var mode push.Mode
			switch cfg.Gateway.Mode {
			case GatewayModePublic:
				mode = push.ModeFCM
			case GatewayModePrivate:
				mode = push.ModeUpstream
			default:
				return push.Config{}, fmt.Errorf(
					"%w: gateway mode must be either 'public' or 'private', got %q",
					ErrInvalidConfig,
					cfg.Gateway.Mode,
				)
			}

			return push.Config{
				Mode: mode,
				ClientOptions: map[string]string{
					"credentials":       cfg.FCM.CredentialsJSON,
					"upstream_base_url": cfg.Gateway.UpstreamURL,
				},
				Debounce: time.Duration(cfg.FCM.DebounceSeconds) * time.Second,
				Timeout:  time.Duration(cfg.FCM.TimeoutSeconds) * time.Second,
			}, nil
		}),
		fx.Provide(func(cfg Config) auth.Config {
			return auth.Config{
				Mode:         auth.Mode(cfg.Gateway.Mode),
				PrivateToken: cfg.Gateway.PrivateToken,
			}
		}),
		fx.Provide(func(cfg Config) settings.Config {
			return settings.Config{
				PrivateMode: cfg.Gateway.Mode == GatewayModePrivate,
			}
		}),
		fx.Provide(func(cfg Config) handlers.Config {
			// Default and normalize API path/host
			if cfg.HTTP.API.Host == "" {
				cfg.HTTP.API.Path = "/api"
			}
			// Ensure leading slash and trim trailing slash (except root)
			if !strings.HasPrefix(cfg.HTTP.API.Path, "/") {
				cfg.HTTP.API.Path = "/" + cfg.HTTP.API.Path
			}
			if cfg.HTTP.API.Path != "/" && strings.HasSuffix(cfg.HTTP.API.Path, "/") {
				cfg.HTTP.API.Path = strings.TrimRight(cfg.HTTP.API.Path, "/")
			}
			// Guard against misconfigured scheme in host (accept "host[:port]" only)
			cfg.HTTP.API.Host = strings.TrimPrefix(strings.TrimPrefix(cfg.HTTP.API.Host, "https://"), "http://")

			return handlers.Config{
				PublicHost:      cfg.HTTP.API.Host,
				PublicPath:      cfg.HTTP.API.Path,
				UpstreamEnabled: cfg.Gateway.Mode == GatewayModePublic,
				OpenAPIEnabled:  cfg.HTTP.OpenAPI.Enabled,
			}
		}),
		fx.Provide(func(cfg Config) messages.Config {
			return messages.Config{
				CacheTTL:          time.Duration(cfg.Messages.CacheTTLSeconds) * time.Second,
				HashingInterval:   time.Duration(cfg.Messages.HashingIntervalSeconds) * time.Second,
				ListCountCacheTTL: time.Duration(cfg.Messages.ListCountCacheTTLSeconds) * time.Second,
				Queue: messages.QueueConfig{
					MaxPending:    int64(cfg.Messages.Queue.MaxPending),
					MaxPendingAge: cfg.Messages.Queue.MaxPendingAge.Duration(),
					MaxFailed:     cfg.Messages.Queue.MaxFailed,
					MaxFailedAge:  cfg.Messages.Queue.MaxFailedAge.Duration(),

					StatsRefreshInterval: cfg.Messages.Queue.StatsRefreshInterval.Duration(),
					StatsCacheTTL:        cfg.Messages.Queue.StatsCacheTTL.Duration(),
				},
			}
		}),
		fx.Provide(func(_ Config) devices.Config {
			return devices.Config{}
		}),
		fx.Provide(func(cfg Config) inbox.Config {
			// Unset (or non-positive) inline limit follows the HTTP body
			// limit, so raising that limit alone raises both the split
			// point and, with no blob store, the hard cap on attachments.
			// An explicit value always wins. The last fallback mirrors the
			// Default() body limit for an explicit zero body limit.
			inlineMaxBytes := cfg.Attachments.InlineMaxBytes
			if inlineMaxBytes <= 0 {
				inlineMaxBytes = cfg.HTTP.BodyLimit
			}
			if inlineMaxBytes <= 0 {
				inlineMaxBytes = 4194304 // equals fiber.DefaultBodyLimit, as in Default()
			}

			return inbox.Config{
				InlineMaxBytes: inlineMaxBytes,
			}
		}),
		fx.Provide(func(cfg Config) storage.Config {
			return storage.Config{URL: cfg.Storage.URL}
		}),
		fx.Provide(func(cfg Config) sse.Config {
			return sse.NewConfig(
				sse.WithKeepAlivePeriod(time.Duration(cfg.SSE.KeepAlivePeriodSeconds) * time.Second),
			)
		}),
		fx.Provide(func(cfg Config) cachefx.Config {
			return cachefx.Config{
				URL:           cfg.Cache.URL,
				SweepInterval: time.Duration(cfg.Cache.SweepInterval),
			}
		}),
		fx.Provide(func(cfg Config) pubsub.Config {
			return pubsub.Config{
				URL:        cfg.PubSub.URL,
				BufferSize: cfg.PubSub.BufferSize,
			}
		}),
		fx.Provide(func(cfg Config) jwt.Config {
			accessTTL := cfg.JWT.AccessTTL
			if cfg.JWT.TTL != 0 {
				accessTTL = cfg.JWT.TTL
			}

			return jwt.Config{
				Secret:     cfg.JWT.Secret,
				AccessTTL:  time.Duration(accessTTL),
				RefreshTTL: time.Duration(cfg.JWT.RefreshTTL),
				Issuer:     cfg.JWT.Issuer,
			}
		}),
		fx.Provide(func(cfg Config) otp.Config {
			return otp.Config{
				Enabled: cfg.OTP.Enabled,
				Length:  int(cfg.OTP.Length),
				TTL:     time.Duration(cfg.OTP.TTL) * time.Second,
				Retries: int(cfg.OTP.Retries),
			}
		}),
	)
}
