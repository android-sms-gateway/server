package storage

import (
	"context"
	"fmt"
	"io"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

const (
	metricsNamespace = "sms"
	metricsSubsystem = "storage"

	metricPuts     = "puts_total"
	metricGets     = "gets_total"
	metricDeletes  = "deletes_total"
	metricBytes    = "bytes_total"
	metricOpErrors = "op_errors_total"
)

// Metrics counts generic blob store traffic. The counters stay deliberately
// un-detailed: a store-name label is reserved for a future set of named
// stores, so every series is label-free until then. Counter fields stay
// unexported; only the instrumented store mutates them through the Inc*
// methods.
type Metrics struct {
	puts     prometheus.Counter
	gets     prometheus.Counter
	deletes  prometheus.Counter
	bytes    prometheus.Counter
	opErrors prometheus.Counter
}

// instrumentedStore reports every operation it forwards to the backend it
// wraps.
type instrumentedStore struct {
	inner   Store
	metrics *Metrics
}

// NewMetrics creates the storage metrics registered on reg.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	auto := promauto.With(reg)
	return &Metrics{
		puts: auto.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      metricPuts,
			Help:      "Total number of blobs written to the storage backend",
		}),
		gets: auto.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      metricGets,
			Help:      "Total number of blobs opened from the storage backend",
		}),
		deletes: auto.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      metricDeletes,
			Help:      "Total number of blob delete operations accepted by the storage backend",
		}),
		bytes: auto.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      metricBytes,
			Help:      "Total bytes written to the storage backend",
		}),
		opErrors: auto.NewCounter(prometheus.CounterOpts{
			Namespace: metricsNamespace,
			Subsystem: metricsSubsystem,
			Name:      metricOpErrors,
			Help:      "Total number of failed storage backend operations",
		}),
	}
}

// newMetrics creates the storage metrics on the default registry.
func newMetrics() *Metrics {
	return NewMetrics(prometheus.DefaultRegisterer)
}

// newInstrumentedStore wraps inner so every operation it performs is counted.
func newInstrumentedStore(inner Store, m *Metrics) Store {
	return &instrumentedStore{inner: inner, metrics: m}
}

// IncPut records a blob write of n bytes.
func (m *Metrics) IncPut(n int) {
	m.puts.Inc()
	m.bytes.Add(float64(n))
}

// IncGet records a blob open.
func (m *Metrics) IncGet() {
	m.gets.Inc()
}

// IncDelete records a blob delete.
func (m *Metrics) IncDelete() {
	m.deletes.Inc()
}

// IncOpError records an operation the backend rejected or failed, whatever
// the operation was.
func (m *Metrics) IncOpError() {
	m.opErrors.Inc()
}

// Put stores data under key, replacing any existing blob.
func (s *instrumentedStore) Put(ctx context.Context, key string, data []byte) error {
	if err := s.inner.Put(ctx, key, data); err != nil {
		s.metrics.IncOpError()
		return fmt.Errorf("failed to put blob: %w", err)
	}
	s.metrics.IncPut(len(data))
	return nil
}

// Open returns a reader over the blob at key.
func (s *instrumentedStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	reader, err := s.inner.Open(ctx, key)
	if err != nil {
		s.metrics.IncOpError()
		return nil, fmt.Errorf("failed to open blob: %w", err)
	}
	s.metrics.IncGet()
	return reader, nil
}

// Delete removes the blob at key; a missing key stays a no-op.
func (s *instrumentedStore) Delete(ctx context.Context, key string) error {
	if err := s.inner.Delete(ctx, key); err != nil {
		s.metrics.IncOpError()
		return fmt.Errorf("failed to delete blob: %w", err)
	}
	s.metrics.IncDelete()
	return nil
}

// List streams every blob to fn. It has no success counter of its own (the
// series stay label-free and minimal until named stores exist); a failing
// fn is the caller's error path, not a store operation failure, so the
// decorator returns that error AS-IS (unwrapped) per the Store.List
// contract - the caller (sweep) adds its own context. Driver/list
// infrastructure failures keep the decorator wrap.
func (s *instrumentedStore) List(ctx context.Context, fn func(ObjectInfo) error) error {
	var fnErr error
	err := s.inner.List(ctx, func(info ObjectInfo) error {
		fnErr = fn(info)
		return fnErr
	})
	if err == nil {
		return nil
	}
	if fnErr != nil {
		return fnErr
	}
	s.metrics.IncOpError()
	return fmt.Errorf("failed to list blobs: %w", err)
}

// Stat returns the size of the blob at key. Stat has no op counter of its
// own; a failing Stat still counts as a failed operation.
func (s *instrumentedStore) Stat(ctx context.Context, key string) (Stat, error) {
	st, err := s.inner.Stat(ctx, key)
	if err != nil {
		s.metrics.IncOpError()
		return st, fmt.Errorf("failed to stat blob: %w", err)
	}
	return st, nil
}
