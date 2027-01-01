package settings_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/permissions"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/userauth"
	settingshandler "github.com/android-sms-gateway/server/internal/sms-gateway/handlers/settings"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/settings"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/sse"
	"github.com/go-core-fx/pubsubfx/pubsub"
	"github.com/go-playground/validator/v10"
	"github.com/gofiber/fiber/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// sharedEventsSvc is built exactly once per test binary: the events module's
// metrics register on the default prometheus registry, so a second fx app
// in the same process panics on duplicate registration.
var sharedEventsSvc struct {
	once sync.Once
	svc  *events.Service
	err  error
}

func eventsSvcForTest(t *testing.T) *events.Service {
	t.Helper()

	sharedEventsSvc.once.Do(func() {
		ps := pubsub.NewMemory(pubsub.WithBufferSize(64))

		app := fx.New(
			fx.NopLogger,
			fx.Supply(zap.NewNop()),
			fx.Provide(func() pubsub.PubSub { return ps }),
			fx.Supply((*devices.Service)(nil)),
			fx.Supply((*sse.Service)(nil)),
			fx.Supply((*push.Service)(nil)),
			events.Module(),
			fx.Populate(&sharedEventsSvc.svc),
		)
		sharedEventsSvc.err = app.Err()
	})
	require.NoError(t, sharedEventsSvc.err)

	return sharedEventsSvc.svc
}

func newTestApp(t *testing.T, privateMode bool) *fiber.App {
	t.Helper()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)

	require.NoError(t, db.Exec(`CREATE TABLE users (
		created_at datetime,
		updated_at datetime,
		deleted_at datetime,
		id varchar(32) PRIMARY KEY,
		password_hash varchar(72) NOT NULL
	)`).Error)
	// Hand-written: AutoMigrate emits MySQL type:json DDL sqlite rejects.
	require.NoError(t, db.Exec(`CREATE TABLE device_settings (
		created_at datetime,
		updated_at datetime,
		user_id varchar(32) PRIMARY KEY NOT NULL,
		settings json NOT NULL
	)`).Error)

	var controller *settingshandler.ThirdPartyController
	app := fx.New(
		fx.NopLogger,
		fx.Supply(zap.NewNop()),
		fx.Supply(validator.New()),
		fx.Supply(settings.Config{PrivateMode: privateMode}),
		fx.Supply(eventsSvcForTest(t)),
		fx.Supply(db),
		fx.Supply((*devices.Service)(nil)),
		fx.Provide(settings.NewRepository),
		fx.Provide(settings.NewService),
		fx.Provide(settingshandler.NewThirdPartyController),
		fx.Populate(&controller),
	)
	require.NoError(t, app.Err())

	fiberApp := fiber.New(fiber.Config{DisableStartupMessage: true})
	fiberApp.Use(func(c *fiber.Ctx) error {
		permissions.SetScopes(c, []string{permissions.ScopeAll})
		userauth.SetUserID(c, "user-1")

		return c.Next()
	})
	controller.Register(fiberApp.Group("/3rdparty/v1/settings"))

	return fiberApp
}

func settingsRequest(t *testing.T, app *fiber.App, method, body string) *http.Response {
	t.Helper()

	req := httptest.NewRequest(method, "/3rdparty/v1/settings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	res, err := app.Test(req)
	require.NoError(t, err)

	return res
}

func TestSettingsPatch_InvalidPayloadsRejected(t *testing.T) {
	t.Parallel()

	app := newTestApp(t, true)

	tests := []struct {
		name string
		body string
	}{
		{name: "retry_count zero", body: `{"webhooks":{"retry_count":0}}`},
		{name: "malformed json", body: `{"webhooks":`},
		{name: "wrong type", body: `{"webhooks":{"retry_count":"two"}}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			res := settingsRequest(t, app, http.MethodPatch, tc.body)
			require.Equal(t, fiber.StatusBadRequest, res.StatusCode)
		})
	}
}

func TestSettingsPatch_PublicModeRejectsPrivateFields(t *testing.T) {
	t.Parallel()

	app := newTestApp(t, false)

	res := settingsRequest(t, app, http.MethodPatch, `{"webhooks":{"signing_key":"secret"}}`)
	require.Equal(t, fiber.StatusBadRequest, res.StatusCode)

	res = settingsRequest(t, app, http.MethodPut, `{"encryption":{"passphrase":"secret"}}`)
	require.Equal(t, fiber.StatusBadRequest, res.StatusCode)
}

// A duplicate case-variant key set to null must not smuggle a private-only
// value past the public-mode check (struct decoding is case-insensitive,
// the stored map is not).
func TestSettingsPatch_PublicModeRejectsCaseVariantBypass(t *testing.T) {
	t.Parallel()

	app := newTestApp(t, false)

	res := settingsRequest(t, app, http.MethodPatch, `{"webhooks":{"signing_key":"secret","Signing_Key":null}}`)
	require.Equal(t, fiber.StatusBadRequest, res.StatusCode)

	res = settingsRequest(t, app, http.MethodPatch, `{"encryption":{"passphrase":"secret","Passphrase":null}}`)
	require.Equal(t, fiber.StatusBadRequest, res.StatusCode)
}

// gateway.cloud_url / gateway.private_token still carry isdefault in the
// pinned client-go, so BodyParserValidator rejects non-empty values with
// 400 before the service is reached (the service itself would drop them
// via the whitelist — see the module-level test).
func TestSettingsPatch_GatewaySecretsRejectedByValidation(t *testing.T) {
	t.Parallel()

	app := newTestApp(t, true)

	res := settingsRequest(t, app, http.MethodPatch, `{"gateway":{"cloud_url":"https://example.com"}}`)
	require.Equal(t, fiber.StatusBadRequest, res.StatusCode)

	res = settingsRequest(t, app, http.MethodPatch, `{"gateway":{"private_token":"secret"}}`)
	require.Equal(t, fiber.StatusBadRequest, res.StatusCode)
}

func TestSettingsPatch_PrivateModeAcceptsSigningKey(t *testing.T) {
	t.Parallel()

	app := newTestApp(t, true)

	res := settingsRequest(t, app, http.MethodPatch, `{"webhooks":{"signing_key":"secret-key"}}`)
	require.Equal(t, fiber.StatusOK, res.StatusCode)
}

func TestSettingsPatch_PrivateModeAcceptsCaseVariantPayload(t *testing.T) {
	t.Parallel()

	app := newTestApp(t, true)

	res := settingsRequest(t, app, http.MethodPatch, `{"webhooks":{"signing_key":"secret","Signing_Key":null}}`)
	require.Equal(t, fiber.StatusOK, res.StatusCode)
}
