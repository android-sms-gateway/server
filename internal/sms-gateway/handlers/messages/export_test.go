package messages

import (
	"github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/devices"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/messages"
	"github.com/go-playground/validator/v10"
	"go.uber.org/zap"
)

// NewThirdPartyControllerForTest builds the controller with explicit
// dependencies for the external surface tests.
func NewThirdPartyControllerForTest(
	messagesSvc *messages.Service,
	devicesSvc *devices.Service,
	inboxSvc *inbox.Service,
	logger *zap.Logger,
	validate *validator.Validate,
) *ThirdPartyController {
	return NewThirdPartyController(thirdPartyControllerParams{
		MessagesSvc: messagesSvc,
		DevicesSvc:  devicesSvc,
		InboxSvc:    inboxSvc,
		Validator:   validate,
		Logger:      logger,
	})
}

// NewMobileControllerForTest builds the mobile controller with explicit
// dependencies for the external surface tests.
func NewMobileControllerForTest(
	messagesSvc *messages.Service,
	logger *zap.Logger,
	validate *validator.Validate,
) *MobileController {
	return NewMobileController(mobileControllerParams{
		MessagesSvc: messagesSvc,
		Validator:   validate,
		Logger:      logger,
	})
}
