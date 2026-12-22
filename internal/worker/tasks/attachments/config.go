package attachments

import "time"

// Config holds the attachment-sweep task settings the worker maps from its
// own configuration.
type Config struct {
	Sweep SweepConfig
}

// SweepConfig controls one orphan-blob sweep cycle: how often the store is
// scanned, and how long an unreferenced blob is kept before deletion (the
// grace window covers the insert-row -> Put -> update-key gap and re-POST
// heals in flight).
type SweepConfig struct {
	Interval time.Duration
	Grace    time.Duration
}
