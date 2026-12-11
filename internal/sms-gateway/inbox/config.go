package inbox

// Config holds the inbox service settings. Source names live only in the
// config package; this type describes what each setting does.
type Config struct {
	// InlineMaxBytes is the largest attachment payload kept inline in the
	// database; payloads strictly above it are written to the blob store.
	InlineMaxBytes int64
}
