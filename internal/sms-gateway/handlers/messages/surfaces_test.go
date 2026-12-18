package messages_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	appcache "github.com/android-sms-gateway/server/internal/sms-gateway/cache"
	msghandlers "github.com/android-sms-gateway/server/internal/sms-gateway/handlers/messages"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/deviceauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/permissions"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/userauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/db"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/messages"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/sse"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/go-core-fx/cachefx"
	"github.com/go-core-fx/pubsubfx/pubsub"
	"github.com/go-playground/validator/v10"
	"github.com/gofiber/fiber/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	testPhone = "+79991234567"

	// inlineMax is the threshold under test; boundary cases use it instead of
	// the production default so the payloads stay small.
	inlineMax = int64(1024)

	// twoMegabytes pins the large-payload round trip from the plan.
	twoMegabytes = 2 << 20
)

const schemaDDL = `CREATE TABLE devices (
	created_at datetime,
	updated_at datetime,
	deleted_at datetime,
	id text PRIMARY KEY,
	name text,
	auth_token text NOT NULL,
	push_token text,
	push_token_type text,
	last_seen datetime NOT NULL,
	user_id text NOT NULL,
	sim_cards text,
	public_key text,
	key_version integer,
	state text NOT NULL DEFAULT 'Active'
);
CREATE TABLE messages (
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

// The harness is built once per test binary: the services register their
// Prometheus counters on the default registry, so a second fx graph would
// panic on duplicate registration. Tests stay isolated by using their own
// user and device scope inside the shared database.
type harness struct {
	svc  *messages.Service
	db   *gorm.DB
	root string
	cfg  messages.Config
	logs *observer.ObservedLogs
}

var (
	sharedHarness *harness
	scopeSeq      atomic.Uint64
	deviceSeq     atomic.Uint64
)

func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "sms-gateway-message-surfaces")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create blob root: %v\n", err)
		os.Exit(1)
	}

	sharedHarness, err = buildHarness(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to build harness: %v\n", err)
		os.RemoveAll(root)
		os.Exit(1)
	}

	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}

func buildHarness(root string) (*harness, error) {
	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, fmt.Errorf("failed to reach database handle: %w", err)
	}
	sqlDB.SetMaxOpenConns(1)
	if fkErr := gdb.Exec("PRAGMA foreign_keys = ON").Error; fkErr != nil {
		return nil, fmt.Errorf("failed to enable foreign keys: %w", fkErr)
	}
	if schemaErr := gdb.Exec(schemaDDL).Error; schemaErr != nil {
		return nil, fmt.Errorf("failed to create schema: %w", schemaErr)
	}

	logCore, logs := observer.New(zap.ErrorLevel)
	logger := zap.New(logCore)

	cfg := messages.Config{
		HashingInterval:   time.Minute,
		CacheTTL:          time.Minute,
		ListCountCacheTTL: 0,
		InlineMaxBytes:    inlineMax,
		Queue:             messages.QueueConfig{},
	}

	var svc *messages.Service
	app := fx.New(
		events.Module(),
		messages.Module(),
		appcache.Module(),
		cachefx.Module(),
		fx.Supply(cfg),
		fx.Supply(cachefx.Config{URL: "memory://"}),
		fx.Supply(storage.Config{URL: "file://" + root}),
		fx.Supply(gdb),
		fx.Supply(logger),
		fx.Provide(func() *storage.Metrics { return storage.NewMetrics(prometheus.NewRegistry()) }),
		fx.Provide(storage.NewStore),
		fx.Provide(func() *devices.Service { return nil }),
		fx.Provide(func() *sse.Service { return nil }),
		fx.Provide(func() *push.Service { return nil }),
		fx.Provide(func() pubsub.PubSub { return pubsub.NewMemory() }),
		fx.Provide(func() db.IDGen {
			return func() string { return fmt.Sprintf("id-%021d", scopeSeq.Add(1)) }
		}),
		fx.Populate(&svc),
	)
	if appErr := app.Err(); appErr != nil {
		return nil, fmt.Errorf("failed to build services: %w", appErr)
	}

	return &harness{svc: svc, db: gdb, root: root, cfg: cfg, logs: logs}, nil
}

// testScope owns one user and one device inside the shared database, so
// parallel tests never see each other's messages.
type testScope struct {
	userID string
	device devices.Device
	devSvc *devices.Service
	app    *fiber.App
}

func newTestScope(t *testing.T) *testScope {
	t.Helper()

	userID := fmt.Sprintf("user-%03d", scopeSeq.Add(1))
	idGen := func() string { return fmt.Sprintf("dev-%018d", deviceSeq.Add(1)) }
	devSvc := devices.NewService(devices.Config{}, devices.NewRepository(sharedHarness.db), idGen, zap.NewNop())

	device, err := devSvc.Insert(t.Context(), userID, devices.DeviceInfo{})
	require.NoError(t, err)

	return &testScope{
		userID: userID,
		device: *device,
		devSvc: devSvc,
		app:    newScopedApp(t, *device, userID, devSvc),
	}
}

func newScopedApp(t *testing.T, device devices.Device, userID string, devSvc *devices.Service) *fiber.App {
	t.Helper()

	app := fiber.New(fiber.Config{
		// Mirrors go-infra-fx/http errorHandler ({"message": err.Error()}).
		ErrorHandler: func(c *fiber.Ctx, err error) error {
			code := fiber.StatusInternalServerError
			if fiberErr, ok := errors.AsType[*fiber.Error](err); ok {
				code = fiberErr.Code
			}
			return c.Status(code).JSON(&fiber.Map{"message": err.Error()})
		},
	})

	app.Use(func(c *fiber.Ctx) error {
		permissions.SetScopes(c, []string{permissions.ScopeAll})
		userauth.SetUserID(c, userID)
		c.Locals(deviceauth.LocalsDevice, device)
		return c.Next()
	})

	validate := validator.New()
	thirdParty := msghandlers.NewThirdPartyControllerForTest(sharedHarness.svc, devSvc, nil, zap.NewNop(), validate)
	thirdParty.Register(app.Group("/3rdparty/v1/messages"))

	mobile := msghandlers.NewMobileControllerForTest(sharedHarness.svc, zap.NewNop(), validate)
	mobile.Register(app.Group("/mobile/v1/message"))

	return app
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

type mmsAttachment struct {
	ContentType string `json:"contentType"`
	Data        string `json:"data"`
}

type mmsPayload struct {
	Subject     string          `json:"subject"`
	Attachments []mmsAttachment `json:"attachments"`
}

type postBody struct {
	ID           string     `json:"id"`
	PhoneNumbers []string   `json:"phoneNumbers"`
	MmsMessage   mmsPayload `json:"mmsMessage"`
}

// mmsState is the MMS slice of every serving response: MessageState,
// GetMessageResponse and MobileMessage all carry the same mmsMessage key.
type mmsState struct {
	State      string `json:"state"`
	MmsMessage *struct {
		Attachments []struct {
			Data string `json:"data"`
		} `json:"attachments"`
	} `json:"mmsMessage"`
}

func doReq(t *testing.T, app *fiber.App, method, target, body string) (int, []byte) {
	t.Helper()

	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := app.Test(req, 30000)
	require.NoError(t, err)
	defer resp.Body.Close()

	payload, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, payload
}

func postMMS(t *testing.T, scope *testScope, extID, data string) (int, []byte) {
	t.Helper()

	body, err := json.Marshal(postBody{
		ID:           extID,
		PhoneNumbers: []string{testPhone},
		MmsMessage: mmsPayload{
			Subject: "subject",
			Attachments: []mmsAttachment{
				{ContentType: "image/png", Data: data},
			},
		},
	})
	require.NoError(t, err)

	return doReq(t, scope.app, http.MethodPost, "/3rdparty/v1/messages?skipPhoneValidation=true", string(body))
}

func parseState(t *testing.T, body []byte) mmsState {
	t.Helper()

	state := mmsState{}
	require.NoError(t, json.Unmarshal(body, &state))
	require.NotNil(t, state.MmsMessage)
	require.Len(t, state.MmsMessage.Attachments, 1)

	return state
}

func parseStates(t *testing.T, body []byte) []mmsState {
	t.Helper()

	states := []mmsState{}
	require.NoError(t, json.Unmarshal(body, &states))
	require.NotEmpty(t, states)
	for i := range states {
		require.NotNil(t, states[i].MmsMessage)
		require.Len(t, states[i].MmsMessage.Attachments, 1)
	}

	return states
}

func nextExtID() string {
	return fmt.Sprintf("m%020d", scopeSeq.Add(1))
}

// seedMessage inserts a content row directly, the way a row written by an
// earlier release (inline refs) or by the write path (storage refs) looks in
// the database.
func seedMessage(t *testing.T, scope *testScope, extID, content string) {
	t.Helper()

	require.NoError(t, sharedHarness.db.Exec(
		`INSERT INTO messages (user_id, device_id, ext_id, type, content, state, with_delivery_report, priority, is_hashed, is_encrypted)
		 VALUES (?, ?, ?, 'Mms', ?, 'Pending', 1, 0, 0, 0)`,
		scope.userID,
		scope.device.ID,
		extID,
		content,
	).Error)
}

func contentOf(t *testing.T, extID string) string {
	t.Helper()

	var content string
	require.NoError(
		t,
		sharedHarness.db.Raw("SELECT content FROM messages WHERE ext_id = ?", extID).Scan(&content).Error,
	)

	return content
}

func TestServingSurfacesByteIdentical(t *testing.T) {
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

			scope := newTestScope(t)
			payload := wireString(tc.size)
			extID := nextExtID()

			// POST /3rdparty/v1/messages -> 202 with the state payload.
			status, body := postMMS(t, scope, extID, payload)
			require.Equal(t, fiber.StatusAccepted, status)
			require.Equal(t, payload, parseState(t, body).MmsMessage.Attachments[0].Data)
			require.NotContains(t, string(body), "storageKey")

			// The content row matches the threshold split.
			content := contentOf(t, extID)
			if tc.external {
				require.Contains(t, content, `"storageKey":"out/`)
				require.NotContains(t, content, payload)
			} else {
				require.NotContains(t, content, "storageKey")
				require.Contains(t, content, payload)
			}

			// GET /3rdparty/v1/messages/{id}
			status, body = doReq(t, scope.app, http.MethodGet, "/3rdparty/v1/messages/"+extID, "")
			require.Equal(t, fiber.StatusOK, status)
			require.Equal(t, payload, parseState(t, body).MmsMessage.Attachments[0].Data)
			require.NotContains(t, string(body), "storageKey")

			// GET /3rdparty/v1/messages?includeContent=true
			status, body = doReq(t, scope.app, http.MethodGet, "/3rdparty/v1/messages?includeContent=true", "")
			require.Equal(t, fiber.StatusOK, status)
			states := parseStates(t, body)
			require.Len(t, states, 1)
			require.Equal(t, payload, states[0].MmsMessage.Attachments[0].Data)
			require.NotContains(t, string(body), "storageKey")

			// GET /mobile/v1/message
			status, body = doReq(t, scope.app, http.MethodGet, "/mobile/v1/message", "")
			require.Equal(t, fiber.StatusOK, status)
			mobileStates := parseStates(t, body)
			require.Len(t, mobileStates, 1)
			require.Equal(t, payload, mobileStates[0].MmsMessage.Attachments[0].Data)
			require.NotContains(t, string(body), "storageKey")

			// DELETE /3rdparty/v1/messages/{id} returns the state too.
			status, body = doReq(t, scope.app, http.MethodDelete, "/3rdparty/v1/messages/"+extID, "")
			require.Equal(t, fiber.StatusOK, status)
			require.Equal(t, payload, parseState(t, body).MmsMessage.Attachments[0].Data)
			require.NotContains(t, string(body), "storageKey")
		})
	}
}

func TestBlobMissingServes500NeverPartial(t *testing.T) {
	t.Parallel()

	scope := newTestScope(t)
	extID := nextExtID()
	// A ref row whose blob was never written (or was swept): the key is
	// server-shaped and points at nothing.
	key := fmt.Sprintf("out/%032x/0", scopeSeq.Add(1))
	seedMessage(
		t,
		scope,
		extID,
		`{"subject":"subject","attachments":[{"contentType":"image/png","storageKey":"`+key+`"}]}`,
	)

	before := sharedHarness.logs.FilterMessageSnippet("attachment blob missing").Len()

	// GET /3rdparty/v1/messages/{id}
	status, body := doReq(t, scope.app, http.MethodGet, "/3rdparty/v1/messages/"+extID, "")
	require.Equal(t, fiber.StatusInternalServerError, status)
	require.NotContains(t, string(body), "mmsMessage")
	require.NotContains(t, string(body), "storageKey")

	// GET /3rdparty/v1/messages?includeContent=true
	status, body = doReq(t, scope.app, http.MethodGet, "/3rdparty/v1/messages?includeContent=true", "")
	require.Equal(t, fiber.StatusInternalServerError, status)
	require.NotContains(t, string(body), "mmsMessage")

	// GET /mobile/v1/message - the batch read tolerates the unreadable
	// row: it is skipped and logged, so the list succeeds empty instead
	// of failing the request.
	status, body = doReq(t, scope.app, http.MethodGet, "/mobile/v1/message", "")
	require.Equal(t, fiber.StatusOK, status)
	require.Equal(t, "[]", strings.TrimSpace(string(body)))

	require.Greater(
		t,
		sharedHarness.logs.FilterMessageSnippet("attachment blob missing").Len(),
		before,
		"blob-missing reads must log an error",
	)
}

func TestLegacyInlineRowServedByteIdentical(t *testing.T) {
	t.Parallel()

	scope := newTestScope(t)
	// Legacy rows predate the inline threshold: even a large payload lives
	// inline in the content column.
	payload := wireString(twoMegabytes)
	extID := nextExtID()
	legacy := `{"subject":"hello","attachments":[{"contentType":"image/png","name":"pic.png","data":"` + payload + `"}]}`
	seedMessage(t, scope, extID, legacy)

	status, body := doReq(t, scope.app, http.MethodGet, "/3rdparty/v1/messages/"+extID, "")
	require.Equal(t, fiber.StatusOK, status)
	require.Equal(t, payload, parseState(t, body).MmsMessage.Attachments[0].Data)
	require.NotContains(t, string(body), "storageKey")

	status, body = doReq(t, scope.app, http.MethodGet, "/3rdparty/v1/messages?includeContent=true", "")
	require.Equal(t, fiber.StatusOK, status)
	states := parseStates(t, body)
	require.Len(t, states, 1)
	require.Equal(t, payload, states[0].MmsMessage.Attachments[0].Data)

	status, body = doReq(t, scope.app, http.MethodGet, "/mobile/v1/message", "")
	require.Equal(t, fiber.StatusOK, status)
	mobileStates := parseStates(t, body)
	require.Len(t, mobileStates, 1)
	require.Equal(t, payload, mobileStates[0].MmsMessage.Attachments[0].Data)

	// Reading never rewrites the stored row.
	require.Equal(t, legacy, contentOf(t, extID))
}

func TestStatePatchThenReadBackByteIdentical(t *testing.T) {
	t.Parallel()

	scope := newTestScope(t)
	payload := wireString(int(inlineMax) + 1)
	extID := nextExtID()

	status, _ := postMMS(t, scope, extID, payload)
	require.Equal(t, fiber.StatusAccepted, status)

	patch, err := json.Marshal([]map[string]any{
		{
			"id":    extID,
			"state": "Processed",
			"recipients": []map[string]string{
				{"phoneNumber": testPhone, "state": "Processed"},
			},
			"states": map[string]string{"Processed": time.Now().UTC().Format(time.RFC3339)},
		},
	})
	require.NoError(t, err)

	status, _ = doReq(t, scope.app, http.MethodPatch, "/mobile/v1/message", string(patch))
	require.Equal(t, fiber.StatusNoContent, status)

	// The readback goes through the state cache the patch filled, so it must
	// carry the rehydrated payload rather than the stored ref.
	status, body := doReq(t, scope.app, http.MethodGet, "/3rdparty/v1/messages/"+extID, "")
	require.Equal(t, fiber.StatusOK, status)
	state := parseState(t, body)
	require.Equal(t, "Processed", state.State)
	require.Equal(t, payload, state.MmsMessage.Attachments[0].Data)
	require.NotContains(t, string(body), "storageKey")
}

// patchBody builds one mobile PATCH item with the recipients and states the
// request validator requires.
func patchBody(t *testing.T, extID string) string {
	t.Helper()

	patch, err := json.Marshal([]map[string]any{
		{
			"id":    extID,
			"state": "Processed",
			"recipients": []map[string]string{
				{"phoneNumber": testPhone, "state": "Processed"},
			},
			"states": map[string]string{"Processed": time.Now().UTC().Format(time.RFC3339)},
		},
	})
	require.NoError(t, err)

	return string(patch)
}

// TestPatchPersistsStateDespiteMissingBlob pins PATCH truthfulness for the
// blob-missing case: the transition lands even though the attachment blob is
// gone, so the 204 the handler returns always means the state advanced.
func TestPatchPersistsStateDespiteMissingBlob(t *testing.T) {
	t.Parallel()

	scope := newTestScope(t)
	extID := nextExtID()
	key := fmt.Sprintf("out/%032x/0", scopeSeq.Add(1))
	seedMessage(
		t,
		scope,
		extID,
		`{"subject":"subject","attachments":[{"contentType":"image/png","storageKey":"`+key+`"}]}`,
	)

	status, _ := doReq(t, scope.app, http.MethodPatch, "/mobile/v1/message", patchBody(t, extID))
	require.Equal(t, fiber.StatusNoContent, status)

	var state string
	require.NoError(t, sharedHarness.db.
		Raw("SELECT state FROM messages WHERE ext_id = ?", extID).
		Scan(&state).Error)
	require.Equal(t, "Processed", state, "204 must mean the state transition persisted")
}

// TestPatchReturns500WhenStateUpdateFails pins PATCH truthfulness: when the
// state transition does not land, the handler surfaces the failure instead
// of reporting success with 204.
func TestPatchReturns500WhenStateUpdateFails(t *testing.T) {
	t.Parallel()

	scope := newTestScope(t)
	extID := nextExtID()
	seedMessage(t, scope, extID, `{"subject":"s","attachments":[{"contentType":"image/png","data":"AAAA"}]}`)

	// Force the state UPDATE to fail for exactly this row.
	trigger := "trg_patch_fail_" + extID
	require.NoError(t, sharedHarness.db.Exec(
		`CREATE TRIGGER `+trigger+` BEFORE UPDATE ON messages
		 WHEN NEW.ext_id = '`+extID+`' AND NEW.state = 'Processed'
		 BEGIN SELECT RAISE(ABORT, 'forced state update failure'); END`,
	).Error)
	t.Cleanup(func() {
		_ = sharedHarness.db.Exec("DROP TRIGGER IF EXISTS " + trigger)
	})

	status, body := doReq(t, scope.app, http.MethodPatch, "/mobile/v1/message", patchBody(t, extID))
	require.Equal(t, fiber.StatusInternalServerError, status)
	require.Contains(t, string(body), "forced state update failure")

	var state string
	require.NoError(t, sharedHarness.db.
		Raw("SELECT state FROM messages WHERE ext_id = ?", extID).
		Scan(&state).Error)
	require.Equal(t, "Pending", state, "a failed transition must not be reported as success")
}
