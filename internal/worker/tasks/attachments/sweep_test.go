package attachments_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/android-sms-gateway/server/internal/worker/tasks/attachments"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	metricSweepCycles   = "worker_attachments_sweep_cycles_total"
	metricSweepRemovals = "worker_attachments_sweep_removals_total"
	metricSweepErrors   = "worker_attachments_sweep_errors_total"
	metricStoreDeletes  = "sms_storage_deletes_total"

	grace = 24 * time.Hour
)

const devicesDDL = `CREATE TABLE devices (
	id TEXT NOT NULL PRIMARY KEY,
	user_id TEXT NOT NULL
)`

const inboxDDL = `CREATE TABLE inbox (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	ext_id TEXT NOT NULL,
	device_id TEXT NOT NULL,
	type TEXT NOT NULL,
	sender TEXT NOT NULL,
	recipient TEXT,
	sim_number INTEGER,
	content TEXT NOT NULL,
	is_encrypted INTEGER NOT NULL DEFAULT 1,
	received_at DATETIME NOT NULL,
	uploaded_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	CONSTRAINT unq_inbox_ext_device UNIQUE (ext_id, device_id)
)`

const attachmentsDDL = `CREATE TABLE inbox_attachments (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	message_id INTEGER NOT NULL,
	part_id INTEGER NOT NULL,
	content_type TEXT NOT NULL,
	name TEXT NOT NULL,
	size INTEGER,
	data BLOB,
	storage_key TEXT,
	CONSTRAINT unq_inbox_att_msg_part UNIQUE (message_id, part_id),
	CONSTRAINT fk_inbox_att_message FOREIGN KEY (message_id) REFERENCES inbox (id) ON DELETE CASCADE
)`

type sweepEnv struct {
	repo   *inbox.Repository
	db     *gorm.DB
	root   string
	reg    *prometheus.Registry
	logger *zap.Logger
	logs   *observer.ObservedLogs
}

// stubStore is an in-memory Store whose List yields a fixed object set and
// whose Delete can be forced to fail, so the sweep's set-diff and retry
// behaviour can be pinned without a filesystem.
type stubStore struct {
	objects    []storage.ObjectInfo
	listErr    error
	deleteErrs map[string]error
	deleted    []string
}

func (s *stubStore) Put(context.Context, string, []byte) error { return nil }

func (s *stubStore) Open(context.Context, string) (io.ReadCloser, error) {
	return nil, storage.ErrNotFound
}

func (s *stubStore) Delete(_ context.Context, key string) error {
	if err, ok := s.deleteErrs[key]; ok && err != nil {
		return err
	}
	s.deleted = append(s.deleted, key)
	return nil
}

func (s *stubStore) Stat(context.Context, string) (storage.Stat, error) {
	return storage.Stat{}, storage.ErrNotFound
}

func (s *stubStore) List(_ context.Context, fn func(storage.ObjectInfo) error) error {
	for _, obj := range s.objects {
		if err := fn(obj); err != nil {
			return err
		}
	}
	return s.listErr
}

func newSweepEnv(t *testing.T) *sweepEnv {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.Exec("PRAGMA foreign_keys = ON").Error)

	require.NoError(t, db.Exec(devicesDDL).Error)
	require.NoError(t, db.Exec(inboxDDL).Error)
	require.NoError(t, db.Exec(attachmentsDDL).Error)

	logCore, logs := observer.New(zap.WarnLevel)

	return &sweepEnv{
		repo:   inbox.NewRepository(db),
		db:     db,
		root:   t.TempDir(),
		reg:    prometheus.NewRegistry(),
		logger: zap.New(logCore),
		logs:   logs,
	}
}

func (e *sweepEnv) newFSSweep(t *testing.T) (executorTask, storage.Store) {
	t.Helper()

	store, err := storage.NewFS(e.root)
	require.NoError(t, err)
	task := attachments.NewSweepTaskForTest(
		attachments.SweepConfig{Interval: time.Hour, Grace: grace},
		e.repo,
		store,
		e.reg,
		e.logger,
	)
	return task, store
}

// executorTask mirrors executor.PeriodicTask without importing it under an
// alias in every test signature.
type executorTask interface {
	Name() string
	Interval() time.Duration
	Run(ctx context.Context) error
}

func (e *sweepEnv) seedReferenced(t *testing.T, messageID uint64, partID int64, key string) {
	t.Helper()

	require.NoError(t, e.db.Exec(
		`INSERT INTO inbox (id, ext_id, device_id, type, sender, content, received_at)
		 VALUES (?, ?, 'dev-test-0000000001', 'mms_downloaded', '+79990001234', 'c', ?)`,
		messageID, "ext-"+key, time.Now(),
	).Error)
	require.NoError(t, e.db.Exec(
		`INSERT INTO inbox_attachments (message_id, part_id, content_type, name, size, storage_key)
		 VALUES (?, ?, 'image/jpeg', 'p', 4, ?)`,
		messageID, partID, key,
	).Error)
}

func (e *sweepEnv) putAgedBlob(t *testing.T, key string, age time.Duration) {
	t.Helper()

	store, err := storage.NewFS(e.root)
	require.NoError(t, err)
	require.NoError(t, store.Put(context.Background(), key, []byte("blob")))

	past := time.Now().Add(-age)
	full := filepath.Join(e.root, filepath.FromSlash(key))
	require.NoError(t, os.Chtimes(full, past, past))
}

func (e *sweepEnv) putFreshBlob(t *testing.T, key string) {
	t.Helper()

	store, err := storage.NewFS(e.root)
	require.NoError(t, err)
	require.NoError(t, store.Put(context.Background(), key, []byte("blob")))
}

func (e *sweepEnv) blobExists(t *testing.T, key string) bool {
	t.Helper()

	_, err := os.Stat(filepath.Join(e.root, filepath.FromSlash(key)))
	return err == nil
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

// TestSweepReferencedKept pins the set-membership rule: a blob whose key is
// listed in inbox_attachments.storage_key is never deleted, no matter how old
// the file is.
func TestSweepReferencedKept(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)
	task, _ := env.newFSSweep(t)

	key := storage.Key(1, 1)
	env.seedReferenced(t, 1, 1, key)
	env.putAgedBlob(t, key, 72*time.Hour)

	require.NoError(t, task.Run(context.Background()))
	require.True(t, env.blobExists(t, key), "referenced blob must survive the sweep")
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepCycles), 0)
	require.InDelta(t, 0.0, counterValue(t, env.reg, metricSweepRemovals), 0)
}

// TestSweepFreshOrphanKept pins the grace window: an unreferenced blob whose
// mod time is inside the grace period is the insert-row -> Put -> UPDATE-key
// window (or a re-POST heal in flight) and must not be deleted.
func TestSweepFreshOrphanKept(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)
	task, _ := env.newFSSweep(t)

	key := storage.Key(2, 1)
	env.putFreshBlob(t, key)

	require.NoError(t, task.Run(context.Background()))
	require.True(t, env.blobExists(t, key), "fresh orphan inside grace must be kept")
	require.InDelta(t, 0.0, counterValue(t, env.reg, metricSweepRemovals), 0)
}

// TestSweepAgedOrphanDeleted pins the happy path: an unreferenced inbox/ blob
// past the grace cutoff is deleted and counted as a removal.
func TestSweepAgedOrphanDeleted(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)
	task, _ := env.newFSSweep(t)

	key := storage.Key(3, 1)
	env.putAgedBlob(t, key, 48*time.Hour)

	require.NoError(t, task.Run(context.Background()))
	require.False(t, env.blobExists(t, key), "aged orphan must be swept")
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepRemovals), 0)
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepCycles), 0)
	require.InDelta(t, 0.0, counterValue(t, env.reg, metricSweepErrors), 0)
}

// TestSweepPrefixGuardSkipsForeign pins the inbox/ prefix guard: a stray key
// outside the inbox/ namespace is logged and never deleted, even when aged
// past the grace cutoff.
func TestSweepPrefixGuardSkipsForeign(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)
	task, store := env.newFSSweep(t)

	foreign := "outbox/9/1"
	aged := time.Now().Add(-72 * time.Hour)
	require.NoError(t, store.Put(context.Background(), foreign, []byte("foreign")))
	full := filepath.Join(env.root, filepath.FromSlash(foreign))
	require.NoError(t, os.Chtimes(full, aged, aged))

	// A second aged inbox orphan proves the sweep still deletes inside the
	// guarded namespace while skipping the foreign key.
	orphan := storage.Key(4, 1)
	env.putAgedBlob(t, orphan, 48*time.Hour)

	require.NoError(t, task.Run(context.Background()))
	require.True(t, env.blobExists(t, foreign), "foreign key must never be deleted")
	require.False(t, env.blobExists(t, orphan), "inbox orphan must still be swept")

	found := false
	for _, entry := range env.logs.All() {
		if entry.Message == "skipping foreign storage key" {
			found = true
			require.Equal(t, foreign, entry.ContextMap()["key"])
		}
	}
	require.True(t, found, "foreign key skip must be logged")
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepRemovals), 0)
}

// TestSweepPartialListingUndersweeps pins the partial-listing safety: when
// List yields only a subset of the store (or fails after yielding some
// entries), only the listed candidates are considered - unlisted keys are
// left for a later cycle, never deleted blind.
func TestSweepPartialListingUndersweeps(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)
	cutoff := time.Now().Add(-grace).Add(-time.Hour)

	listed := storage.ObjectInfo{Key: storage.Key(5, 1), ModTime: cutoff, Size: 3}
	missing := storage.ObjectInfo{Key: storage.Key(5, 2), ModTime: cutoff, Size: 3}
	stub := &stubStore{
		objects: []storage.ObjectInfo{listed},
		listErr: errors.New("listing cut short"),
	}

	task := attachments.NewSweepTaskForTest(
		attachments.SweepConfig{Interval: time.Hour, Grace: grace},
		env.repo,
		stub,
		env.reg,
		env.logger,
	)

	require.Error(t, task.Run(context.Background()), "list failure aborts the cycle")
	require.Equal(t, []string{listed.Key}, stub.deleted, "only the listed candidate may be deleted")
	require.NotContains(t, stub.deleted, missing.Key, "unlisted key must not be touched")
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepErrors), 0)
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepRemovals), 0)
}

// TestSweepDeleteFailureRetriesNextCycle pins the no-in-cycle-retry rule: a
// failed delete is counted once and aborts the cycle; the blob is still
// unreferenced and past grace, so the next cycle deletes it without any
// immediate retry.
func TestSweepDeleteFailureRetriesNextCycle(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)
	cutoff := time.Now().Add(-grace).Add(-time.Hour)
	key := storage.Key(6, 1)
	obj := storage.ObjectInfo{Key: key, ModTime: cutoff, Size: 3}

	stub := &stubStore{
		objects:    []storage.ObjectInfo{obj},
		deleteErrs: map[string]error{key: errors.New("forced delete failure")},
	}
	task := attachments.NewSweepTaskForTest(
		attachments.SweepConfig{Interval: time.Hour, Grace: grace},
		env.repo,
		stub,
		env.reg,
		env.logger,
	)

	require.Error(t, task.Run(context.Background()))
	require.Empty(t, stub.deleted, "first cycle must not delete")
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepErrors), 0)
	require.InDelta(t, 0.0, counterValue(t, env.reg, metricSweepRemovals), 0)

	// Store recovers: next cycle performs exactly one delete attempt.
	stub.deleteErrs = nil
	require.NoError(t, task.Run(context.Background()))
	require.Equal(t, []string{key}, stub.deleted, "next cycle retries once and succeeds")
	require.InDelta(t, 2.0, counterValue(t, env.reg, metricSweepCycles), 0)
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepRemovals), 0)
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepErrors), 0)
}

// TestSweepNonPositiveGraceRejected pins the grace guard: a non-positive grace
// puts the cutoff at or after now, so a blob written after the referenced-key
// snapshot but before setAttachmentStorageKey would pass the age check and be
// deleted while still in flight. The cycle must fail instead, deleting
// nothing.
func TestSweepNonPositiveGraceRejected(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		grace time.Duration
	}{
		{name: "negative", grace: -time.Hour},
		{name: "zero", grace: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := newSweepEnv(t)
			// ModTime just now: with a non-positive grace the cutoff is now
			// or in the future, so this fresh blob would be deleted without
			// the guard.
			obj := storage.ObjectInfo{Key: storage.Key(9, 1), ModTime: time.Now(), Size: 3}
			stub := &stubStore{objects: []storage.ObjectInfo{obj}}

			task := attachments.NewSweepTaskForTest(
				attachments.SweepConfig{Interval: time.Hour, Grace: tc.grace},
				env.repo,
				stub,
				env.reg,
				env.logger,
			)

			err := task.Run(context.Background())
			require.Error(t, err, "non-positive grace must abort the cycle")
			require.ErrorContains(t, err, "must be positive")
			require.Empty(t, stub.deleted, "non-positive grace must delete nothing")
			require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepCycles), 0)
			require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepErrors), 0)
			require.InDelta(t, 0.0, counterValue(t, env.reg, metricSweepRemovals), 0)
		})
	}
}

// TestSweepTaskIdentity pins the executor contract: the lock name equals the
// task name (GET_LOCK 'attachments:sweep') and the configured interval is
// what the executor schedules on.
func TestSweepTaskIdentity(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)
	task, _ := env.newFSSweep(t)

	require.Equal(t, "attachments:sweep", task.Name())
	require.Equal(t, time.Hour, task.Interval())
}

// TestSweepMetricsHelpNoLabels pins the promlinter contract for the
// task-local counters: each series carries a Help string and no labels.
func TestSweepMetricsHelpNoLabels(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)
	_, _ = env.newFSSweep(t)

	families, err := env.reg.Gather()
	require.NoError(t, err)

	for _, name := range []string{metricSweepCycles, metricSweepRemovals, metricSweepErrors} {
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

// TestSweepSkipsDirectoryPseudoKey pins the belt-and-suspenders guard against
// directory pseudo-keys (S3 CommonPrefix style): a key like "inbox/" passes
// the HasPrefix("inbox/") check and carries a zero ModTime that is Before any
// cutoff, so without an explicit trailing-slash skip it would reach Delete,
// fail ValidateKey and abort the whole cycle. The sweep must warn+continue,
// never delete it, and still complete the cycle (deleting real orphans).
func TestSweepSkipsDirectoryPseudoKey(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)
	cutoff := time.Now().Add(-grace).Add(-time.Hour)

	pseudo := storage.ObjectInfo{Key: "inbox/", ModTime: time.Time{}, Size: 0}
	orphan := storage.ObjectInfo{Key: storage.Key(8, 1), ModTime: cutoff, Size: 3}
	stub := &stubStore{
		objects: []storage.ObjectInfo{pseudo, orphan},
	}

	task := attachments.NewSweepTaskForTest(
		attachments.SweepConfig{Interval: time.Hour, Grace: grace},
		env.repo,
		stub,
		env.reg,
		env.logger,
	)

	require.NoError(t, task.Run(context.Background()), "pseudo-key must not abort the cycle")
	require.NotContains(t, stub.deleted, "inbox/", "directory pseudo-key must never be deleted")
	require.Equal(t, []string{orphan.Key}, stub.deleted, "real orphan must still be swept")

	found := false
	for _, entry := range env.logs.All() {
		if entry.Message == "skipping directory storage key" {
			found = true
			require.Equal(t, "inbox/", entry.ContextMap()["key"])
		}
	}
	require.True(t, found, "pseudo-key skip must be logged")
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepRemovals), 0)
	require.InDelta(t, 0.0, counterValue(t, env.reg, metricSweepErrors), 0)
}

// TestSweepDeletesThroughInstrumentedStore pins that orphan removals flow
// through the storage decorator: the generic delete series increments once
// per sweep deletion (A4 hardening - no new store-op series).
func TestSweepDeletesThroughInstrumentedStore(t *testing.T) {
	t.Parallel()

	env := newSweepEnv(t)

	store, err := storage.NewStore(
		storage.Config{URL: "file://" + env.root},
		storage.NewMetrics(env.reg),
	)
	require.NoError(t, err)

	task := attachments.NewSweepTaskForTest(
		attachments.SweepConfig{Interval: time.Hour, Grace: grace},
		env.repo,
		store,
		env.reg,
		env.logger,
	)

	key := storage.Key(7, 1)
	env.putAgedBlob(t, key, 48*time.Hour)

	require.NoError(t, task.Run(context.Background()))
	require.False(t, env.blobExists(t, key))
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricStoreDeletes), 0)
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricSweepRemovals), 0)
}
