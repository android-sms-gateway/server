package storage

import (
	"fmt"
	"net/url"

	"go.uber.org/fx"
)

// NewStore builds the blob store the configuration selects, wrapped in the
// instrumented decorator every consumer is handed. It checks only that the
// URL is present and parses its scheme once - each backend constructor
// validates its own grammar - so an unusable backend fails fast instead of
// being silently replaced when the store is constructed.
func NewStore(cfg Config, m *Metrics) (Store, error) {
	raw := cfg.URL
	if raw == "" {
		return nil, fmt.Errorf("failed to create attachment store: %w: url is required", ErrInvalidConfig)
	}

	u, err := url.Parse(raw)
	if err != nil {
		// url.Error embeds the raw URL; never surface it.
		return nil, fmt.Errorf("failed to create attachment store: %w: malformed url", ErrInvalidConfig)
	}

	var store Store
	switch u.Scheme {
	case "file":
		store, err = NewFS(raw)
	case "s3":
		store, err = newS3(raw)
	default:
		return nil, fmt.Errorf(
			"failed to create attachment store: %w: unknown scheme %q (want %q or %q)",
			ErrInvalidConfig,
			u.Scheme,
			"file",
			DriverS3,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create attachment store: %w", err)
	}
	return newInstrumentedStore(store, m), nil
}

// Module returns the Fx module providing the instrumented blob store.
func Module() fx.Option {
	return fx.Module(
		"storage",
		fx.Provide(newMetrics, fx.Private),
		fx.Provide(NewStore),
	)
}
