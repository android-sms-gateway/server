package inbox_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/permissions"
	inboxsvc "github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/android-sms-gateway/server/internal/storage"
	"github.com/gofiber/fiber/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// The forced blob-write failure carries the two detail classes that must
// never reach a client: a filesystem root path and a storage endpoint.
const (
	forcedPutPath     = "/srv/sms-gateway-data/blobs"
	forcedPutEndpoint = "minio.internal:9000"
	forcedPutError    = "put " + forcedPutPath + "/inbox/1/1: connection refused" +
		" posting to http://" + forcedPutEndpoint + "/bucket"
)

// failingPutStore fails every blob write with forcedPutError so a test can
// reproduce the upload-path Put failure; all other operations delegate.
type failingPutStore struct {
	inner storage.Store
}

func (s *failingPutStore) Put(context.Context, string, []byte) error {
	return errors.New(forcedPutError)
}

func (s *failingPutStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.inner.Open(ctx, key)
}

func (s *failingPutStore) Delete(ctx context.Context, key string) error {
	return s.inner.Delete(ctx, key)
}

func (s *failingPutStore) Stat(ctx context.Context, key string) (storage.Stat, error) {
	return s.inner.Stat(ctx, key)
}

func (s *failingPutStore) List(ctx context.Context, fn func(storage.ObjectInfo) error) error {
	return s.inner.List(ctx, fn)
}

// TestMobileUploadPutFailureIsGeneric500 pins the one generic-mapped path:
// a blob-store write failure on upload answers 500 with a generic body that
// discloses no filesystem path and no storage endpoint, while the full
// error detail is carried by the server log. The mapping lives in the
// shared inbox errorHandler; the handler only wraps the operation name.
func TestMobileUploadPutFailureIsGeneric500(t *testing.T) {
	t.Parallel()

	db := openInboxTestDB(t)

	inner, err := storage.NewFS(t.TempDir())
	require.NoError(t, err)

	repo := inboxsvc.NewRepository(db)
	logCore, logs := observer.New(zap.ErrorLevel)
	logger := zap.New(logCore)
	svc := inboxsvc.NewService(
		inboxsvc.Config{InlineMaxBytes: inlineMax},
		nil,
		repo,
		&failingPutStore{inner: inner},
		logger,
	)

	app := newScopedApp(t, svc, []string{permissions.ScopeAll}, logger)
	env := &attachmentEnv{app: app}

	// Above the inline threshold, so the upload takes the blob-store path
	// and the forced Put failure surfaces after the row insert.
	payload := string(makePayload(int(inlineMax) + 1))
	status, raw := postUpload(t, env, "msg-put-fail", payload)

	require.Equal(t, fiber.StatusInternalServerError, status, "body: %s", raw)
	require.JSONEq(t, `{"message":"failed to handle inbox request"}`, string(raw))
	require.NotContains(t, string(raw), forcedPutPath, "filesystem root path leaked to the client")
	require.NotContains(t, string(raw), forcedPutEndpoint, "storage endpoint leaked to the client")

	entries := logs.FilterMessage("failed to handle inbox request").All()
	require.Len(t, entries, 1, "the full error must reach the server log")
	require.Contains(t, fmt.Sprint(entries[0].ContextMap()["error"]), forcedPutError)
	require.Equal(t, testUserID, entries[0].ContextMap()["user_id"], "failure log must name the user")
	require.Equal(t, testDeviceID, entries[0].ContextMap()["device_id"], "failure log must name the device")
}

// TestMobileUploadOverInlineLimit413 pins the disabled-store cap on the wire:
// with no blob store configured, an attachment one byte over the inline
// limit answers 413 with the wrapped detail and inserts nothing, while a
// payload exactly at the limit is accepted inline.
func TestMobileUploadOverInlineLimit413(t *testing.T) {
	t.Parallel()

	db := openInboxTestDB(t)
	repo := inboxsvc.NewRepository(db)
	svc := inboxsvc.NewService(
		inboxsvc.Config{InlineMaxBytes: inlineMax},
		nil,
		repo,
		storage.NewDisabledStore(storage.NewMetrics(prometheus.NewRegistry())),
		zap.NewNop(),
	)

	app := newScopedApp(t, svc, []string{permissions.ScopeAll}, zap.NewNop())
	env := &attachmentEnv{app: app}

	over := string(makePayload(int(inlineMax) + 1))
	status, raw := postUpload(t, env, "msg-too-large", over)

	require.Equal(t, fiber.StatusRequestEntityTooLarge, status, "body: %s", raw)
	wantMsg := fmt.Sprintf(
		"failed to insert inbox messages: inbox attachment exceeds the inline size limit: "+
			"part 1 is %d bytes, limit %d bytes",
		inlineMax+1, inlineMax,
	)
	require.JSONEq(t, fmt.Sprintf(`{"message":%q}`, wantMsg), string(raw))

	var msgCount int64
	require.NoError(t, db.Table("inbox").Count(&msgCount).Error)
	require.Equal(t, int64(0), msgCount, "the 413 batch must insert nothing")

	atLimit := string(makePayload(int(inlineMax)))
	status, raw = postUpload(t, env, "msg-at-limit", atLimit)
	require.Equal(t, fiber.StatusCreated, status, "body: %s", raw)

	var attRow struct {
		StorageKey *string
	}
	require.NoError(t, db.Table("inbox_attachments").Select("storage_key").Scan(&attRow).Error)
	require.Nil(t, attRow.StorageKey, "accepted payload must stay inline with no store configured")
}
