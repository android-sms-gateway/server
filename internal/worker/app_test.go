package worker_test

import (
	"testing"

	"github.com/android-sms-gateway/server/internal/worker"
	workerconfig "github.com/android-sms-gateway/server/internal/worker/config"
	"github.com/capcom6/go-infra-fx/db"
	"github.com/go-core-fx/fiberfx"
	"github.com/go-core-fx/healthfx"
	"github.com/go-core-fx/logger"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

// TestWorkerGraphResolves pins that every constructor the worker runs can be
// satisfied. The retention task used to depend on a metrics type no worker
// module provided, so the worker died at startup with a missing-dependency
// error instead of running.
func TestWorkerGraphResolves(t *testing.T) {
	t.Parallel()

	err := fx.ValidateApp(
		logger.Module(),
		logger.WithFxDefaultLogger(),
		workerconfig.Module(),
		db.Module,
		fiberfx.Module(),
		healthfx.Module(),
		worker.Module(),
		fx.Supply(healthfx.Version{}),
	)
	require.NoError(t, err)
}
