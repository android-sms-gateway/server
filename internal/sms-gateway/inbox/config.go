package inbox

// Config holds the inbox service settings. Source names live only in the
// config package; this type describes what each setting does.
type Config struct {
	// InlineMaxBytes is the largest attachment payload kept inline in the
	// database. With a blob store configured it is the split point: payloads
	// strictly above it are written to the store. With no store configured
	// it is a hard cap: payloads strictly above it are rejected.
	InlineMaxBytes int64
}
