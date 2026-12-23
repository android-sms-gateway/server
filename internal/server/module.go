package server

import (
	"github.com/gofiber/fiber/v2"
	"go.uber.org/fx"
)

// Module configures the Fiber application assembled by the go-infra-fx
// http module. It is the only home of fiber-configuration logic (A20(iii)):
// app.go lists this module and contains none of it.
func Module() fx.Option {
	return fx.Module(
		"fiber",
		fx.Invoke(applyBodyLimit),
	)
}

// applyBodyLimit carries the configured maximum accepted request body size
// onto the HTTP server. The Fiber app is assembled by the go-infra-fx http
// module, which exposes no fiber.Config hook, and Fiber v2 enforces
// BodyLimit through the fasthttp server field it copies at construction
// (fiber app.go: BodyLimit -> server.MaxRequestBodySize), so that same
// field is updated here. A non-positive value resolves to
// fiber.DefaultBodyLimit (byte-exact 4194304): fasthttp would otherwise
// fall back to its own 4 MB default silently, so an unset value stays a
// no-op against today's behavior.
func applyBodyLimit(cfg Config, app *fiber.App) {
	bodyLimit := cfg.BodyLimit
	if bodyLimit <= 0 {
		bodyLimit = fiber.DefaultBodyLimit
	}

	app.Server().MaxRequestBodySize = int(bodyLimit)
}
