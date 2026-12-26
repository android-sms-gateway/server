package attachments

import (
	"github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/android-sms-gateway/server/internal/worker/executor"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
)

// NewSweepTaskForTest builds the sweep with its counters on reg so external
// tests can assert the task series without touching the default registry.
func NewSweepTaskForTest(
	config SweepConfig,
	inboxRepo *inbox.Repository,
	store storage.Store,
	reg prometheus.Registerer,
	logger *zap.Logger,
) executor.PeriodicTask {
	return NewSweepTask(config, inboxRepo, store, newMetricsOn(reg), logger)
}
