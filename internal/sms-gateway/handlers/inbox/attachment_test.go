package inbox_test

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/inbox"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/deviceauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/permissions"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/userauth"
	inboxsvc "github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/go-playground/validator/v10"
	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

const (
	testDeviceID = "dev-test-0000000001"
	testUserID   = "user-test-1"

	// inlineMax is the threshold under test; boundary cases use it instead of
	// the production default so the payloads stay small.
	inlineMax = int64(1024)
	// twoMegabytes pins the large-payload round trip from the plan.
	twoMegabytes = 2 << 20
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

type attachmentEnv struct {
	app  *fiber.App
	svc  *inboxsvc.Service
	db   *gorm.DB
	root string
	logs *observer.ObservedLogs
}

func newAttachmentEnv(t *testing.T) *attachmentEnv {
	t.Helper()

	db := openInboxTestDB(t)

	root := t.TempDir()
	store, err := storage.NewFS(root)
	require.NoError(t, err)

	repo := inboxsvc.NewRepository(db)
	logCore, logs := observer.New(zap.ErrorLevel)
	svc := inboxsvc.NewService(
		inboxsvc.Config{InlineMaxBytes: inlineMax},
		nil,
		repo,
		store,
		zap.New(logCore),
	)

	return &attachmentEnv{
		app:  newScopedApp(t, svc, []string{permissions.ScopeAll}, zap.NewNop()),
		svc:  svc,
		db:   db,
		root: root,
		logs: logs,
	}
}

// openInboxTestDB opens the in-memory schema the upload handlers run
// against: devices, inbox and attachments tables plus the test device row.
func openInboxTestDB(t *testing.T) *gorm.DB {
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

	return db
}

func newScopedApp(t *testing.T, svc *inboxsvc.Service, scopes []string, logger *zap.Logger) *fiber.App {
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
		permissions.SetScopes(c, scopes)
		userauth.SetUserID(c, testUserID)
		c.Locals(deviceauth.LocalsDevice, devices.Device{
			DeviceInput: devices.DeviceInput{ID: testDeviceID, UserID: testUserID},
		})
		return c.Next()
	})

	validate := validator.New()

	mobile := inbox.NewMobileController(svc, logger, validate)
	mobile.Register(app.Group("/mobile/v1/inbox"))

	thirdParty := inbox.NewThirdPartyController(svc, logger, validate)
	thirdParty.Register(app.Group("/3rdparty/v1/inbox"))

	return app
}

func makePayload(size int) []byte {
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = 'A'
	}
	return payload
}

// uploadBody builds the device upload for a single message with one
// attachment whose payload is the given opaque envelope string.
func uploadBody(extID, payload string) string {
	return `[{"id":"` + extID + `","type":"MMS_DOWNLOADED","sender":"+79990001234",` +
		`"content":"encrypted","isEncrypted":true,"createdAt":"2026-10-21T10:30:00Z",` +
		`"attachments":[{"partId":1,"contentType":"image/jpeg","name":"part001",` +
		`"data":"` + payload + `"}]}]`
}

func postUpload(t *testing.T, env *attachmentEnv, extID, payload string) (int, []byte) {
	t.Helper()

	return postUploadBody(t, env, uploadBody(extID, payload))
}

// postUploadBody posts a raw upload body to the mobile inbox endpoint.
func postUploadBody(t *testing.T, env *attachmentEnv, body string) (int, []byte) {
	t.Helper()

	req := httptest.NewRequest(
		http.MethodPost,
		"/mobile/v1/inbox",
		strings.NewReader(body),
	)
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)

	resp, err := env.app.Test(req, 30000)
	require.NoError(t, err)
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw
}

func getAttachment(t *testing.T, env *attachmentEnv, extID string, partID int) (int, []byte, *http.Response) {
	t.Helper()

	req := httptest.NewRequest(
		http.MethodGet,
		fmt.Sprintf("/3rdparty/v1/inbox/%s/attachments/%d", extID, partID),
		nil,
	)
	resp, err := env.app.Test(req, 30000)
	require.NoError(t, err)
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, raw, resp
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

// TestAttachmentRoundTrip pins the full inbound slice for every boundary
// size: the POST stores the row in the right shape, the GET returns
// byte-identical bytes with the wire framing intact - both inline and
// external payloads keep Content-Length from the server-owned row size -
// and the headers are unchanged.
func TestAttachmentRoundTrip(t *testing.T) {
	t.Parallel()

	cases := []struct {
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

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := newAttachmentEnv(t)
			extID := "msg-" + tc.name
			payload := string(makePayload(tc.size))

			status, raw := postUpload(t, env, extID, payload)
			require.Equal(t, fiber.StatusCreated, status, "body: %s", raw)

			msgID := messageIDByExtID(t, env.db, extID)
			blobPath := filepath.Join(env.root, filepath.FromSlash(storage.Key(msgID, 1)))

			var row struct {
				Data       []byte
				StorageKey *string
				Size       *int64
			}
			require.NoError(t, env.db.Table("inbox_attachments").
				Where("message_id = ?", msgID).
				Select("data", "storage_key", "size").
				Scan(&row).Error)

			if tc.external {
				require.Nil(t, row.Data, "external row must keep data NULL")
				require.NotNil(t, row.StorageKey, "external row must carry the storage key")
				require.Equal(t, storage.Key(msgID, 1), *row.StorageKey)
				require.FileExists(t, blobPath)
				require.NotNil(t, row.Size, "link UPDATE records the payload length")
				require.Equal(t, int64(tc.size), *row.Size, "external size == len(payload)")
			} else {
				require.Equal(t, []byte(payload), row.Data, "inline row keeps the payload")
				require.Nil(t, row.StorageKey, "inline row must not carry a storage key")
				require.NoFileExists(t, blobPath)
				require.NotNil(t, row.Size, "inline row derives its size from the payload")
				require.Equal(t, int64(tc.size), *row.Size, "inline size == len(payload)")
			}

			getStatus, getRaw, getResp := getAttachment(t, env, extID, 1)
			require.Equal(t, fiber.StatusOK, getStatus, "body: %s", getRaw)
			require.Equal(t, []byte(payload), getRaw)
			require.Equal(t, "image/jpeg", getResp.Header.Get("Content-Type"))
			require.Equal(
				t,
				`attachment; filename="part001"`,
				getResp.Header.Get("Content-Disposition"),
			)

			require.Equal(
				t,
				int64(tc.size),
				getResp.ContentLength,
				"payload keeps Content-Length from the server-owned row size",
			)
			require.Empty(
				t,
				getResp.TransferEncoding,
				"payload must not be chunked",
			)
		})
	}
}

// TestAttachmentBlobMissingReturns500 pins that a keyed row whose blob is
// gone answers HTTP 500 with a non-empty error body and is reported by an
// error log naming the key - never a truncated or empty 200.
func TestAttachmentBlobMissingReturns500(t *testing.T) {
	t.Parallel()

	env := newAttachmentEnv(t)
	payload := string(makePayload(int(inlineMax) + 1))

	status, raw := postUpload(t, env, "msg-gone", payload)
	require.Equal(t, fiber.StatusCreated, status, "body: %s", raw)

	msgID := messageIDByExtID(t, env.db, "msg-gone")
	blobPath := filepath.Join(env.root, filepath.FromSlash(storage.Key(msgID, 1)))
	require.FileExists(t, blobPath)
	require.NoError(t, os.Remove(blobPath))

	getStatus, getRaw, _ := getAttachment(t, env, "msg-gone", 1)
	require.Equal(t, fiber.StatusInternalServerError, getStatus)
	require.JSONEq(t, `{"message":"failed to handle inbox request"}`, string(getRaw))
	require.Equal(t, 1, env.logs.FilterMessage("attachment blob missing").Len())
}

// labeledUploadBody builds a device upload with caller-chosen partID.
func labeledUploadBody(extID string, partID int, payload string) string {
	return `[{"id":"` + extID + `","type":"MMS_DOWNLOADED","sender":"+79990001234",` +
		`"content":"encrypted","isEncrypted":true,"createdAt":"2026-10-21T10:30:00Z",` +
		`"attachments":[{"partId":` + strconv.Itoa(partID) + `,"contentType":"image/jpeg","name":"part001",` +
		`"data":"` + payload + `"}]}]`
}

// TestAttachmentSameExtIDTwoDevices pins the PR #491 regression at the
// handler level: same ext_id uploaded from two devices (device 2 via a
// scoped app whose deviceauth/userauth locals it owns), disjoint partIds.
// GET must serve each part from the row that carries it.
func TestAttachmentSameExtIDTwoDevices(t *testing.T) {
	t.Parallel()

	env := newAttachmentEnv(t)
	const device2 = "dev-test-0000000002"
	require.NoError(t, env.db.Exec(
		`INSERT INTO devices (id, user_id) VALUES (?, ?)`, device2, testUserID,
	).Error)

	// Upload as device 1 (default env identity), then as device 2.
	status, raw := postUploadBody(t, env, labeledUploadBody("msg-shared", 1, "dev1-part1"))
	require.Equal(t, fiber.StatusCreated, status, "body: %s", raw)

	app2 := fiber.New(fiber.Config{
		ErrorHandler: func(c *fiber.Ctx, err error) error {
			code := fiber.StatusInternalServerError
			if fiberErr, ok := errors.AsType[*fiber.Error](err); ok {
				code = fiberErr.Code
			}
			return c.Status(code).JSON(&fiber.Map{"message": err.Error()})
		},
	})
	app2.Use(func(c *fiber.Ctx) error {
		permissions.SetScopes(c, []string{permissions.ScopeAll})
		userauth.SetUserID(c, testUserID)
		c.Locals(deviceauth.LocalsDevice, devices.Device{
			DeviceInput: devices.DeviceInput{ID: device2, UserID: testUserID},
		})
		return c.Next()
	})
	validate := validator.New()
	inbox.NewMobileController(env.svc, zap.NewNop(), validate).
		Register(app2.Group("/mobile/v1/inbox"))
	inbox.NewThirdPartyController(env.svc, zap.NewNop(), validate).
		Register(app2.Group("/3rdparty/v1/inbox"))

	req := httptest.NewRequest(
		http.MethodPost,
		"/mobile/v1/inbox",
		strings.NewReader(labeledUploadBody("msg-shared", 7, "dev2-part7")),
	)
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	resp, err := app2.Test(req, 30000)
	require.NoError(t, err)
	defer resp.Body.Close()
	raw, err = io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, fiber.StatusCreated, resp.StatusCode, "body: %s", raw)

	getStatus, getRaw, _ := getAttachment(t, env, "msg-shared", 1)
	require.Equal(t, fiber.StatusOK, getStatus, "body: %s", getRaw)
	require.Equal(t, []byte("dev1-part1"), getRaw)

	getStatus, getRaw, _ = getAttachment(t, env, "msg-shared", 7)
	require.Equal(t, fiber.StatusOK, getStatus, "body: %s", getRaw)
	require.Equal(t, []byte("dev2-part7"), getRaw,
		"part existing only on the second handset must not 404")

	getStatus, _, _ = getAttachment(t, env, "msg-shared", 99)
	require.Equal(t, fiber.StatusNotFound, getStatus)
}

// TestAttachmentUnknownPartIs404 pins that the 404 behavior for an unknown
// part is unchanged.
func TestAttachmentUnknownPartIs404(t *testing.T) {
	t.Parallel()

	env := newAttachmentEnv(t)
	payload := string(makePayload(8))

	status, raw := postUpload(t, env, "msg-404", payload)
	require.Equal(t, fiber.StatusCreated, status, "body: %s", raw)

	getStatus, getRaw, _ := getAttachment(t, env, "msg-404", 99)
	require.Equal(t, fiber.StatusNotFound, getStatus)
	require.JSONEq(
		t,
		`{"message":"failed to get attachment: inbox message not found"}`,
		string(getRaw),
	)
}

// TestAttachmentScopeRequired pins that the read scope is still enforced.
func TestAttachmentScopeRequired(t *testing.T) {
	t.Parallel()

	env := newAttachmentEnv(t)
	app := newScopedApp(t, env.svc, nil, zap.NewNop())

	req := httptest.NewRequest(http.MethodGet, "/3rdparty/v1/inbox/msg-x/attachments/1", nil)
	resp, err := app.Test(req, 30000)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, fiber.StatusForbidden, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.JSONEq(t, `{"message":"scope required: inbox:read"}`, string(body))
}

// TestUploadTwiceIsIdempotent pins the re-POST contract: the same batch
// posted twice yields one row set per (message, part) and exactly one blob.
func TestUploadTwiceIsIdempotent(t *testing.T) {
	t.Parallel()

	env := newAttachmentEnv(t)
	payload := string(makePayload(int(inlineMax) + 1))

	status, raw := postUpload(t, env, "msg-idem", payload)
	require.Equal(t, fiber.StatusCreated, status, "body: %s", raw)

	status, raw = postUpload(t, env, "msg-idem", payload)
	require.Equal(t, fiber.StatusCreated, status, "body: %s", raw)

	require.Equal(t, int64(1), countRows(t, env.db, "inbox"))
	require.Equal(t, int64(1), countRows(t, env.db, "inbox_attachments"))
	require.Equal(t, 1, countBlobs(t, env.root), "one blob per part after a re-POST")

	getStatus, getRaw, _ := getAttachment(t, env, "msg-idem", 1)
	require.Equal(t, fiber.StatusOK, getStatus)
	require.Equal(t, []byte(payload), getRaw)
}

// TestUploadLyingDeclaredSizeStoresActualByteLength pins the lying-device
// wire contract end to end: a body carrying a bogus legacy "size" is
// accepted (the field is unknown to the request DTO and ignored by the
// decoder) and the row stores the byte length of the actual payload -
// inline rows through the model derive, external rows through the link
// UPDATE. The declared number never lands in any column.
func TestUploadLyingDeclaredSizeStoresActualByteLength(t *testing.T) {
	t.Parallel()

	const declaredLie = int64(999999999)

	cases := []struct {
		name     string
		size     int
		external bool
	}{
		{name: "inline", size: 64, external: false},
		{name: "external", size: int(inlineMax) + 1, external: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := newAttachmentEnv(t)
			extID := "msg-lie-" + tc.name
			payload := string(makePayload(tc.size))

			body := strings.Replace(
				uploadBody(extID, payload),
				`"partId":1,`,
				`"partId":1,"size":999999999,`,
				1,
			)
			status, raw := postUploadBody(t, env, body)
			require.Equal(t, fiber.StatusCreated, status, "body: %s", raw)

			msgID := messageIDByExtID(t, env.db, extID)
			var row struct {
				Size *int64
			}
			require.NoError(t, env.db.Table("inbox_attachments").
				Where("message_id = ?", msgID).
				Select("size").
				Scan(&row).Error)
			require.NotNil(t, row.Size, "row size is always server-measured")
			require.Equal(t, int64(tc.size), *row.Size, "row size == len(actual payload)")
			require.NotEqual(t, declaredLie, *row.Size, "declared wire size must never land")
		})
	}
}
