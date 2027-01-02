package inbox_test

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
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	testDeviceID  = "dev-test-0000000001"
	testDeviceID2 = "dev-test-0000000002"
	testUserID    = "user-test-1"
	otherUserID   = "user-test-2"

	// inlineMax is the threshold under test; boundary cases use it instead of
	// the production default so the payloads stay small.
	inlineMax = int64(1024)

	// The blob counters moved to the storage decorator, so the consumer-side
	// assertions read the storage series.
	metricPuts  = "sms_storage_puts_total"
	metricGets  = "sms_storage_gets_total"
	metricBytes = "sms_storage_bytes_total"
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
);
CREATE INDEX idx_inbox_device_received ON inbox (device_id, received_at);
CREATE INDEX idx_inbox_received ON inbox (received_at);`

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

type testEnv struct {
	svc        *inbox.Service
	cleanupSvc *inbox.CleanupService
	repo       *inbox.Repository
	db         *gorm.DB
	root       string
	reg        *prometheus.Registry
	store      storage.Store
	logger     *zap.Logger
	logs       *observer.ObservedLogs
}

// flakyStore fails every blob write on demand so a test can reproduce a Put
// that breaks after the row insert.
type flakyStore struct {
	inner    storage.Store
	failPuts bool
}

func (f *flakyStore) Put(ctx context.Context, key string, data []byte) error {
	if f.failPuts {
		return errors.New("forced blob write failure")
	}
	return f.inner.Put(ctx, key, data)
}

func (f *flakyStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return f.inner.Open(ctx, key)
}

func (f *flakyStore) Delete(ctx context.Context, key string) error {
	return f.inner.Delete(ctx, key)
}

func (f *flakyStore) Stat(ctx context.Context, key string) (storage.Stat, error) {
	return f.inner.Stat(ctx, key)
}

func (f *flakyStore) List(ctx context.Context, fn func(storage.ObjectInfo) error) error {
	return f.inner.List(ctx, fn)
}

// failingDeleteStore fails the first failDeletes blob deletions and then
// delegates to the wrapped store, so a test can pin both the orphan signal
// and the immediate retry.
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

func (f *failingDeleteStore) List(ctx context.Context, fn func(storage.ObjectInfo) error) error {
	return f.inner.List(ctx, fn)
}

func newTestEnv(t *testing.T) *testEnv {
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
	require.NoError(t,
		db.Exec(`INSERT INTO devices (id, user_id) VALUES (?, ?)`, testDeviceID, testUserID).Error,
	)

	root := t.TempDir()
	reg := prometheus.NewRegistry()
	store, err := storage.NewStore(
		storage.Config{URL: "file://" + root},
		storage.NewMetrics(reg),
	)
	require.NoError(t, err)

	// WarnLevel so ambiguity warnings (and errors) are both observable.
	logCore, logs := observer.New(zap.WarnLevel)
	logger := zap.New(logCore)

	repo := inbox.NewRepository(db)
	svc := inbox.NewService(
		inbox.Config{InlineMaxBytes: inlineMax},
		nil,
		repo,
		store,
		logger,
	)

	return &testEnv{
		svc:        svc,
		cleanupSvc: inbox.NewCleanupService(repo, store, logger),
		repo:       repo,
		db:         db,
		root:       root,
		reg:        reg,
		store:      store,
		logger:     logger,
		logs:       logs,
	}
}

func testMessage(extID string, createdAt time.Time, atts ...inbox.AttachmentInput) inbox.MessageInput {
	return inbox.MessageInput{
		MessageBody: inbox.MessageBody{
			ExtID:       extID,
			Type:        inbox.MessageTypeMmsDownloaded,
			Sender:      "+79990001234",
			Content:     "encrypted",
			IsEncrypted: true,
			CreatedAt:   createdAt,
		},
		Attachments: atts,
	}
}

// part builds an attachment whose payload size decides the split: the
// service externalizes it when the size is strictly above the threshold.
func part(size int) inbox.AttachmentInput {
	payload := makePayload(size)
	return inbox.AttachmentInput{
		AttachmentBase: inbox.AttachmentBase{
			PartID:      1,
			ContentType: "image/jpeg",
			Name:        "part001",
		},
		Data: payload,
	}
}

func makePayload(size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = 'A'
	}
	return payload
}

func countRows(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()

	var n int64
	require.NoError(t, db.Table(table).Count(&n).Error)
	return n
}

func messageIDByExtID(t *testing.T, db *gorm.DB, extID string) uint64 {
	t.Helper()

	var id uint64
	require.NoError(t, db.Table("inbox").Where("ext_id = ?", extID).Select("id").Scan(&id).Error)
	require.NotZero(t, id, "message %q not found", extID)
	return id
}

func countBlobs(t *testing.T, root string) int {
	t.Helper()

	n := 0
	require.NoError(t, filepath.WalkDir(root, func(_ string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() {
			n++
		}
		return nil
	}))
	return n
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

// TestInsertBatchExternalStoresBlobAndLinksRow pins the split for a payload
// strictly above the threshold: the row keeps a NULL data column, gains the
// storage key only after the blob was written, and the blob exists on disk.
func TestInsertBatchExternalStoresBlobAndLinksRow(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()
	payload := makePayload(int(inlineMax) + 1)

	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-ext", time.Now().UTC(), part(len(payload))),
	}))

	msgID := messageIDByExtID(t, env.db, "msg-ext")

	var row struct {
		Data       []byte
		StorageKey *string
		Size       *int64
	}
	require.NoError(t, env.db.Table("inbox_attachments").
		Where("message_id = ?", msgID).
		Select("data", "storage_key", "size").
		Scan(&row).Error)
	require.Nil(t, row.Data, "external row must keep data NULL")
	require.NotNil(t, row.StorageKey)
	require.Equal(t, storage.Key(msgID, 1), *row.StorageKey)
	require.FileExists(t, filepath.Join(env.root, filepath.FromSlash(*row.StorageKey)))
	require.NotNil(t, row.Size, "link UPDATE records the payload length")
	require.Equal(t, int64(len(payload)), *row.Size, "external size == len of stored payload")

	att, err := env.svc.GetAttachment(ctx, testUserID, "msg-ext", 1)
	require.NoError(t, err)
	require.NotNil(t, att.Reader, "external attachment always carries a reader")
	require.Equal(t, int64(len(payload)), att.StreamSize, "external stream size comes from the server-owned row size")
	t.Cleanup(func() { _ = att.Reader.Close() })

	got, err := io.ReadAll(att.Reader)
	require.NoError(t, err)
	require.Equal(t, payload, got)
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricPuts), 0)
	require.InDelta(t, float64(len(payload)), counterValue(t, env.reg, metricBytes), 0)
	require.InDelta(t, 1.0, counterValue(t, env.reg, metricGets), 0)
}

// TestGetAttachmentExternalNullSizeFramesUnknown pins the fallback for an
// external row whose size column is NULL (legacy dev row / future phase-1 row):
// the blob is still served byte-exact, but StreamSize stays -1 so the caller
// streams chunked rather than framing an unknown Content-Length.
func TestGetAttachmentExternalNullSizeFramesUnknown(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()
	payload := makePayload(int(inlineMax) + 1)

	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-null-size", time.Now().UTC(), part(len(payload))),
	}))
	msgID := messageIDByExtID(t, env.db, "msg-null-size")
	require.NoError(t, env.db.Exec(
		"UPDATE inbox_attachments SET size = NULL WHERE message_id = ? AND part_id = 1", msgID,
	).Error)

	att, err := env.svc.GetAttachment(ctx, testUserID, "msg-null-size", 1)
	require.NoError(t, err)
	require.NotNil(t, att.Reader)
	require.Equal(t, int64(-1), att.StreamSize, "NULL size leaves the length unknown")
	t.Cleanup(func() { _ = att.Reader.Close() })

	got, err := io.ReadAll(att.Reader)
	require.NoError(t, err)
	require.Equal(t, payload, got)
}

// TestInsertBatchNoStoreConfiguredStaysInline pins the backward-compatibility
// contract: with no blob store configured, a payload at the inline limit
// stays in the database row - an instance upgraded without storage settings
// stores attachments exactly as before.
func TestInsertBatchNoStoreConfiguredStaysInline(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()

	// Swap in the disabled store the no-settings graph would provide. The
	// limit is raised above the payload so the hard cap does not fire - this
	// test pins the at/below-cap inline path, not the rejection.
	payload := makePayload(int(inlineMax) + 4096)
	env.svc = inbox.NewService(
		inbox.Config{InlineMaxBytes: int64(len(payload))},
		nil,
		env.repo,
		storage.NewDisabledStore(storage.NewMetrics(prometheus.NewRegistry())),
		env.logger,
	)

	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-off", time.Now().UTC(), part(len(payload))),
	}))

	msgID := messageIDByExtID(t, env.db, "msg-off")

	var row struct {
		Data       []byte
		StorageKey *string
		Size       *int64
	}
	require.NoError(t, env.db.Table("inbox_attachments").
		Where("message_id = ?", msgID).
		Select("data", "storage_key", "size").
		Scan(&row).Error)
	require.Equal(t, payload, row.Data, "unconfigured store: payload must stay inline")
	require.Nil(t, row.StorageKey, "unconfigured store: no storage key may be linked")
	require.NotNil(t, row.Size)
	require.Equal(t, int64(len(payload)), *row.Size)
	require.Zero(t, countBlobs(t, env.root), "unconfigured store: nothing may reach the blob backend")

	att, err := env.svc.GetAttachment(ctx, testUserID, "msg-off", 1)
	require.NoError(t, err)
	require.NotNil(t, att.Reader)
	require.Equal(t, int64(len(payload)), att.StreamSize, "inline stream size is the exact payload length")
	got, readErr := io.ReadAll(att.Reader)
	require.NoError(t, readErr)
	require.Equal(t, payload, got)
}

// TestInsertBatchNoStoreOverLimitRejected pins the hard cap: with no blob
// store configured, a payload strictly above the inline limit rejects the
// batch and nothing is inserted - no rows, no blobs.
func TestInsertBatchNoStoreOverLimitRejected(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()

	env.svc = inbox.NewService(
		inbox.Config{InlineMaxBytes: inlineMax},
		nil,
		env.repo,
		storage.NewDisabledStore(storage.NewMetrics(prometheus.NewRegistry())),
		env.logger,
	)

	payload := makePayload(int(inlineMax) + 1)
	err := env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-cap", time.Now().UTC(), part(len(payload))),
	})
	require.ErrorIs(t, err, inbox.ErrAttachmentTooLarge)
	require.Equal(t, int64(0), countRows(t, env.db, "inbox"), "rejected batch must insert no messages")
	require.Equal(t, int64(0), countRows(t, env.db, "inbox_attachments"), "rejected batch must insert no attachments")
	require.Zero(t, countBlobs(t, env.root))
}

// TestInsertBatchNoStoreOverLimitRejectsWholeBatch pins batch atomicity of
// the cap: one over-limit attachment - in a later message or a later part -
// rejects its whole batch, including messages that would have been accepted
// on their own.
func TestInsertBatchNoStoreOverLimitRejectsWholeBatch(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()

	env.svc = inbox.NewService(
		inbox.Config{InlineMaxBytes: inlineMax},
		nil,
		env.repo,
		storage.NewDisabledStore(storage.NewMetrics(prometheus.NewRegistry())),
		env.logger,
	)

	over := part(int(inlineMax) + 1)
	over.PartID = 2
	msgs := []inbox.MessageInput{
		testMessage("msg-ok", time.Now().UTC(), part(16)),
		testMessage("msg-over", time.Now().UTC(), over),
	}
	err := env.svc.InsertBatch(ctx, testDeviceID, msgs)
	require.ErrorIs(t, err, inbox.ErrAttachmentTooLarge)
	require.Equal(t, int64(0), countRows(t, env.db, "inbox"), "the fitting message must not be inserted either")
	require.Equal(t, int64(0), countRows(t, env.db, "inbox_attachments"))

	// Same rule within one message: a fitting first part does not save a
	// batch whose second part is over the cap.
	msgs = []inbox.MessageInput{
		testMessage("msg-mixed", time.Now().UTC(), part(16), over),
	}
	err = env.svc.InsertBatch(ctx, testDeviceID, msgs)
	require.ErrorIs(t, err, inbox.ErrAttachmentTooLarge)
	require.Equal(t, int64(0), countRows(t, env.db, "inbox"))
	require.Equal(t, int64(0), countRows(t, env.db, "inbox_attachments"))
}

// seedSecondDevice registers a second device under the test user plus a
// device owned by another user, for cross-device lookup cases. Callers
// seed the same ext_id on both devices explicitly.
func seedSecondDevice(t *testing.T, env *testEnv) {
	t.Helper()
	require.NoError(t, env.db.Exec(
		`INSERT INTO devices (id, user_id) VALUES (?, ?)`, testDeviceID2, testUserID,
	).Error)
	require.NoError(t, env.db.Exec(
		`INSERT INTO devices (id, user_id) VALUES (?, ?)`, "dev-test-0000000003", otherUserID,
	).Error)
}

// labeledPart builds a small inline attachment with caller-chosen partID
// and payload, so two devices can be told apart by content.
func labeledPart(partID int64, payload string) inbox.AttachmentInput {
	return inbox.AttachmentInput{
		AttachmentBase: inbox.AttachmentBase{
			PartID:      partID,
			ContentType: "image/jpeg",
			Name:        "part",
		},
		Data: []byte(payload),
	}
}

func readAttachment(t *testing.T, env *testEnv, userID string, partID int64) []byte {
	extID := "msg-shared"
	t.Helper()
	att, err := env.svc.GetAttachment(context.Background(), userID, extID, partID)
	require.NoError(t, err)
	require.NotNil(t, att.Reader)
	t.Cleanup(func() { _ = att.Reader.Close() })
	got, err := io.ReadAll(att.Reader)
	require.NoError(t, err)
	return got
}

// TestGetAttachmentSameExtIDAcrossDevices pins the PR #491 regression: the
// same MMS (same ext_id) uploaded from two handsets with disjoint partIds.
// A download must resolve the part from the row that actually carries it,
// not the first inbox row for the user.
func TestGetAttachmentSameExtIDAcrossDevices(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	seedSecondDevice(t, env)
	ctx := context.Background()
	now := time.Now().UTC()

	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-shared", now, labeledPart(1, "dev1-part1")),
	}))
	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID2, []inbox.MessageInput{
		testMessage("msg-shared", now, labeledPart(7, "dev2-part7")),
	}))

	require.Equal(t, []byte("dev1-part1"), readAttachment(t, env, testUserID, 1))
	require.Equal(t, []byte("dev2-part7"), readAttachment(t, env, testUserID, 7),
		"part existing only on the second handset must resolve, not 404")

	require.Zero(t, env.logs.FilterMessage("ambiguous attachment part across devices; serving lowest message id").Len(),
		"disjoint parts are unambiguous and must not warn")
}

// TestGetAttachmentUnknownPartSameExtID pins that a partId absent from
// every device row for the ext_id is still ErrNotFound.
func TestGetAttachmentUnknownPartSameExtID(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	seedSecondDevice(t, env)
	ctx := context.Background()
	now := time.Now().UTC()

	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-shared", now, labeledPart(1, "dev1-part1")),
	}))
	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID2, []inbox.MessageInput{
		testMessage("msg-shared", now, labeledPart(7, "dev2-part7")),
	}))

	_, err := env.svc.GetAttachment(ctx, testUserID, "msg-shared", 99)
	require.ErrorIs(t, err, inbox.ErrNotFound)
}

// TestGetAttachmentOverlappingPartIDDeterministic pins the accepted
// option-A limitation: same partId on both handsets resolves to the
// lowest inbox row id, deterministically.
func TestGetAttachmentOverlappingPartIDDeterministic(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	seedSecondDevice(t, env)
	ctx := context.Background()
	now := time.Now().UTC()

	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-shared", now, labeledPart(1, "dev1-part1")),
	}))
	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID2, []inbox.MessageInput{
		testMessage("msg-shared", now, labeledPart(1, "dev2-part1")),
	}))

	require.Equal(t, []byte("dev1-part1"), readAttachment(t, env, testUserID, 1),
		"first-inserted (lowest id) row wins deterministically under option A")

	filtered := env.logs.FilterMessage("ambiguous attachment part across devices; serving lowest message id")
	require.Equal(t, 1, filtered.Len(), "overlapping partId must warn exactly once")
	entry := filtered.All()[0]
	require.Equal(t, zapcore.WarnLevel, entry.Level)
	require.Equal(t, "msg-shared", entry.ContextMap()["ext_id"])
	require.Equal(t, int64(1), entry.ContextMap()["part_id"])
	require.Equal(t, int64(2), entry.ContextMap()["candidates"])
}

// TestGetAttachmentCrossUserSameExtIDNotServed pins ownership: a part that
// exists only on another user's device is never served.
func TestGetAttachmentCrossUserSameExtIDNotServed(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	seedSecondDevice(t, env)
	ctx := context.Background()
	now := time.Now().UTC()

	require.NoError(t, env.svc.InsertBatch(ctx, "dev-test-0000000003", []inbox.MessageInput{
		testMessage("msg-shared", now, labeledPart(7, "other-part7")),
	}))

	_, err := env.svc.GetAttachment(ctx, testUserID, "msg-shared", 7)
	require.ErrorIs(t, err, inbox.ErrNotFound)

	require.Equal(t, []byte("other-part7"), readAttachment(t, env, otherUserID, 7),
		"owner still resolves its own part")
}

// TestInsertBatchInlineStaysInline pins that a payload exactly at the
// threshold stays inline: data set, storage key NULL, no blob on disk.
func TestInsertBatchInlineStaysInline(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()
	payload := makePayload(int(inlineMax))

	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-inl", time.Now().UTC(), part(len(payload))),
	}))

	msgID := messageIDByExtID(t, env.db, "msg-inl")

	var row struct {
		Data       []byte
		StorageKey *string
		Size       *int64
	}
	require.NoError(t, env.db.Table("inbox_attachments").
		Where("message_id = ?", msgID).
		Select("data", "storage_key", "size").
		Scan(&row).Error)
	require.Equal(t, payload, row.Data)
	require.Nil(t, row.StorageKey)
	require.NotNil(t, row.Size, "inline row derives its size from the payload")
	require.Equal(t, int64(len(payload)), *row.Size, "inline size == len(Data)")
	require.Zero(t, countBlobs(t, env.root))

	att, err := env.svc.GetAttachment(ctx, testUserID, "msg-inl", 1)
	require.NoError(t, err)
	require.NotNil(t, att.Reader, "inline attachment always carries a reader")
	require.Equal(
		t,
		int64(len(payload)),
		att.StreamSize,
		"inline stream size is the exact payload length",
	)
	require.InDelta(
		t,
		0.0,
		counterValue(t, env.reg, metricGets),
		0,
		"inline attachment must not open the blob store",
	)

	got, err := io.ReadAll(att.Reader)
	require.NoError(t, err)
	require.Equal(t, payload, got)
	require.InDelta(t, 0.0, counterValue(t, env.reg, metricPuts), 0)
}

// TestGetAttachmentBlobMissingReturnsIntegrityError pins that a keyed row
// whose blob is gone surfaces ErrBlobMissing and is reported by an error log
// naming the key instead of serving an empty body.
func TestGetAttachmentBlobMissingReturnsIntegrityError(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()
	payload := makePayload(int(inlineMax) + 1)

	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-gone", time.Now().UTC(), part(len(payload))),
	}))

	msgID := messageIDByExtID(t, env.db, "msg-gone")
	blobPath := filepath.Join(env.root, filepath.FromSlash(storage.Key(msgID, 1)))
	require.FileExists(t, blobPath)
	require.NoError(t, os.Remove(blobPath))

	_, err := env.svc.GetAttachment(ctx, testUserID, "msg-gone", 1)
	require.ErrorIs(t, err, inbox.ErrBlobMissing)
	require.Equal(t, 1, env.logs.FilterMessage("attachment blob missing").Len())
}

// TestGetAttachmentUnlinkedRowReturnsIntegrityError pins that a row with
// neither inline data nor a storage key (an interrupted write) is an
// integrity failure reported by an error log, never an empty success.
func TestGetAttachmentUnlinkedRowReturnsIntegrityError(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()

	ids, err := env.repo.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-half", time.Now().UTC(), inbox.AttachmentInput{
			AttachmentBase: inbox.AttachmentBase{
				PartID:      1,
				ContentType: "image/jpeg",
				Name:        "part001",
			},
		}),
	})
	require.NoError(t, err)
	require.Len(t, ids, 1)
	require.NotZero(t, ids[0])

	_, err = env.svc.GetAttachment(ctx, testUserID, "msg-half", 1)
	require.ErrorIs(t, err, inbox.ErrBlobMissing)
	require.Equal(t, 1, env.logs.FilterMessage("attachment row has no payload").Len())
}

// TestCleanupDeletesRowsAndBlobs pins the retention counterpart: aged rows
// and their external blobs are removed, fresh rows and blobs survive, and
// inline rows are removed without any blob involvement.
func TestCleanupDeletesRowsAndBlobs(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()
	aged := time.Now().UTC().Add(-40 * 24 * time.Hour)
	fresh := time.Now().UTC()

	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-aged-ext", aged, part(int(inlineMax)+1)),
	}))
	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-aged-inl", aged, part(8)),
	}))
	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-fresh-ext", fresh, part(int(inlineMax)+1)),
	}))

	agedMsgID := messageIDByExtID(t, env.db, "msg-aged-ext")
	agedKey := filepath.Join(env.root, filepath.FromSlash(storage.Key(agedMsgID, 1)))
	require.FileExists(t, agedKey)
	require.Equal(t, 2, countBlobs(t, env.root))
	require.Equal(t, int64(3), countRows(t, env.db, "inbox"))

	rows, err := env.cleanupSvc.Cleanup(ctx, fresh.Add(-30*24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(2), rows, "aged external + aged inline rows")

	require.Equal(t, int64(1), countRows(t, env.db, "inbox"))
	require.Equal(t, int64(1), countRows(t, env.db, "inbox_attachments"))
	require.NoFileExists(t, agedKey, "cascade alone must not leak the blob")
	require.Equal(t, 1, countBlobs(t, env.root), "fresh external blob survives")
}

// TestRePostHealsRowLeftUnlinkedByFailedPut pins the chosen repair semantics
// for a blob write that fails after the row insert: the broken row is never
// servable as an empty attachment (it reports ErrBlobMissing), and re-POSTing
// the same batch heals it - the row gains its storage key and the payload
// becomes readable - instead of being skipped forever by the duplicate-key
// guard. Healing is preferred over rolling the insert back because the row is
// already committed and reachable.
func TestRePostHealsRowLeftUnlinkedByFailedPut(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()
	flaky := &flakyStore{inner: env.store}
	svc := inbox.NewService(
		inbox.Config{InlineMaxBytes: inlineMax},
		nil,
		env.repo,
		flaky,
		zap.NewNop(),
	)

	payload := makePayload(int(inlineMax) + 1)
	msg := testMessage("msg-heal", time.Now().UTC(), part(len(payload)))

	flaky.failPuts = true
	require.Error(
		t,
		svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{msg}),
		"a failed blob write must surface as an error",
	)

	msgID := messageIDByExtID(t, env.db, "msg-heal")
	broken := struct {
		Data       []byte
		StorageKey *string
		Size       *int64
	}{}
	require.NoError(t, env.db.Table("inbox_attachments").
		Where("message_id = ?", msgID).
		Select("data", "storage_key", "size").
		Scan(&broken).Error)
	require.Nil(t, broken.Data, "broken row keeps data NULL")
	require.Nil(t, broken.StorageKey, "broken row keeps storage_key NULL")
	require.Nil(t, broken.Size, "external insert carries NULL size (no payload in hand yet)")

	_, err := svc.GetAttachment(ctx, testUserID, "msg-heal", 1)
	require.ErrorIs(
		t,
		err,
		inbox.ErrBlobMissing,
		"a broken row must not be servable as an empty attachment",
	)

	flaky.failPuts = false
	require.NoError(
		t,
		svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{msg}),
		"re-POST must heal the broken row",
	)

	healed := struct {
		Data       []byte
		StorageKey *string
		Size       *int64
	}{}
	require.NoError(t, env.db.Table("inbox_attachments").
		Where("message_id = ?", msgID).
		Select("data", "storage_key", "size").
		Scan(&healed).Error)
	require.Nil(t, healed.Data, "healed row stays external")
	require.NotNil(t, healed.StorageKey, "healed row gains its storage key")
	require.Equal(t, storage.Key(msgID, 1), *healed.StorageKey)
	require.NotNil(t, healed.Size, "heal re-sets size from the payload")
	require.Equal(t, int64(len(payload)), *healed.Size, "healed size == len(payload)")
	require.FileExists(t, filepath.Join(env.root, filepath.FromSlash(*healed.StorageKey)))
	require.Equal(t, 1, countBlobs(t, env.root))

	att, err := svc.GetAttachment(ctx, testUserID, "msg-heal", 1)
	require.NoError(t, err)
	require.NotNil(t, att.Reader, "healed attachment is served from the blob store")
	require.Equal(t, int64(len(payload)), att.StreamSize, "healed external row frames its server-owned size")
	t.Cleanup(func() { _ = att.Reader.Close() })
	got, err := io.ReadAll(att.Reader)
	require.NoError(t, err)
	require.Equal(t, payload, got)
}

// TestCleanupCountsFailedBlobDeletes pins the observability of the rows-first
// cleanup order: when the store refuses to delete, the row is already gone,
// the orphaned blob stays on disk, and the error log naming the key plus the
// returned error make that orphan visible to the GC sweep.
func TestCleanupCountsFailedBlobDeletes(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()
	store := &failingDeleteStore{inner: env.store, failDeletes: -1}
	cleanupSvc := inbox.NewCleanupService(inbox.NewRepository(env.db), store, env.logger)

	aged := time.Now().UTC().Add(-40 * 24 * time.Hour)
	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-orphan", aged, part(int(inlineMax)+1)),
	}))
	msgID := messageIDByExtID(t, env.db, "msg-orphan")
	blobPath := filepath.Join(env.root, filepath.FromSlash(storage.Key(msgID, 1)))
	require.FileExists(t, blobPath)

	rows, err := cleanupSvc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.Error(t, err)
	require.Contains(t, err.Error(), storage.Key(msgID, 1))
	require.Equal(t, int64(1), rows)
	require.Equal(t, int64(0), countRows(t, env.db, "inbox"))
	require.FileExists(t, blobPath, "the failed delete leaves an orphan for the GC sweep")
	require.Equal(t, 1, env.logs.FilterMessage("failed to delete attachment blob").Len())
}

// TestCleanupRetriesFailedBlobDeleteOnce pins the best-effort immediate retry:
// a delete that fails once and then succeeds leaves no orphan and logs no
// failure, so only a persistently failing key is reported.
func TestCleanupRetriesFailedBlobDeleteOnce(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	ctx := context.Background()
	store := &failingDeleteStore{inner: env.store, failDeletes: 1}
	cleanupSvc := inbox.NewCleanupService(inbox.NewRepository(env.db), store, env.logger)

	aged := time.Now().UTC().Add(-40 * 24 * time.Hour)
	require.NoError(t, env.svc.InsertBatch(ctx, testDeviceID, []inbox.MessageInput{
		testMessage("msg-retry", aged, part(int(inlineMax)+1)),
	}))
	msgID := messageIDByExtID(t, env.db, "msg-retry")
	blobPath := filepath.Join(env.root, filepath.FromSlash(storage.Key(msgID, 1)))
	require.FileExists(t, blobPath)

	rows, err := cleanupSvc.Cleanup(ctx, time.Now().UTC().Add(-30*24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, int64(1), rows)
	require.Equal(t, 2, store.calls, "the first failure must be retried once")
	require.NoFileExists(t, blobPath, "the retry must remove the blob")
	require.Zero(t, env.logs.FilterMessage("failed to delete attachment blob").Len())
}
