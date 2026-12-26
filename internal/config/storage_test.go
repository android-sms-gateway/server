package config_test

import (
	"testing"

	"github.com/android-sms-gateway/server/internal/config"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/zap"
)

// storageConfigFromGraph builds the typed blob-store configuration the config
// module hands to the storage module, so a test can pin what the graph
// actually maps.
func storageConfigFromGraph(t *testing.T) (storage.Config, error) {
	t.Helper()

	var mapped storage.Config
	app := fx.New(
		config.Module(),
		fx.Supply(zap.NewNop()),
		fx.Invoke(func(cfg storage.Config) {
			mapped = cfg
		}),
		fx.NopLogger,
	)
	if err := app.Err(); err != nil {
		return storage.Config{}, err
	}
	return mapped, nil
}

// TestStorageConfigMapsURL pins that the blob-store section crosses into the
// typed storage config as the single URL, whichever backend it names.
func TestStorageConfigMapsURL(t *testing.T) {
	t.Setenv("STORAGE__URL", "s3://blobs?region=eu-central-1")

	got, err := storageConfigFromGraph(t)
	require.NoError(t, err)
	require.Equal(t, "s3://blobs?region=eu-central-1", got.URL)
}

// TestStorageConfigDefaultURL pins the default blob-store location: empty,
// so an instance upgraded without storage settings keeps every attachment
// inline in the database - external storage is opt-in.
func TestStorageConfigDefaultURL(t *testing.T) {
	t.Parallel()

	got, err := storageConfigFromGraph(t)
	require.NoError(t, err)
	require.Empty(t, got.URL)
	require.False(t, storage.Enabled(storage.NewDisabledStore(storage.NewMetrics(prometheus.NewRegistry()))))
}
