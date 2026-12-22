package attachments

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	metricsNamespace = "worker"
	metricsSubsystem = "attachments"

	metricSweepCycles   = "sweep_cycles_total"
	metricSweepRemovals = "sweep_removals_total"
	metricSweepErrors   = "sweep_errors_total"
)

// metrics counts sweep task activity. The counters stay label-free (A4):
// one series per event, distinguished only by name.
type metrics struct {
	cycles   prometheus.Counter
	removals prometheus.Counter
	errors   prometheus.Counter
}

// newMetrics creates the sweep counters on the default registry (fx path).
func newMetrics() *metrics {
	return newMetricsOn(prometheus.DefaultRegisterer)
}

// newMetricsOn creates the sweep counters on reg so tests can assert them
// without touching the default registry.
func newMetricsOn(reg prometheus.Registerer) *metrics {
	auto := promauto.With(reg)
	return &metrics{
		cycles: auto.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      metricSweepCycles,
			Help:      "Number of attachment blob sweep cycles started",
		}),
		removals: auto.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      metricSweepRemovals,
			Help:      "Number of orphan attachment blobs removed by the sweep",
		}),
		errors: auto.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      metricSweepErrors,
			Help:      "Number of attachment blob sweep cycle failures",
		}),
	}
}

// IncCycles records a sweep cycle start.
func (m *metrics) IncCycles() {
	m.cycles.Inc()
}

// IncRemovals records one deleted orphan blob.
func (m *metrics) IncRemovals() {
	m.removals.Inc()
}

// IncErrors records a failed sweep cycle.
func (m *metrics) IncErrors() {
	m.errors.Inc()
}
