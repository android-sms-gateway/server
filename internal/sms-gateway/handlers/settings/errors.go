package settings

import (
	"errors"

	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/deviceauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/userauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/settings"
	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"
)

// errorHandler is the single error-mapping middleware for the settings
// controllers: it maps domain sentinels to their HTTP status with the full
// wrapped message, passes fiber errors through untouched, and logs +
// genericizes everything else. Handlers return errors wrapped via
// [fmt.Errorf] and let this middleware own the mapping; request-shape
// failures (BodyParserValidator) are returned as fiber 400s by the handlers
// themselves and pass through here unchanged.
func errorHandler(logger *zap.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		err := c.Next()
		if err == nil {
			return nil
		}

		switch {
		case errors.Is(err, settings.ErrInvalidSettings):
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		case errors.Is(err, settings.ErrInvalidField):
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}

		if fiberError, ok := errors.AsType[*fiber.Error](err); ok {
			return fiberError
		}

		fields := []zap.Field{zap.Error(err)}
		if userID := userauth.GetUserID(c); userID != "" {
			fields = append(fields, zap.String("user_id", userID))
		}
		if device := deviceauth.GetDevice(c); device.ID != "" {
			fields = append(fields, zap.String("device_id", device.ID))
		}
		logger.Error("failed to handle settings request", fields...)
		return fiber.NewError(fiber.StatusInternalServerError, "failed to handle settings request")
	}
}
