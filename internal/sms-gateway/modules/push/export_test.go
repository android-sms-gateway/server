package push

import (
	"github.com/android-sms-gateway/client-go/smsgateway"
	cacheFactory "github.com/android-sms-gateway/server/internal/sms-gateway/cache"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push/client"
	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
)

func NewEventWrapper(token string, tokenType smsgateway.PushTokenType) *eventWrapper {
	return &eventWrapper{Token: token, TokenType: tokenType}
}

func EventWrapperKey(wrapper *eventWrapper) string {
	return wrapper.key()
}

var SendAllForTest = (*Service).sendAll

func NewTestService(
	config Config,
	c client.Client,
	factory cacheFactory.Factory,
	logger *zap.Logger,
) (*Service, error) {
	return New(config, c, factory, newTestMetrics(), logger)
}

func newTestMetrics() *metrics {
	return &metrics{
		enqueuedCounter: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "enqueued_test_total",
			Help:      "Test enqueued counter",
		}, []string{"event"}),

		retriesCounter: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "retries_test_total",
			Help:      "Test retries counter",
		}),

		blacklistCounter: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "blacklist_test_total",
			Help:      "Test blacklist counter",
		}, []string{"operation"}),

		errorsCounter: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      "errors_test_total",
			Help:      "Test errors counter",
		}, []string{}),
	}
}
