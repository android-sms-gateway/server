package storage

import (
	"fmt"

	"go.uber.org/fx"
)

// NewStore builds the blob store the configuration selects, wrapped in the
// instrumented decorator every consumer is handed. The URL is parsed and
// validated here - the earliest point that still lives in this package -
// so an unusable backend fails fast instead of being silently replaced
// when the store is constructed.
func NewStore(cfg Config, m *Metrics) (Store, error) {
	parsed, err := parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("failed to create attachment store: %w", err)
	}

	switch parsed.driver {
	case DriverFS:
		fsStore, fsErr := NewFS(parsed.root)
		if fsErr != nil {
			return nil, fmt.Errorf("failed to create attachment store: %w", fsErr)
		}
		return newInstrumentedStore(fsStore, m), nil
	case DriverS3:
		// parsed.s3 already holds the validated bucket, settings and
		// credential provider; the driver body lands in T3.
		return nil, fmt.Errorf(
			"%w: %q (only %q is implemented)",
			ErrUnsupportedDriver,
			DriverS3,
			DriverFS,
		)
	default:
		return nil, fmt.Errorf(
			"%w: %q (only %q is implemented)",
			ErrUnsupportedDriver,
			parsed.driver,
			DriverFS,
		)
	}
}

// Module returns the Fx module providing the instrumented blob store.
func Module() fx.Option {
	return fx.Module(
		"storage",
		fx.Provide(newMetrics, fx.Private),
		fx.Provide(NewStore),
	)
}
