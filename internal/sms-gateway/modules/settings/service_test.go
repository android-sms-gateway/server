package settings_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/events"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/settings"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/sse"
	"github.com/go-core-fx/pubsubfx/pubsub"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// sharedEvents builds the events service exactly once per test binary: its
// metrics use promauto against the default registry, so a second fx app in
// the same process panics on duplicate registration.
var sharedEvents struct {
	once sync.Once
	svc  *events.Service
	ps   pubsub.PubSub
	err  error
}

func eventsForTest(t *testing.T) (*events.Service, pubsub.PubSub) {
	t.Helper()

	sharedEvents.once.Do(func() {
		ps := pubsub.NewMemory(pubsub.WithBufferSize(64))
		sharedEvents.ps = ps

		var eventsSvc *events.Service
		app := fx.New(
			fx.NopLogger,
			fx.Supply(zap.NewNop()),
			fx.Provide(func() pubsub.PubSub { return ps }),
			fx.Supply((*devices.Service)(nil)),
			fx.Supply((*sse.Service)(nil)),
			fx.Supply((*push.Service)(nil)),
			events.Module(),
			fx.Populate(&eventsSvc),
		)
		if err := app.Err(); err != nil {
			sharedEvents.err = err
			return
		}

		// Deliberately not Start()ed: fx would run events.Run, which
		// consumes our test publications and dereferences the nil
		// devices/sse/push collaborators. Notify() only publishes, so a
		// populated-but-not-started service is sufficient here.
		sharedEvents.svc = eventsSvc
	})
	require.NoError(t, sharedEvents.err)

	return sharedEvents.svc, sharedEvents.ps
}

func newTestService(t *testing.T, privateMode bool) (*settings.Service, *pubsub.Subscription) {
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

	eventsSvc, ps := eventsForTest(t)
	sub, err := ps.Subscribe(context.Background(), "events")
	require.NoError(t, err)
	t.Cleanup(sub.Close)

	svc := settings.NewService(settings.ServiceParams{
		Config:     settings.Config{PrivateMode: privateMode},
		Repository: settings.NewRepository(db),
		EventsSvc:  eventsSvc,
		Logger:     zap.NewNop(),
	})

	return svc, sub
}

// parseBody mirrors what the handler hands the service: the raw JSON map.
func parseBody(t *testing.T, body string) map[string]any {
	t.Helper()

	m := make(map[string]any)
	require.NoError(t, json.Unmarshal([]byte(body), &m))

	return m
}

// receiveSettingsUpdated waits for the SettingsUpdated notification for
// userID. Parallel tests share one events bus, so notifications for other
// users are skipped until the deadline instead of satisfying this assertion.
func receiveSettingsUpdated(t *testing.T, sub *pubsub.Subscription, userID string) {
	t.Helper()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case msg := <-sub.Receive():
			var wrapper struct {
				UserID string `json:"user_id"`
				Event  struct {
					EventType smsgateway.PushEventType `json:"event_type"`
				} `json:"event"`
			}
			require.NoError(t, json.Unmarshal(msg.Data, &wrapper))
			if wrapper.UserID != userID {
				continue
			}
			require.Equal(t, smsgateway.PushSettingsUpdated, wrapper.Event.EventType)
			return
		case <-deadline:
			t.Fatalf("timed out waiting for SettingsUpdated event for user %q", userID)
		}
	}
}

func TestUpdateSettings_PrivateModeAcceptsPrivateFields(t *testing.T) {
	t.Parallel()

	const userID = "user-accepts-private-fields"
	svc, sub := newTestService(t, true)
	body := parseBody(t, `{"webhooks":{"signing_key":"secret-key","retry_count":2}}`)

	updated, err := svc.UpdateSettings(userID, body)
	require.NoError(t, err)

	// response is public-filtered: signing key must not leak
	webhooks, ok := updated["webhooks"].(map[string]any)
	require.True(t, ok, "expected webhooks in response, got %v", updated)
	_, leaked := webhooks["signing_key"]
	require.False(t, leaked, "signing_key leaked into public response: %v", webhooks)

	// persisted and visible via private (mobile) read
	private, err := svc.GetSettings(userID, false)
	require.NoError(t, err)
	privWebhooks, ok := private["webhooks"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "secret-key", privWebhooks["signing_key"])

	// public read hides it
	public, err := svc.GetSettings(userID, true)
	require.NoError(t, err)
	pubWebhooks, ok := public["webhooks"].(map[string]any)
	require.True(t, ok)
	_, leaked = pubWebhooks["signing_key"]
	require.False(t, leaked)

	// SettingsUpdated notification emitted
	receiveSettingsUpdated(t, sub, userID)
}

func TestReplaceSettings_PrivateModeAcceptsPassphrase(t *testing.T) {
	t.Parallel()

	const userID = "user-accepts-passphrase"
	svc, sub := newTestService(t, true)
	body := parseBody(t, `{"encryption":{"passphrase":"secret-pass"},"webhooks":{"signing_key":"k"}}`)

	_, err := svc.ReplaceSettings(userID, body)
	require.NoError(t, err)

	private, err := svc.GetSettings(userID, false)
	require.NoError(t, err)
	enc, ok := private["encryption"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "secret-pass", enc["passphrase"])

	receiveSettingsUpdated(t, sub, userID)
}

func TestUpdateSettings_PublicModeRejectsPrivateFields(t *testing.T) {
	t.Parallel()

	svc, _ := newTestService(t, false)

	body := parseBody(t, `{"webhooks":{"signing_key":"secret"}}`)
	_, err := svc.UpdateSettings("user-1", body)
	require.ErrorIs(t, err, settings.ErrInvalidSettings)

	body = parseBody(t, `{"encryption":{"passphrase":"secret"}}`)
	_, err = svc.ReplaceSettings("user-1", body)
	require.ErrorIs(t, err, settings.ErrInvalidSettings)
}

// A duplicate case-variant key set to null must not hide a real value from
// the public-mode check: Go struct decoding matches keys case-insensitively
// (the later null would win), while the raw map — and thus storage — keeps
// the exact "signing_key"/"passphrase" entries. The check runs on the
// filtered map that gets stored, so these payloads are rejected in public
// mode and accepted in private mode.
func TestUpdateSettings_PublicModeRejectsCaseVariantBypass(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
	}{
		{name: "signing_key", body: `{"webhooks":{"signing_key":"secret","Signing_Key":null}}`},
		{name: "passphrase", body: `{"encryption":{"passphrase":"secret","Passphrase":null}}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			publicSvc, _ := newTestService(t, false)
			_, err := publicSvc.UpdateSettings("user-1", parseBody(t, tc.body))
			require.ErrorIs(t, err, settings.ErrInvalidSettings)

			privateSvc, _ := newTestService(t, true)
			_, err = privateSvc.UpdateSettings("user-1", parseBody(t, tc.body))
			require.NoError(t, err)
		})
	}
}

// gateway.cloud_url and gateway.private_token are not writable settings:
// the service accepts the payload but the whitelist drops them, in both
// modes, while the writable gateway field (notification_channel) persists.
func TestUpdateSettings_GatewaySecretsNotStored(t *testing.T) {
	t.Parallel()

	for _, privateMode := range []bool{false, true} {
		svc, _ := newTestService(t, privateMode)

		body := parseBody(
			t,
			`{"gateway":{"cloud_url":"https://example.com","private_token":"secret","notification_channel":"AUTO"}}`,
		)
		_, err := svc.UpdateSettings("user-1", body)
		require.NoError(t, err)

		stored, err := svc.GetSettings("user-1", false)
		require.NoError(t, err)

		gateway, ok := stored["gateway"].(map[string]any)
		require.True(t, ok, "expected gateway in stored settings, got %v", stored)

		_, hasCloudURL := gateway["cloud_url"]
		require.False(t, hasCloudURL, "cloud_url must not be stored: %v", gateway)

		_, hasPrivateToken := gateway["private_token"]
		require.False(t, hasPrivateToken, "private_token must not be stored: %v", gateway)

		require.Equal(t, "AUTO", gateway["notification_channel"])
	}
}

func TestUpdateSettings_PrivateModeAcceptsOrdinarySettings(t *testing.T) {
	t.Parallel()

	const userID = "user-accepts-ordinary"
	svc, sub := newTestService(t, true)
	body := parseBody(t, `{"webhooks":{"retry_count":3}}`)

	_, err := svc.UpdateSettings(userID, body)
	require.NoError(t, err)

	receiveSettingsUpdated(t, sub, userID)
}
