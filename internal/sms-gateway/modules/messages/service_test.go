package messages_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/messages"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/sse"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/go-core-fx/cachefx"
	cacheImpl "github.com/go-core-fx/cachefx/cache"
	"github.com/go-core-fx/pubsubfx/pubsub"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	testDeviceID = "dev-test-0000000001"
	testUserID   = "user-test-1"
	testPhone    = "+79991234567"

	// inlineMax is the threshold under test; boundary cases use it instead of
	// the production default so the payloads stay small.
	inlineMax = int64(1024)

	// twoMegabytes pins the large-payload round trip from the plan.
	twoMegabytes = 2 << 20

	// refContentMaxLen bounds the content row when the payload lives in the
	// blob store: the ref JSON is metadata only.
	refContentMaxLen = 512
)

const messagesDDL = `CREATE TABLE messages (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	user_id TEXT NOT NULL,
	device_id TEXT NOT NULL,
	ext_id TEXT NOT NULL,
	type TEXT NOT NULL DEFAULT 'Text',
	content TEXT NOT NULL,
	state TEXT NOT NULL DEFAULT 'Pending',
	valid_until DATETIME,
	schedule_at DATETIME,
	sim_number INTEGER,
	with_delivery_report INTEGER NOT NULL DEFAULT 0,
	priority INTEGER NOT NULL DEFAULT 0,
	is_hashed INTEGER NOT NULL DEFAULT 0,
	is_encrypted INTEGER NOT NULL DEFAULT 0,
	created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
	deleted_at DATETIME
);
CREATE UNIQUE INDEX unq_messages_id_device ON messages (ext_id, device_id);
CREATE TABLE message_recipients (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	message_id INTEGER NOT NULL,
	phone_number TEXT NOT NULL,
	state TEXT NOT NULL DEFAULT 'Pending',
	error TEXT,
	CONSTRAINT unq_message_recipients_message_id_phone_number UNIQUE (message_id, phone_number)
);
CREATE TABLE message_states (
	id INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
	message_id INTEGER NOT NULL,
	state TEXT NOT NULL,
	updated_at DATETIME NOT NULL,
	CONSTRAINT unq_message_states_message_id_state UNIQUE (message_id, state)
);`

// The messages service shares Prometheus counters that register on the
// default registry, so the test binary builds them exactly once.
var messagesMetrics = messages.NewMetricsForTest()

var (
	eventsOnce  sync.Once
	builtEvents *events.Service
	errEvents   error
)

// sharedEventsService builds the events service exactly once per test
// binary: its counters register on the default Prometheus registry. The
// service is only reachable through the fx graph (its metrics constructor
// is package-private), so the module provides them.
func sharedEventsService(t *testing.T) *events.Service {
	t.Helper()

	eventsOnce.Do(func() {
		var svc *events.Service
		app := fx.New(
			events.Module(),
			fx.Supply(zap.NewNop()),
			fx.Provide(func() *devices.Service { return nil }),
			fx.Provide(func() *sse.Service { return nil }),
			fx.Provide(func() *push.Service { return nil }),
			fx.Provide(func() pubsub.PubSub { return pubsub.NewMemory() }),
			fx.Populate(&svc),
		)
		errEvents = app.Err()
		builtEvents = svc
	})
	require.NoError(t, errEvents)

	return builtEvents
}

type testEnv struct {
	svc        *messages.Service
	gdb        *gorm.DB
	root       string
	cfg        messages.Config
	cacheStore cacheImpl.Cache
	logs       *observer.ObservedLogs
}

// failingStore fails every blob write on demand so a test can reproduce a
// Put that breaks before the row insert.
type failingStore struct {
	inner    storage.Store
	failPuts bool
}

func (f *failingStore) Put(ctx context.Context, key string, data []byte) error {
	if f.failPuts {
		return errors.New("forced blob write failure")
	}
	return f.inner.Put(ctx, key, data)
}

func (f *failingStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return f.inner.Open(ctx, key)
}

func (f *failingStore) Delete(ctx context.Context, key string) error {
	return f.inner.Delete(ctx, key)
}

func (f *failingStore) Stat(ctx context.Context, key string) (storage.Stat, error) {
	return f.inner.Stat(ctx, key)
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	return newTestEnvWithStore(t, nil)
}

func newTestEnvWithStore(t *testing.T, wrap func(storage.Store) storage.Store) *testEnv {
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

	factory, err := cachefx.NewFactory(cachefx.Config{URL: "memory://"})
	require.NoError(t, err)
	cacheStore, err := factory.New("messages")
	require.NoError(t, err)

	logCore, logs := observer.New(zap.ErrorLevel)
	logger := zap.New(logCore)

	var idSeq atomic.Uint64
	idGen := func() string { return fmt.Sprintf("id-%021d", idSeq.Add(1)) }

	eventsSvc := sharedEventsService(t)

	cfg := messages.Config{
		HashingInterval:   time.Minute,
		CacheTTL:          time.Minute,
		ListCountCacheTTL: 0,
		InlineMaxBytes:    inlineMax,
		Queue:             messages.QueueConfig{},
	}

	repo := messages.NewRepository(gdb)
	limiter := messages.NewLimiter(cfg.Queue, repo, cacheStore, messagesMetrics, logger)
	stateCache := messages.NewStateCacheForTest(cfg, cacheStore)
	countCache := messages.NewCountCacheForTest(cfg, cacheStore, logger)
	retentionSvc := messages.NewRetentionService(repo, store, logger)
	hashingWorker := messages.NewHashingWorkerForTest(cfg, retentionSvc, logger)

	svc := messages.NewService(
		cfg,
		limiter,
		repo,
		eventsSvc,
		store,
		messagesMetrics,
		stateCache,
		countCache,
		hashingWorker,
		logger,
		idGen,
	)

	return &testEnv{
		svc:        svc,
		gdb:        gdb,
		root:       root,
		cfg:        cfg,
		cacheStore: cacheStore,
		logs:       logs,
	}
}

func testDevice() devices.Device {
	return devices.Device{DeviceInput: devices.DeviceInput{ID: testDeviceID, UserID: testUserID}}
}

// wireString builds a deterministic base64-alphabet string of exactly n
// characters: the inline threshold is defined on the posted wire string.
func wireString(n int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[i%len(alphabet)]
	}
	return string(b)
}

func mmsInput(extID, data string) messages.MessageInput {
	subject := "subject"
	return messages.MessageInput{
		MessageContent: messages.MessageContent{
			MmsContent: &messages.MultimediaContent{
				Subject: &subject,
				Attachments: []smsgateway.MmsAttachment{
					{ContentType: "image/png", Data: data},
				},
			},
		},
		ID:           extID,
		PhoneNumbers: []string{testPhone},
	}
}

// storageKeyOf extracts the single storage key of a ref-shaped content row.
func storageKeyOf(t *testing.T, content string) string {
	t.Helper()

	var record struct {
		Attachments []struct {
			StorageKey string `json:"storageKey"`
		} `json:"attachments"`
	}
	require.NoError(t, json.Unmarshal([]byte(content), &record))
	require.Len(t, record.Attachments, 1)
	require.NotEmpty(t, record.Attachments[0].StorageKey)

	return record.Attachments[0].StorageKey
}

// blobFiles lists every file stored under the blob-store root.
func blobFiles(t *testing.T, root string) []string {
	t.Helper()

	var files []string
	require.NoError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			files = append(files, path)
		}
		return nil
	}))

	return files
}

func TestEnqueueExternalizesOverThresholdAttachment(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	payload := wireString(twoMegabytes)
	extID := "ext-external-2mb"

	state, err := env.svc.Enqueue(
		context.Background(),
		testDevice(),
		mmsInput(extID, payload),
		messages.EnqueueOptions{},
	)
	require.NoError(t, err)
	require.NotNil(t, state.MmsContent)
	require.Len(t, state.MmsContent.Attachments, 1)
	require.Equal(t, payload, state.MmsContent.Attachments[0].Data)

	var content string
	require.NoError(t, env.gdb.Raw("SELECT content FROM messages WHERE ext_id = ?", extID).Scan(&content).Error)
	require.Contains(t, content, `"storageKey":"out/`)
	require.NotContains(t, content, payload)
	require.Less(t, len(content), refContentMaxLen)

	key := storageKeyOf(t, content)
	stored, err := os.ReadFile(filepath.Join(env.root, filepath.FromSlash(key)))
	require.NoError(t, err)
	require.Equal(t, payload, string(stored))

	require.Len(t, blobFiles(t, env.root), 1)
}

func TestAtThresholdContentShapeUnchanged(t *testing.T) {
	t.Parallel()

	for _, size := range []int{int(inlineMax) - 1, int(inlineMax)} {
		t.Run(fmt.Sprintf("size-%d", size), func(t *testing.T) {
			t.Parallel()

			env := newTestEnv(t)
			payload := wireString(size)
			extID := fmt.Sprintf("ext-inline-%d", size)
			input := mmsInput(extID, payload)

			state, err := env.svc.Enqueue(context.Background(), testDevice(), input, messages.EnqueueOptions{})
			require.NoError(t, err)
			require.NotNil(t, state.MmsContent)
			require.Equal(t, payload, state.MmsContent.Attachments[0].Data)

			var content string
			require.NoError(t, env.gdb.Raw("SELECT content FROM messages WHERE ext_id = ?", extID).Scan(&content).Error)
			want, err := json.Marshal(input.MmsContent)
			require.NoError(t, err)
			require.Equal(t, string(want), content)
			require.Empty(t, blobFiles(t, env.root))
		})
	}
}

func TestReadSurfacesServePostedBytes(t *testing.T) {
	t.Parallel()

	sizes := []struct {
		name     string
		size     int
		external bool
	}{
		{name: "1B", size: 1, external: false},
		{name: "threshold-1", size: int(inlineMax) - 1, external: false},
		{name: "threshold", size: int(inlineMax), external: false},
		{name: "threshold+1", size: int(inlineMax) + 1, external: true},
		{name: "2MB", size: twoMegabytes, external: true},
	}

	for _, tc := range sizes {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := newTestEnv(t)
			payload := wireString(tc.size)
			extID := "ext-read-" + tc.name
			_, err := env.svc.Enqueue(
				context.Background(),
				testDevice(),
				mmsInput(extID, payload),
				messages.EnqueueOptions{},
			)
			require.NoError(t, err)

			state, err := env.svc.GetState(context.Background(), testUserID, extID)
			require.NoError(t, err)
			require.NotNil(t, state.MmsContent)
			require.Equal(t, payload, state.MmsContent.Attachments[0].Data)

			states, _, err := env.svc.SelectStates(
				context.Background(),
				testUserID,
				messages.SelectFilter{},
				*new(messages.SelectOptions).IncludeContent().IncludeRecipients().IncludeStates(),
			)
			require.NoError(t, err)
			require.Len(t, states, 1)
			require.Equal(t, payload, states[0].MmsContent.Attachments[0].Data)

			pending, err := env.svc.SelectPending(context.Background(), testDeviceID, messages.MessagesOrderLIFO)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, payload, pending[0].MmsContent.Attachments[0].Data)

			var content string
			require.NoError(t, env.gdb.Raw("SELECT content FROM messages WHERE ext_id = ?", extID).Scan(&content).Error)
			if tc.external {
				require.Contains(t, content, `"storageKey":"out/`)
				require.NotContains(t, content, payload)
			} else {
				require.NotContains(t, content, "storageKey")
				require.Contains(t, content, payload)
			}
		})
	}
}

func TestUpdateStateCacheKeepsRehydratedPayload(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	payload := wireString(int(inlineMax) + 1)
	extID := "ext-cache-readback"
	_, err := env.svc.Enqueue(context.Background(), testDevice(), mmsInput(extID, payload), messages.EnqueueOptions{})
	require.NoError(t, err)

	device := testDevice()
	err = env.svc.UpdateState(context.Background(), &device, messages.MessageStateInput{
		ID:    extID,
		State: messages.ProcessingStateProcessed,
		Recipients: []smsgateway.RecipientState{
			{PhoneNumber: testPhone, State: smsgateway.ProcessingStateProcessed},
		},
		States: map[string]time.Time{string(messages.ProcessingStateProcessed): time.Now()},
	})
	require.NoError(t, err)

	// The cached state is the one a later cache hit serves, so it must carry
	// the rehydrated payload rather than the stored ref.
	cached, err := messages.NewStateCacheForTest(env.cfg, env.cacheStore).
		Get(context.Background(), testUserID, extID)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.NotNil(t, cached.MmsContent)
	require.Equal(t, payload, cached.MmsContent.Attachments[0].Data)

	state, err := env.svc.GetState(context.Background(), testUserID, extID)
	require.NoError(t, err)
	require.NotNil(t, state.MmsContent)
	require.Equal(t, payload, state.MmsContent.Attachments[0].Data)
}

func TestLegacyInlineRowServesPostedBytes(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	// Legacy rows predate the inline threshold: even a large payload lives
	// inline in the content column.
	payload := wireString(twoMegabytes)
	extID := "ext-legacy-inline"
	legacy := `{"subject":"hello","attachments":[{"contentType":"image/png","name":"pic.png","data":"` + payload + `"}]}`
	require.NoError(t, env.gdb.Exec(
		`INSERT INTO messages (user_id, device_id, ext_id, type, content, state, with_delivery_report, priority, is_hashed, is_encrypted)
		 VALUES (?, ?, ?, 'Mms', ?, 'Pending', 1, 0, 0, 0)`,
		testUserID,
		testDeviceID,
		extID,
		legacy,
	).Error)

	state, err := env.svc.GetState(context.Background(), testUserID, extID)
	require.NoError(t, err)
	require.NotNil(t, state.MmsContent)
	require.Equal(t, payload, state.MmsContent.Attachments[0].Data)

	states, _, err := env.svc.SelectStates(
		context.Background(),
		testUserID,
		messages.SelectFilter{},
		*new(messages.SelectOptions).IncludeContent().IncludeRecipients().IncludeStates(),
	)
	require.NoError(t, err)
	require.Len(t, states, 1)
	require.Equal(t, payload, states[0].MmsContent.Attachments[0].Data)

	pending, err := env.svc.SelectPending(context.Background(), testDeviceID, messages.MessagesOrderLIFO)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, payload, pending[0].MmsContent.Attachments[0].Data)

	// Reading never rewrites the stored row.
	var content string
	require.NoError(t, env.gdb.Raw("SELECT content FROM messages WHERE ext_id = ?", extID).Scan(&content).Error)
	require.Equal(t, legacy, content)
	require.Empty(t, blobFiles(t, env.root))
}

func TestBlobMissingFailsReadsWithErrorLog(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	payload := wireString(int(inlineMax) + 1)
	extID := "ext-blob-missing"
	_, err := env.svc.Enqueue(context.Background(), testDevice(), mmsInput(extID, payload), messages.EnqueueOptions{})
	require.NoError(t, err)

	for _, file := range blobFiles(t, env.root) {
		require.NoError(t, os.Remove(file))
	}

	// Enqueue cached the rehydrated state, and a cache hit carries the
	// payload without touching the store. Drop it so the read takes the
	// database path the missing blob breaks.
	require.NoError(t, messages.NewStateCacheForTest(env.cfg, env.cacheStore).
		Delete(context.Background(), testUserID, extID))

	_, err = env.svc.GetState(context.Background(), testUserID, extID)
	require.ErrorIs(t, err, messages.ErrBlobMissing)

	_, _, err = env.svc.SelectStates(
		context.Background(),
		testUserID,
		messages.SelectFilter{},
		*new(messages.SelectOptions).IncludeContent(),
	)
	require.ErrorIs(t, err, messages.ErrBlobMissing)

	// The batch read tolerates the unreadable row: it is skipped and
	// logged, so the (single-row) batch comes back empty instead of
	// failing the whole request.
	pending, err := env.svc.SelectPending(context.Background(), testDeviceID, messages.MessagesOrderLIFO)
	require.NoError(t, err)
	require.Empty(t, pending)

	require.NotZero(t, env.logs.FilterMessageSnippet("attachment blob missing").Len())
}

// TestUpdateStatePersistsWhenBlobMissing pins the persist path: a state
// transition is never gated on blob readability. The missing blob must not
// keep the row in Pending, must not put a ref or an empty payload into the
// state cache, and the direct read path must still fail honestly with
// ErrBlobMissing.
func TestUpdateStatePersistsWhenBlobMissing(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	payload := wireString(int(inlineMax) + 1)
	extID := "ext-updatestate-blob-missing"
	_, err := env.svc.Enqueue(
		context.Background(),
		testDevice(),
		mmsInput(extID, payload),
		messages.EnqueueOptions{},
	)
	require.NoError(t, err)

	// Drop the blob and the cache entry Enqueue wrote: the row is left as a
	// pure ref with nothing in the cache.
	for _, file := range blobFiles(t, env.root) {
		require.NoError(t, os.Remove(file))
	}
	require.NoError(t, messages.NewStateCacheForTest(env.cfg, env.cacheStore).
		Delete(context.Background(), testUserID, extID))

	device := testDevice()
	err = env.svc.UpdateState(context.Background(), &device, messages.MessageStateInput{
		ID:    extID,
		State: messages.ProcessingStateProcessed,
		Recipients: []smsgateway.RecipientState{
			{PhoneNumber: testPhone, State: smsgateway.ProcessingStateProcessed},
		},
		States: map[string]time.Time{string(messages.ProcessingStateProcessed): time.Now()},
	})
	require.NoError(t, err, "the state transition must persist regardless of blob readability")

	var state string
	require.NoError(t, env.gdb.
		Raw("SELECT state FROM messages WHERE ext_id = ?", extID).
		Scan(&state).Error)
	require.Equal(t, string(messages.ProcessingStateProcessed), state)

	// The cache must stay empty: a hit may never carry a ref or an empty
	// payload, so the write is skipped when rehydration fails.
	_, err = messages.NewStateCacheForTest(env.cfg, env.cacheStore).
		Get(context.Background(), testUserID, extID)
	require.Error(t, err, "a failed rehydration must not write the cache")

	// The direct read path keeps the honest 500 contract.
	_, err = env.svc.GetState(context.Background(), testUserID, extID)
	require.ErrorIs(t, err, messages.ErrBlobMissing)

	require.NotZero(t, env.logs.FilterMessageSnippet("attachment blob missing").Len())
}

// TestSelectPendingSkipsUnreadableRowAndServesRest pins per-row tolerance:
// one pending row whose blob is gone is skipped with an error log naming it
// (the row stays pending - the log is the signal), the remaining rows are
// served and no error surfaces.
func TestSelectPendingSkipsUnreadableRowAndServesRest(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	poisonExtID := "ext-pending-poison"
	goodExtID := "ext-pending-good"
	goodPayload := wireString(64)

	_, err := env.svc.Enqueue(
		context.Background(),
		testDevice(),
		mmsInput(poisonExtID, wireString(int(inlineMax)+1)),
		messages.EnqueueOptions{},
	)
	require.NoError(t, err)
	_, err = env.svc.Enqueue(
		context.Background(),
		testDevice(),
		mmsInput(goodExtID, goodPayload),
		messages.EnqueueOptions{},
	)
	require.NoError(t, err)

	for _, file := range blobFiles(t, env.root) {
		require.NoError(t, os.Remove(file))
	}

	pending, err := env.svc.SelectPending(context.Background(), testDeviceID, messages.MessagesOrderLIFO)
	require.NoError(t, err, "one unreadable row must not fail the batch")
	require.Len(t, pending, 1)
	require.Equal(t, goodExtID, pending[0].ID)
	require.NotNil(t, pending[0].MmsContent)
	require.Equal(t, goodPayload, pending[0].MmsContent.Attachments[0].Data)

	// The skipped row stays pending: its blob is already gone, the log is
	// the only signal.
	var state string
	require.NoError(t, env.gdb.
		Raw("SELECT state FROM messages WHERE ext_id = ?", poisonExtID).
		Scan(&state).Error)
	require.Equal(t, string(messages.ProcessingStatePending), state)

	require.NotZero(t, env.logs.FilterMessageSnippet("attachment blob missing").Len())

	skipped := env.logs.FilterMessageSnippet("skipping pending message")
	require.NotZero(t, skipped.Len(), "the skipped row must be logged")
	var named bool
	for _, entry := range skipped.All() {
		if id, ok := entry.ContextMap()["id"].(string); ok && id == poisonExtID {
			named = true
		}
	}
	require.True(t, named, "the log must name the skipped ext_id")
}

func TestDomainStateJSONNeverEmitsRefFields(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	payload := wireString(int(inlineMax) + 1)
	extID := "ext-domain-json"
	_, err := env.svc.Enqueue(context.Background(), testDevice(), mmsInput(extID, payload), messages.EnqueueOptions{})
	require.NoError(t, err)

	state, err := env.svc.GetState(context.Background(), testUserID, extID)
	require.NoError(t, err)

	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), "storageKey")
	require.Contains(t, string(encoded), payload)
}

func TestPutFailureRejectsEnqueueWithoutRow(t *testing.T) {
	t.Parallel()

	env := newTestEnvWithStore(t, func(inner storage.Store) storage.Store {
		return &failingStore{inner: inner, failPuts: true}
	})
	payload := wireString(int(inlineMax) + 1)

	_, err := env.svc.Enqueue(
		context.Background(),
		testDevice(),
		mmsInput("ext-put-fail", payload),
		messages.EnqueueOptions{},
	)
	require.Error(t, err)

	var count int64
	require.NoError(t, env.gdb.Raw("SELECT COUNT(*) FROM messages").Scan(&count).Error)
	require.Zero(t, count)
	require.Empty(t, blobFiles(t, env.root))
}

func TestInsertFailureAfterPutLeavesAcceptedOrphan(t *testing.T) {
	t.Parallel()

	env := newTestEnv(t)
	payload := wireString(int(inlineMax) + 1)
	extID := "ext-dup-insert"

	_, err := env.svc.Enqueue(context.Background(), testDevice(), mmsInput(extID, payload), messages.EnqueueOptions{})
	require.NoError(t, err)

	// The second attempt Puts before the duplicate-key insert fails, so its
	// blob is an accepted crash-orphan for the GC sweep. (The duplicate key
	// surfaces as ErrMessageAlreadyExists only on MySQL, where the driver
	// translates it; sqlite reports the raw constraint error.)
	_, err = env.svc.Enqueue(context.Background(), testDevice(), mmsInput(extID, payload), messages.EnqueueOptions{})
	require.Error(t, err)

	require.Len(t, blobFiles(t, env.root), 2)

	var count int64
	require.NoError(t, env.gdb.Raw("SELECT COUNT(*) FROM messages").Scan(&count).Error)
	require.EqualValues(t, 1, count)
}
