package inbox

import (
	"errors"

	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/deviceauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/handlers/middlewares/userauth"
	"github.com/android-sms-gateway/server/internal/sms-gateway/inbox"
	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"
)

// errorHandler is the single error-mapping middleware for both inbox
// controllers (mobile and third-party): it maps every inbox domain sentinel
// to its HTTP status with the full wrapped message, passes fiber errors
// through untouched, and logs + genericizes everything else - an
// infrastructure failure (blob-store Put, database) can carry filesystem
// paths or storage endpoints that must never reach the client. Handlers
// return domain errors wrapped via [fmt.Errorf] and let this middleware own
// the mapping; the messages in the default case carry the operation the
// handler already wrapped its error with.
func errorHandler(logger *zap.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		err := c.Next()
		if err == nil {
			return nil
		}

		switch {
		case errors.Is(err, inbox.ErrNotEncrypted):
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		case errors.Is(err, inbox.ErrNotFound):
			return fiber.NewError(fiber.StatusNotFound, err.Error())
		case errors.Is(err, inbox.ErrEmptyBatch):
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		case errors.Is(err, inbox.ErrAttachmentTooLarge):
			return fiber.NewError(fiber.StatusRequestEntityTooLarge, err.Error())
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
		logger.Error("failed to handle inbox request", fields...)
		return fiber.NewError(fiber.StatusInternalServerError, "failed to handle inbox request")
	}
}
