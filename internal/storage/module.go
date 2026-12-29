package storage

import (
	"fmt"
	"net/url"

	"go.uber.org/fx"
)

// NewStore builds the blob store the configuration selects, wrapped in the
// instrumented decorator every consumer is handed. An empty URL selects the
// disabled store: external storage is opt-in, so an instance upgraded
// without storage settings keeps every attachment inline in the database
// exactly as before. A present URL is checked once for its scheme - each
// backend constructor validates its own grammar - so an unusable backend
// fails fast instead of being silently replaced when the store is
// constructed.
func NewStore(cfg Config, m *Metrics) (Store, error) {
	if cfg.URL == "" {
		return newInstrumentedStore(disabledStore{}, m), nil
	}
	raw := cfg.URL

	u, err := url.Parse(raw)
	if err != nil {
		// url.Error embeds the raw URL; never surface it.
		return nil, fmt.Errorf("failed to create attachment store: %w: malformed url", ErrInvalidConfig)
	}

	var store Store
	switch Driver(u.Scheme) {
	case DriverFS:
		store, err = NewFS(raw)
	case DriverS3:
		store, err = newS3(raw)
	default:
		return nil, fmt.Errorf(
			"failed to create attachment store: %w: unknown scheme %q (want %q or %q)",
			ErrInvalidConfig,
			u.Scheme,
			DriverFS,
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
