package config_test

import (
	"testing"

	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/android-sms-gateway/server/internal/worker/config"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

// TestStorageConfigMapsURL pins that the worker graph maps the blob-store
// location as the single URL - the worker runs retention against the same
// backend as the gateway, so it must be configured from the same setting.
func TestStorageConfigMapsURL(t *testing.T) {
	t.Setenv("STORAGE__URL", "s3://blobs?region=eu-central-1")

	var got storage.Config
	app := fx.New(
		config.Module(),
		fx.Invoke(func(cfg storage.Config) {
			got = cfg
		}),
		fx.NopLogger,
	)
	require.NoError(t, app.Err())

	require.Equal(t, "s3://blobs?region=eu-central-1", got.URL)
}

// TestStorageConfigDefaultURL pins the worker's default blob-store
// location: the same filesystem directory the gateway defaults to.
func TestStorageConfigDefaultURL(t *testing.T) {
	t.Parallel()

	var got storage.Config
	app := fx.New(
		config.Module(),
		fx.Invoke(func(cfg storage.Config) {
			got = cfg
		}),
		fx.NopLogger,
	)
	require.NoError(t, app.Err())

	require.Equal(t, "file://./data/attachments", got.URL)
}
