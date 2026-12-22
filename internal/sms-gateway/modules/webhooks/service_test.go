package webhooks_test

import (
	"context"
	"errors"
	"testing"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/webhooks"
)

// TestIsValidWebhookEvent_BothFamiliesAccepted pins the validation gate used by
// Service.Replace (client-go's IsValidWebhookEvent): the legacy sms:* family and
// the new message:* family must both be accepted (owner decision 2026-11-30:
// dual-accept, no data migration of registered rows).
func TestIsValidWebhookEvent_BothFamiliesAccepted(t *testing.T) {
	t.Parallel()

	accepted := []string{
		// legacy family
		"sms:received",
		"sms:data-received",
		"sms:sent",
		"sms:delivered",
		"sms:failed",
		"sms:cancelled",
		"sms:batch:received",
		"sms:batch:data-received",
		// new family
		"message:sent",
		"message:delivered",
		"message:failed",
		"message:cancelled",
		// other supported events
		"system:ping",
		"mms:received",
		"mms:downloaded",
		"mms:batch:received",
		"mms:batch:downloaded",
		"app:started",
	}

	for _, event := range accepted {
		if !smsgateway.IsValidWebhookEvent(event) {
			t.Errorf("IsValidWebhookEvent(%q) = false, want true", event)
		}
	}
}

func TestIsValidWebhookEvent_RejectsInvalid(t *testing.T) {
	t.Parallel()

	rejected := []string{
		"",
		"invalid:event",
		"sms:received ",
		"SMS:RECEIVED",
		"message:sent.",
		"sms",
		"message:",
	}

	for _, event := range rejected {
		if smsgateway.IsValidWebhookEvent(event) {
			t.Errorf("IsValidWebhookEvent(%q) = true, want false", event)
		}
	}
}

// TestServiceReplace_InvalidEventRejectedBeforePersistence proves the server-side
// gate runs before any idgen/repository/deps are touched: a zero-value service
// must reject an unknown event with the validation error chain.
func TestServiceReplace_InvalidEventRejectedBeforePersistence(t *testing.T) {
	t.Parallel()

	svc := webhooks.NewService(webhooks.ServiceParams{})

	err := svc.Replace(context.Background(), "user-1", &smsgateway.Webhook{
		URL:   "https://example.com/hook",
		Event: "invalid:event",
	})
	if err == nil {
		t.Fatal("Replace(invalid event) = nil error, want validation error")
	}
	if !webhooks.IsValidationError(err) {
		t.Errorf("IsValidationError(%v) = false, want true", err)
	}
	if !errors.Is(err, webhooks.ErrInvalidEvent) {
		t.Errorf("errors.Is(%v, ErrInvalidEvent) = false, want true", err)
	}
}
