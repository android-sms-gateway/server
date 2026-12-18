package messages_test

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/messages"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	// refKey1 and refKey2 are path-safe outbound attachment keys in the
	// out/<32-lowercase-hex>/<part> layout the write path generates.
	refKey1 = "out/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/0"
	refKey2 = "out/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb/0"

	retentionUser  = "user-t5-retention"
	retentionPhone = "+79991234567"
)

// retentionEnv is a lean harness for the retention services: database,
// blob store and an observed logger, without the full message Service.
type retentionEnv struct {
	gdb    *gorm.DB
	root   string
	store  storage.Store
	logger *zap.Logger
	logs   *observer.ObservedLogs
	repo   *messages.Repository
}

// failingDeleteStore fails every blob deletion: failDeletes < 0 fails all
// deletes, failDeletes = n fails the first n deletes and then succeeds.
type failingDeleteStore struct {
	inner       storage.Store
	failDeletes int
	calls       int
}

func (f *failingDeleteStore) Put(ctx context.Context, key string, data []byte) error {
	return f.inner.Put(ctx, key, data)
}

func (f *failingDeleteStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return f.inner.Open(ctx, key)
}

func (f *failingDeleteStore) Delete(ctx context.Context, key string) error {
	f.calls++
	if f.failDeletes < 0 || f.calls <= f.failDeletes {
		return errors.New("forced blob delete failure")
	}
	return f.inner.Delete(ctx, key)
}

func (f *failingDeleteStore) Stat(ctx context.Context, key string) (storage.Stat, error) {
	return f.inner.Stat(ctx, key)
}

// keyFailingStore fails every deletion of one specific key, persistently.
type keyFailingStore struct {
	inner    storage.Store
	failKey  string
	failures int
}

func (s *keyFailingStore) Put(ctx context.Context, key string, data []byte) error {
	return s.inner.Put(ctx, key, data)
}

func (s *keyFailingStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.inner.Open(ctx, key)
}

func (s *keyFailingStore) Delete(ctx context.Context, key string) error {
	if key == s.failKey {
		s.failures++
		return errors.New("forced blob delete failure")
	}
	return s.inner.Delete(ctx, key)
}

func (s *keyFailingStore) Stat(ctx context.Context, key string) (storage.Stat, error) {
	return s.inner.Stat(ctx, key)
}

// seedRow describes one message row the retention tests insert directly,
// bypassing the enqueue path so state, age and shape are fully controlled.
type seedRow struct {
	extID       string
	typ         string
	content     string
	state       string
	isHashed    bool
	isEncrypted bool
	createdAt   time.Time
	phone       string
}

func newRetentionEnv(t *testing.T, wrap func(storage.Store) storage.Store) *retentionEnv {
	t.Helper()

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)

	sqlDB, err := gdb.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, gdb.Exec("PRAGMA foreign_keys = ON").Error)
	require.NoError(t, gdb.Exec(messagesDDL).Error)

	root := t.TempDir()
	store, err := storage.NewStore(
		storage.Config{URL: "file://" + root},
		storage.NewMetrics(prometheus.NewRegistry()),
	)
	require.NoError(t, err)
	if wrap != nil {
		store = wrap(store)
	}

	logCore, logs := observer.New(zap.ErrorLevel)
	logger := zap.New(logCore)

	return &retentionEnv{
		gdb:    gdb,
		root:   root,
		store:  store,
		logger: logger,
		logs:   logs,
		repo:   messages.NewRepository(gdb),
	}
}

// seedRetentionRow inserts one message row (and its recipient when phone is
// set) and returns the row id.
func seedRetentionRow(t *testing.T, env *retentionEnv, row seedRow) uint64 {
	t.Helper()

	require.NoError(t, env.gdb.Exec(
		`INSERT INTO messages (user_id, device_id, ext_id, type, content, state, with_delivery_report, priority, is_hashed, is_encrypted, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, 1, 0, ?, ?, ?)`,
		retentionUser,
		testDeviceID,
		row.extID,
		row.typ,
		row.content,
		row.state,
		row.isHashed,
		row.isEncrypted,
		row.createdAt,
	).Error)

	var id uint64
	require.NoError(t, env.gdb.
		Raw("SELECT id FROM messages WHERE ext_id = ?", row.extID).
		Scan(&id).Error)

	if row.phone != "" {
		require.NoError(t, env.gdb.Exec(
			`INSERT INTO message_recipients (message_id, phone_number, state) VALUES (?, ?, 'Processed')`,
			id,
			row.phone,
		).Error)
	}

	return id
}

func rowContent(t *testing.T, env *retentionEnv, extID string) string {
	t.Helper()

	var content string
	require.NoError(t, env.gdb.
		Raw("SELECT content FROM messages WHERE ext_id = ?", extID).
		Scan(&content).Error)
	return content
}

func rowExists(t *testing.T, env *retentionEnv, extID string) bool {
	t.Helper()

	var count int64
	require.NoError(t, env.gdb.
		Raw("SELECT COUNT(*) FROM messages WHERE ext_id = ?", extID).
		Scan(&count).Error)
	return count > 0
}

// TestHashProcessedDeletesBlobsBeforeHashUpdate pins the policy ordering:
// external blobs are destroyed before the hash update runs. The update
// statement itself is MySQL-only (multi-table UPDATE, SHA2, JSON_VALUE), so
// on sqlite it fails after the blob work - the pin is that the blobs are
// already gone when it does, which fails if the update ever runs first.
func TestHashProcessedDeletesBlobsBeforeHashUpdate(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()

	key := refKey1
	require.NoError(t, env.store.Put(ctx, key, []byte("external payload")))
	content := `{"text":"ref text","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + key + `"}]}`
	seedRetentionRow(t, env, seedRow{
		extID:     "t5-hash-order",
		typ:       "Mms",
		content:   content,
		state:     "Processed",
		createdAt: time.Now().UTC(),
		phone:     retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, env.store, env.logger)
	_, err := svc.HashProcessed(ctx, nil)
	require.Error(t, err, "the MySQL-only hash update cannot run on sqlite")

	blob := filepath.Join(env.root, filepath.FromSlash(key))
	require.NoFileExists(t, blob, "blobs must be gone before the hash update")
	require.Equal(t, content, rowContent(t, env, "t5-hash-order"))
}

// TestHashProcessedSkipsRowWhenBlobDeleteFails pins the failure path: a
// blob that refuses to go leaves the row unhashed this cycle, signals with
// an error log naming the key, and surfaces the error to the caller.
func TestHashProcessedSkipsRowWhenBlobDeleteFails(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, func(s storage.Store) storage.Store {
		return &failingDeleteStore{inner: s, failDeletes: -1}
	})
	ctx := context.Background()

	key := refKey1
	require.NoError(t, env.store.Put(ctx, key, []byte("external payload")))
	content := `{"text":"ref text","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + key + `"}]}`
	seedRetentionRow(t, env, seedRow{
		extID:     "t5-hash-skip",
		typ:       "Mms",
		content:   content,
		state:     "Processed",
		createdAt: time.Now().UTC(),
		phone:     retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, env.store, env.logger)
	_, err := svc.HashProcessed(ctx, nil)
	require.Error(t, err)
	require.ErrorContains(t, err, key, "the failed key must surface to the caller")

	blob := filepath.Join(env.root, filepath.FromSlash(key))
	require.FileExists(t, blob, "a failed delete must leave the blob for the sweep")
	require.Equal(t, content, rowContent(t, env, "t5-hash-skip"), "the row must stay unhashed")
	require.Equal(t, 1, env.logs.FilterMessage("failed to delete attachment blob").Len())
}

// TestHashProcessedRetrySucceedsAfterTransientDeleteFailure pins the one
// immediate retry: a delete that fails once and then succeeds leaves no
// orphan and logs no failure.
func TestHashProcessedRetrySucceedsAfterTransientDeleteFailure(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, func(s storage.Store) storage.Store {
		return &failingDeleteStore{inner: s, failDeletes: 1}
	})
	ctx := context.Background()

	key := refKey1
	require.NoError(t, env.store.Put(ctx, key, []byte("external payload")))
	content := `{"text":"ref text","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + key + `"}]}`
	seedRetentionRow(t, env, seedRow{
		extID:     "t5-hash-retry",
		typ:       "Mms",
		content:   content,
		state:     "Processed",
		createdAt: time.Now().UTC(),
		phone:     retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, env.store, env.logger)
	_, err := svc.HashProcessed(ctx, nil)
	// The blob work succeeds (one failure, one retry); only the MySQL-only
	// hash update fails on sqlite.
	require.Error(t, err)
	require.NotContains(t, err.Error(), "forced blob delete failure")

	require.NoFileExists(t, filepath.Join(env.root, filepath.FromSlash(key)), "the retry must remove the blob")
	require.Zero(t, env.logs.FilterMessage("failed to delete attachment blob").Len())
}

// TestListHashCandidatesSelectsOnlyExternalRows pins the candidate query:
// only eligible (unhashed, unencrypted, not pending) MMS rows that still
// carry storage keys are returned, with their keys, and the ids filter
// narrows the set.
func TestListHashCandidatesSelectsOnlyExternalRows(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()
	now := time.Now().UTC()

	refContent := `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + refKey1 + `"}]}`
	inlineContent := `{"subject":"s","attachments":[{"contentType":"image/png","name":"pic.png","data":"AAAA"}]}`
	textContent := `{"text":"plain text"}`

	refID := seedRetentionRow(t, env, seedRow{
		extID: "t5-cand-ref", typ: "Mms", content: refContent,
		state: "Processed", createdAt: now, phone: retentionPhone,
	})
	inlineID := seedRetentionRow(t, env, seedRow{
		extID: "t5-cand-inline", typ: "Mms", content: inlineContent,
		state: "Processed", createdAt: now, phone: retentionPhone,
	})
	seedRetentionRow(t, env, seedRow{
		extID: "t5-cand-text", typ: "Text", content: textContent,
		state: "Processed", createdAt: now, phone: retentionPhone,
	})
	seedRetentionRow(t, env, seedRow{
		extID: "t5-cand-encrypted", typ: "Mms", content: refContent,
		state: "Processed", isEncrypted: true, createdAt: now, phone: retentionPhone,
	})
	seedRetentionRow(t, env, seedRow{
		extID: "t5-cand-pending", typ: "Mms", content: refContent,
		state: "Pending", createdAt: now, phone: retentionPhone,
	})
	seedRetentionRow(t, env, seedRow{
		extID: "t5-cand-hashed", typ: "Mms", content: refContent,
		state: "Processed", isHashed: true, createdAt: now, phone: retentionPhone,
	})

	candidates, err := env.repo.ListHashCandidatesForTest(ctx, nil)
	require.NoError(t, err)
	require.Len(t, candidates, 1, "only the eligible external row qualifies")
	require.Equal(t, refID, candidates[0].ID)
	require.Equal(t, []string{refKey1}, candidates[0].Keys)

	candidates, err = env.repo.ListHashCandidatesForTest(ctx, []uint64{refID, inlineID})
	require.NoError(t, err)
	require.Len(t, candidates, 1)
	require.Equal(t, refID, candidates[0].ID)

	candidates, err = env.repo.ListHashCandidatesForTest(ctx, []uint64{inlineID})
	require.NoError(t, err)
	require.Empty(t, candidates)
}

// TestCleanupRemovesAgedRefRowAndBlob pins the cleanup vector: an aged
// processed ref row loses its row and its blob in one run.
func TestCleanupRemovesAgedRefRowAndBlob(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()

	key := refKey1
	require.NoError(t, env.store.Put(ctx, key, []byte("external payload")))
	content := `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + key + `"}]}`
	seedRetentionRow(t, env, seedRow{
		extID:     "t5-cleanup-ref",
		typ:       "Mms",
		content:   content,
		state:     "Processed",
		createdAt: time.Now().UTC().Add(-40 * 24 * time.Hour),
		phone:     retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, env.store, env.logger)
	rows, err := svc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(1), rows)
	require.False(t, rowExists(t, env, "t5-cleanup-ref"))
	require.NoFileExists(t, filepath.Join(env.root, filepath.FromSlash(key)))
}

// TestCleanupRemovesAgedInlineRowUnchanged pins the inline path: an aged
// inline row is removed with no blob-store interaction at all.
func TestCleanupRemovesAgedInlineRowUnchanged(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()

	store := &failingDeleteStore{inner: env.store, failDeletes: -1}
	content := `{"subject":"s","attachments":[{"contentType":"image/png","name":"pic.png","data":"AAAA"}]}`
	seedRetentionRow(t, env, seedRow{
		extID:     "t5-cleanup-inline",
		typ:       "Mms",
		content:   content,
		state:     "Processed",
		createdAt: time.Now().UTC().Add(-40 * 24 * time.Hour),
		phone:     retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, store, env.logger)
	rows, err := svc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(1), rows)
	require.False(t, rowExists(t, env, "t5-cleanup-inline"))
	require.Zero(t, store.calls, "an inline row must never touch the blob store")
}

// TestCleanupMixedShapesRemovesBothRows pins mixed-shape safety: an aged
// ref row and an aged inline row are both removed, and only the ref blob
// is deleted.
func TestCleanupMixedShapesRemovesBothRows(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()

	key := refKey1
	require.NoError(t, env.store.Put(ctx, key, []byte("external payload")))
	refContent := `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + key + `"}]}`
	inlineContent := `{"subject":"s","attachments":[{"contentType":"image/png","name":"pic.png","data":"AAAA"}]}`
	aged := time.Now().UTC().Add(-40 * 24 * time.Hour)

	seedRetentionRow(t, env, seedRow{
		extID: "t5-mixed-ref", typ: "Mms", content: refContent,
		state: "Processed", createdAt: aged, phone: retentionPhone,
	})
	seedRetentionRow(t, env, seedRow{
		extID: "t5-mixed-inline", typ: "Mms", content: inlineContent,
		state: "Processed", createdAt: aged, phone: retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, env.store, env.logger)
	rows, err := svc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(2), rows)
	require.False(t, rowExists(t, env, "t5-mixed-ref"))
	require.False(t, rowExists(t, env, "t5-mixed-inline"))
	require.NoFileExists(t, filepath.Join(env.root, filepath.FromSlash(key)))
	require.Empty(t, blobFiles(t, env.root))
}

// TestCleanupRetriesFailedBlobDeleteOnce pins the best-effort immediate
// retry: a delete that fails once and then succeeds leaves no orphan.
func TestCleanupRetriesFailedBlobDeleteOnce(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()

	key := refKey1
	require.NoError(t, env.store.Put(ctx, key, []byte("external payload")))
	content := `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + key + `"}]}`
	seedRetentionRow(t, env, seedRow{
		extID:     "t5-cleanup-retry",
		typ:       "Mms",
		content:   content,
		state:     "Processed",
		createdAt: time.Now().UTC().Add(-40 * 24 * time.Hour),
		phone:     retentionPhone,
	})

	failing := &failingDeleteStore{inner: env.store, failDeletes: 1}
	svc := messages.NewRetentionService(env.repo, failing, env.logger)
	rows, err := svc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(1), rows)
	require.Equal(t, 2, failing.calls, "the first failure must be retried once")
	require.NoFileExists(t, filepath.Join(env.root, filepath.FromSlash(key)))
	require.Zero(t, env.logs.FilterMessage("failed to delete attachment blob").Len())
}

// TestCleanupCountsFailedBlobDeletes pins the observability of the
// rows-first cleanup order: when the store refuses to delete, the row is
// already gone, the orphaned blob stays on disk, and the error log naming
// the key plus the returned error make that orphan visible to the sweep.
func TestCleanupCountsFailedBlobDeletes(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()

	key := refKey1
	require.NoError(t, env.store.Put(ctx, key, []byte("external payload")))
	content := `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + key + `"}]}`
	seedRetentionRow(t, env, seedRow{
		extID:     "t5-cleanup-fail",
		typ:       "Mms",
		content:   content,
		state:     "Processed",
		createdAt: time.Now().UTC().Add(-40 * 24 * time.Hour),
		phone:     retentionPhone,
	})

	failing := &failingDeleteStore{inner: env.store, failDeletes: -1}
	svc := messages.NewRetentionService(env.repo, failing, env.logger)
	rows, err := svc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.Error(t, err)
	require.Contains(t, err.Error(), key)
	require.Equal(t, int64(1), rows, "the row must still be removed")
	require.False(t, rowExists(t, env, "t5-cleanup-fail"))
	require.FileExists(
		t,
		filepath.Join(env.root, filepath.FromSlash(key)),
		"the failed delete leaves an orphan for the sweep",
	)
	require.Equal(t, 1, env.logs.FilterMessage("failed to delete attachment blob").Len())
}

// TestCleanupKeepsFreshAndPendingRows pins the age and state gates: rows
// inside the window and rows still pending are never touched.
func TestCleanupKeepsFreshAndPendingRows(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()

	key := refKey1
	require.NoError(t, env.store.Put(ctx, key, []byte("external payload")))
	refContent := `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + key + `"}]}`

	seedRetentionRow(t, env, seedRow{
		extID: "t5-keep-fresh", typ: "Mms", content: refContent,
		state: "Processed", createdAt: time.Now().UTC(), phone: retentionPhone,
	})
	seedRetentionRow(t, env, seedRow{
		extID: "t5-keep-pending", typ: "Mms", content: refContent,
		state:     "Pending",
		createdAt: time.Now().UTC().Add(-40 * 24 * time.Hour),
		phone:     retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, env.store, env.logger)
	rows, err := svc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.NoError(t, err)
	require.Zero(t, rows)
	require.True(t, rowExists(t, env, "t5-keep-fresh"))
	require.True(t, rowExists(t, env, "t5-keep-pending"))
	require.FileExists(t, filepath.Join(env.root, filepath.FromSlash(key)))
}

// truncatedRefContent is a marked content value whose JSON never closes:
// the LIKE scan finds it, the parse fails, and the row must be skipped
// instead of aborting the cycle.
func truncatedRefContent(key string) string {
	return `{"subject":"broken","attachments":[{"contentType":"image/png","storageKey":"` + key + `"`
}

// skippedUnparsableLog reports whether an ERROR log names the given message
// id under the per-row skip message both retention cycles emit.
func skippedUnparsableLog(t *testing.T, logs *observer.ObservedLogs, messageID uint64) bool {
	t.Helper()

	for _, entry := range logs.FilterMessageSnippet("skipping unparsable message content").All() {
		if id, ok := entry.ContextMap()["message_id"].(uint64); ok && id == messageID {
			return true
		}
	}
	return false
}

// TestHashProcessedSkipsUnparsableRowAndContinues pins per-row tolerance in
// the hash cycle: an unparsable marked row is skipped with an error log
// naming it (and stays unhashed), while the rest of the cycle still runs -
// here the good row's blob is destroyed before the MySQL-only update.
func TestHashProcessedSkipsUnparsableRowAndContinues(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()

	goodKey := refKey1
	require.NoError(t, env.store.Put(ctx, goodKey, []byte("external payload")))
	goodContent := `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + goodKey + `"}]}`
	seedRetentionRow(t, env, seedRow{
		extID: "t6-hash-good", typ: "Mms", content: goodContent,
		state: "Processed", createdAt: time.Now().UTC(), phone: retentionPhone,
	})

	badKey := refKey2
	require.NoError(t, env.store.Put(ctx, badKey, []byte("bad payload")))
	badContent := truncatedRefContent(badKey)
	badID := seedRetentionRow(t, env, seedRow{
		extID: "t6-hash-bad", typ: "Mms", content: badContent,
		state: "Processed", createdAt: time.Now().UTC(), phone: retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, env.store, env.logger)
	_, err := svc.HashProcessed(ctx, nil)
	// On sqlite only the MySQL-only hash update fails; the parse failure is
	// skipped and logged, never returned.
	require.Error(t, err)
	require.NotContains(t, err.Error(), "failed to parse")

	// The cycle continued past the bad row: the good row's blob is gone.
	require.NoFileExists(t, filepath.Join(env.root, filepath.FromSlash(goodKey)))

	// The bad row is untouched: its content and blob stay for the next
	// cycle, and the log names it.
	require.Equal(t, badContent, rowContent(t, env, "t6-hash-bad"))
	require.FileExists(t, filepath.Join(env.root, filepath.FromSlash(badKey)))
	require.True(t, skippedUnparsableLog(t, env.logs, badID))
}

// TestCleanupSkipsUnparsableRowAndContinues pins per-row tolerance in the
// cleanup cycle: an unparsable marked row is skipped with an error log
// naming it and survives the delete, while the good rows are removed with
// their blobs.
func TestCleanupSkipsUnparsableRowAndContinues(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()

	goodKey := refKey1
	require.NoError(t, env.store.Put(ctx, goodKey, []byte("external payload")))
	goodContent := `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + goodKey + `"}]}`
	seedRetentionRow(t, env, seedRow{
		extID: "t6-cleanup-good", typ: "Mms", content: goodContent,
		state: "Processed", createdAt: time.Now().UTC().Add(-40 * 24 * time.Hour), phone: retentionPhone,
	})

	badKey := refKey2
	require.NoError(t, env.store.Put(ctx, badKey, []byte("bad payload")))
	badContent := truncatedRefContent(badKey)
	badID := seedRetentionRow(t, env, seedRow{
		extID: "t6-cleanup-bad", typ: "Mms", content: badContent,
		state: "Processed", createdAt: time.Now().UTC().Add(-40 * 24 * time.Hour), phone: retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, env.store, env.logger)
	rows, err := svc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.NoError(t, err, "an unparsable row must not fail the cycle")
	require.EqualValues(t, 1, rows, "the good row must be removed")

	require.False(t, rowExists(t, env, "t6-cleanup-good"))
	require.NoFileExists(t, filepath.Join(env.root, filepath.FromSlash(goodKey)))

	// The bad row is untouched: kept with its blob, logged for the operator.
	require.True(t, rowExists(t, env, "t6-cleanup-bad"))
	require.FileExists(t, filepath.Join(env.root, filepath.FromSlash(badKey)))
	require.Equal(t, badContent, rowContent(t, env, "t6-cleanup-bad"))
	require.True(t, skippedUnparsableLog(t, env.logs, badID))
}

// hookDeleteStore runs a hook after every successful blob deletion, so a
// test can simulate an actor racing the cleanup between the key scan and
// the blob phase.
type hookDeleteStore struct {
	inner    storage.Store
	onDelete func(key string)
}

func (s *hookDeleteStore) Put(ctx context.Context, key string, data []byte) error {
	return s.inner.Put(ctx, key, data)
}

func (s *hookDeleteStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.inner.Open(ctx, key)
}

func (s *hookDeleteStore) Delete(ctx context.Context, key string) error {
	if err := s.inner.Delete(ctx, key); err != nil {
		return err
	}
	if s.onDelete != nil {
		s.onDelete(key)
	}
	return nil
}

func (s *hookDeleteStore) Stat(ctx context.Context, key string) (storage.Stat, error) {
	return s.inner.Stat(ctx, key)
}

// TestCleanupLogsOrphanSignalWhenHeldRowVanishesMidRun pins the orphan
// signal: a row that was pending when the key scan ran is re-checked at
// blob-delete time. When it is gone by then (a racing deleter removed it),
// the log names the key and the blob is removed while the key is still
// known - silence is the bug this kills.
func TestCleanupLogsOrphanSignalWhenHeldRowVanishesMidRun(t *testing.T) {
	t.Parallel()

	const heldExtID = "t6-orphan-held"

	var gdb *gorm.DB
	env := newRetentionEnv(t, func(inner storage.Store) storage.Store {
		return &hookDeleteStore{
			inner: inner,
			onDelete: func(key string) {
				if key != refKey1 || gdb == nil {
					return
				}
				// Simulate a racing deleter removing the held row between
				// the key scan and the blob phase.
				_ = gdb.Exec("DELETE FROM messages WHERE ext_id = ?", heldExtID)
			},
		}
	})
	gdb = env.gdb
	ctx := context.Background()
	aged := time.Now().UTC().Add(-40 * 24 * time.Hour)

	// The doomed row is processed; the held row is still pending when the
	// scan runs, so only its post-scan disappearance is anomalous.
	doomedKey := refKey1
	require.NoError(t, env.store.Put(ctx, doomedKey, []byte("doomed payload")))
	seedRetentionRow(t, env, seedRow{
		extID:     "t6-orphan-doomed",
		typ:       "Mms",
		content:   `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + doomedKey + `"}]}`,
		state:     "Processed",
		createdAt: aged,
		phone:     retentionPhone,
	})

	heldKey := refKey2
	require.NoError(t, env.store.Put(ctx, heldKey, []byte("held payload")))
	seedRetentionRow(t, env, seedRow{
		extID:     heldExtID,
		typ:       "Mms",
		content:   `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + heldKey + `"}]}`,
		state:     "Pending",
		createdAt: aged,
		phone:     retentionPhone,
	})

	svc := messages.NewRetentionService(env.repo, env.store, env.logger)
	rows, err := svc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 1, rows, "only the doomed row belongs to the delete")

	// Both blobs are gone: the doomed one normally, the held one through
	// the orphan-signal path while its key was still known.
	require.NoFileExists(t, filepath.Join(env.root, filepath.FromSlash(doomedKey)))
	require.NoFileExists(t, filepath.Join(env.root, filepath.FromSlash(heldKey)))
	require.False(t, rowExists(t, env, heldExtID))

	var named bool
	for _, entry := range env.logs.FilterMessageSnippet("attachment blob orphan signal").All() {
		if key, ok := entry.ContextMap()["storage_key"].(string); ok && key == heldKey {
			named = true
		}
	}
	require.True(t, named, "the orphan signal must name the key")
}

// TestStorageKeysBeforeListsHeldAndDoomedRows pins the scan behind the
// orphan signal: every aged marked row is listed with the state it had,
// including the pending rows the delete that follows will not touch - a
// pending row that transitions mid-run is exactly the race that used to
// orphan its blob without a log. Fresh rows and inline rows stay out.
func TestStorageKeysBeforeListsHeldAndDoomedRows(t *testing.T) {
	t.Parallel()

	env := newRetentionEnv(t, nil)
	ctx := context.Background()
	aged := time.Now().UTC().Add(-40 * 24 * time.Hour)
	cutoff := time.Now().UTC().Add(-30 * 24 * time.Hour)

	refFor := func(key string) string {
		return `{"text":"ref","attachments":[{"contentType":"image/png","name":"pic.png","storageKey":"` + key + `"}]}`
	}

	seedRetentionRow(t, env, seedRow{
		extID: "t6-keys-doomed", typ: "Mms", content: refFor(refKey1),
		state: "Processed", createdAt: aged, phone: retentionPhone,
	})
	seedRetentionRow(t, env, seedRow{
		extID: "t6-keys-held", typ: "Mms", content: refFor(refKey2),
		state: "Pending", createdAt: aged, phone: retentionPhone,
	})
	seedRetentionRow(t, env, seedRow{
		extID: "t6-keys-fresh", typ: "Mms", content: refFor(refKey1),
		state: "Processed", createdAt: time.Now().UTC(), phone: retentionPhone,
	})
	seedRetentionRow(t, env, seedRow{
		extID: "t6-keys-inline", typ: "Mms",
		content: `{"subject":"s","attachments":[{"contentType":"image/png","name":"pic.png","data":"AAAA"}]}`,
		state:   "Processed", createdAt: aged, phone: retentionPhone,
	})

	byRow, unparsable, err := env.repo.StorageKeysBeforeForTest(ctx, cutoff)
	require.NoError(t, err)
	require.Empty(t, unparsable)
	require.Len(t, byRow, 2, "only aged marked rows are listed")

	byExtID := make(map[string]messages.StorageKeysForTest, len(byRow))
	for _, row := range byRow {
		byExtID[row.ExtID] = row
	}

	doomed, ok := byExtID["t6-keys-doomed"]
	require.True(t, ok, "the processed row must be listed as doomed")
	require.Equal(t, "Processed", doomed.State)
	require.Equal(t, []string{refKey1}, doomed.Keys)

	held, ok := byExtID["t6-keys-held"]
	require.True(t, ok, "the pending row must be listed as held")
	require.Equal(t, "Pending", held.State)
	require.Equal(t, []string{refKey2}, held.Keys)
}
