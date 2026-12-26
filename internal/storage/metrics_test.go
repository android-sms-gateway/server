package storage_test

import (
	"context"
	"errors"
	"testing"

	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

const (
	metricPuts     = "sms_storage_puts_total"
	metricGets     = "sms_storage_gets_total"
	metricDeletes  = "sms_storage_deletes_total"
	metricBytes    = "sms_storage_bytes_total"
	metricOpErrors = "sms_storage_op_errors_total"
)

// TestInstrumentedStoreCountsOperations pins that the store handed out by
// NewStore is the decorated one: successful puts/gets/deletes and the written
// byte count move, a failed open counts as an operation error, and Stat keeps
// out of the op counters while still counting its own failures.
func TestInstrumentedStoreCountsOperations(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	reg := prometheus.NewRegistry()
	store, err := storage.NewStore(
		storage.Config{URL: "file://" + t.TempDir()},
		storage.NewMetrics(reg),
	)
	require.NoError(t, err)

	payload := []byte("$rsa-oaep-aes-256-gcm$v=1$payload")
	key := storage.Key(5, 1)

	require.NoError(t, store.Put(ctx, key, payload))
	require.InDelta(t, 1.0, counterValue(t, reg, metricPuts), 0)
	require.InDelta(t, float64(len(payload)), counterValue(t, reg, metricBytes), 0)
	require.InDelta(t, 0.0, counterValue(t, reg, metricOpErrors), 0)

	reader, openErr := store.Open(ctx, key)
	require.NoError(t, openErr)
	require.NoError(t, reader.Close())
	require.InDelta(t, 1.0, counterValue(t, reg, metricGets), 0)

	_, statErr := store.Stat(ctx, key)
	require.NoError(t, statErr)
	require.InDelta(t, 1.0, counterValue(t, reg, metricPuts), 0, "Stat must not touch the put counter")
	require.InDelta(t, 1.0, counterValue(t, reg, metricGets), 0, "Stat must not touch the get counter")

	require.NoError(t, store.Delete(ctx, key))
	require.InDelta(t, 1.0, counterValue(t, reg, metricDeletes), 0)
	require.InDelta(t, 0.0, counterValue(t, reg, metricOpErrors), 0)

	// A missing blob fails the open and is recorded as a failed operation,
	// without inflating the successful-get counter.
	_, missingErr := store.Open(ctx, storage.Key(6, 1))
	require.ErrorIs(t, missingErr, storage.ErrNotFound)
	require.InDelta(t, 1.0, counterValue(t, reg, metricOpErrors), 0)
	require.InDelta(t, 1.0, counterValue(t, reg, metricGets), 0)

	// Stat on a missing blob fails too, and that failure counts as well.
	_, statMissingErr := store.Stat(ctx, storage.Key(6, 1))
	require.ErrorIs(t, statMissingErr, storage.ErrNotFound)
	require.InDelta(t, 2.0, counterValue(t, reg, metricOpErrors), 0)
}

// TestInstrumentedStoreListReturnsFnErrorAsIs pins the Store.List contract
// through the decorator: a failing fn error is the CALLER's error and must
// surface unwrapped (no "failed to list blobs" prefix), so the sweep's own
// wrap chain stays the only context on it. Infrastructure failures from the
// driver keep the decorator wrap.
func TestInstrumentedStoreListReturnsFnErrorAsIs(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	reg := prometheus.NewRegistry()
	store, err := storage.NewStore(
		storage.Config{URL: "file://" + t.TempDir()},
		storage.NewMetrics(reg),
	)
	require.NoError(t, err)
	require.NoError(t, store.Put(ctx, storage.Key(5, 1), []byte("blob")))

	want := errors.New("caller abort")
	listErr := store.List(ctx, func(storage.ObjectInfo) error {
		return want
	})
	require.ErrorIs(t, listErr, want)
	require.EqualError(t, listErr, want.Error(), "fn error must be returned as-is, not wrapped")
}

// TestInstrumentedStoreListCountsBackendError pins that a driver-side List
// failure moves the op-error counter, while a caller callback error does not:
// the sweep's own error path is not a storage operation failure.
func TestInstrumentedStoreListCountsBackendError(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	reg := prometheus.NewRegistry()
	store, err := storage.NewStore(
		storage.Config{URL: "file://" + t.TempDir()},
		storage.NewMetrics(reg),
	)
	require.NoError(t, err)

	listErr := store.List(ctx, func(storage.ObjectInfo) error { return nil })
	require.Error(t, listErr)
	require.InDelta(t, 1.0, counterValue(t, reg, metricOpErrors), 0)
}

// TestStorageMetricsRegisteredWithHelpAndNoLabels pins the promlinter
// contract: every generic counter carries a Help string and, until named
// stores exist, no label at all - one time series per counter.
func TestStorageMetricsRegisteredWithHelpAndNoLabels(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	_ = storage.NewMetrics(reg)

	families, err := reg.Gather()
	require.NoError(t, err)

	for _, name := range []string{
		metricPuts,
		metricGets,
		metricDeletes,
		metricBytes,
		metricOpErrors,
	} {
		help := ""
		series := 0
		labels := 0
		for _, family := range families {
			if family.GetName() != name {
				continue
			}
			help = family.GetHelp()
			series = len(family.GetMetric())
			if series > 0 {
				labels = len(family.GetMetric()[0].GetLabel())
			}
		}
		require.NotZero(t, series, "metric %q must be registered", name)
		require.NotEmpty(t, help, "metric %q must carry a Help string", name)
		require.Equal(t, 1, series, "metric %q must be registered exactly once", name)
		require.Zero(t, labels, "metric %q must carry no labels", name)
	}
}

func counterValue(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()

	families, err := reg.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		require.Len(t, family.GetMetric(), 1)
		return family.GetMetric()[0].GetCounter().GetValue()
	}
	t.Fatalf("metric %q is not registered", name)
	return 0
}
