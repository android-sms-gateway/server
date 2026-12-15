package storage

import (
	"fmt"
	"net/url"
	"strings"

	"go.uber.org/fx"
)

// NewStore builds the blob store the configuration selects, wrapped in the
// instrumented decorator every consumer is handed. It checks only that the
// URL is present and peeks at its scheme - each backend constructor parses
// and validates its own grammar - so an unusable backend fails fast instead
// of being silently replaced when the store is constructed.
func NewStore(cfg Config, m *Metrics) (Store, error) {
	raw := cfg.URL
	if raw == "" {
		return nil, fmt.Errorf("failed to create attachment store: %w: url is required", ErrInvalidConfig)
	}

	const filePrefix = "file://"
	if len(raw) >= len(filePrefix) && strings.EqualFold(raw[:len(filePrefix)], filePrefix) {
		fsStore, err := NewFS(raw)
		if err != nil {
			return nil, fmt.Errorf("failed to create attachment store: %w", err)
		}
		return newInstrumentedStore(fsStore, m), nil
	}

	u, err := url.Parse(raw)
	if err != nil {
		// url.Error embeds the raw URL; never surface it.
		return nil, fmt.Errorf("failed to create attachment store: %w: malformed url", ErrInvalidConfig)
	}
	if !strings.EqualFold(u.Scheme, string(DriverS3)) {
		return nil, fmt.Errorf(
			"failed to create attachment store: %w: unknown scheme %q (want %q or %q)",
			ErrInvalidConfig,
			u.Scheme,
			"file",
			DriverS3,
		)
	}

	// The s3 constructor validates the URL grammar first, then reports the
	// missing driver until T3 lands the minio client.
	if s3Err := newS3(raw); s3Err != nil {
		return nil, fmt.Errorf("failed to create attachment store: %w", s3Err)
	}
	// Unreachable until T3: the stub always reports the missing driver, so
	// a forgotten update fails closed instead of serving an unconfigured
	// backend. T3 returns the minio-backed store from newS3 and wraps it
	// here exactly like the fs backend above.
	return nil, fmt.Errorf(
		"%w: %q (only %q is implemented)",
		ErrUnsupportedDriver,
		DriverS3,
		DriverFS,
	)
}

// Module returns the Fx module providing the instrumented blob store.
func Module() fx.Option {
	return fx.Module(
		"storage",
		fx.Provide(newMetrics, fx.Private),
		fx.Provide(NewStore),
	)
}
