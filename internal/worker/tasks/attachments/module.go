package attachments

import (
	"github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/android-sms-gateway/server/internal/worker/executor"
	"github.com/go-core-fx/logger"
	"go.uber.org/fx"
)

func Module() fx.Option {
	return fx.Module(
		"attachments",
		logger.WithNamedLogger("attachments"),
		fx.Provide(func(c Config) SweepConfig {
			return c.Sweep
		}, fx.Private),
		// Own private repository: the sweep only needs the referenced-key
		// query and must not share the inbox task's instance.
		fx.Provide(inbox.NewRepository, fx.Private),
		fx.Provide(newMetrics, fx.Private),
		fx.Provide(
			executor.AsWorkerTask(NewSweepTask),
		),
	)
}
