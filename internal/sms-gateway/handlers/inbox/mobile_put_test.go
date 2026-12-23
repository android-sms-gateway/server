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
// error detail is carried by the server log (same precedent as the
// integrity path's "failed to get attachment").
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
	require.JSONEq(t, `{"message":"failed to insert inbox messages"}`, string(raw))
	require.NotContains(t, string(raw), forcedPutPath, "filesystem root path leaked to the client")
	require.NotContains(t, string(raw), forcedPutEndpoint, "storage endpoint leaked to the client")

	entries := logs.FilterMessage("failed to insert inbox messages").All()
	require.Len(t, entries, 1, "the full error must reach the server log")
	require.Contains(t, fmt.Sprint(entries[0].ContextMap()["error"]), forcedPutError)
}
