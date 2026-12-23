package server

// Config is the consumer-owned wiring config for the Fiber application
// (A20(ii)): the config module converts its raw HTTP section into this
// type at provide time as an inline struct literal - no constructor, no
// validation, no default logic at the mapping site. The raw value's
// load-time default lives in config load; the non-positive fallback is
// resolved by this package when the value is applied.
type Config struct {
	// BodyLimit is the maximum accepted request body size in bytes; a
	// non-positive value resolves to fiber.DefaultBodyLimit at apply time.
	BodyLimit int64
}
