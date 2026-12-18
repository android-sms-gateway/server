package messages

import "time"

type Config struct {
	HashingInterval time.Duration
	CacheTTL        time.Duration

	// ListCountCacheTTL bounds how long a message list total stays fresh.
	// A non-positive value disables storing totals.
	ListCountCacheTTL time.Duration

	// InlineMaxBytes is the largest attachment payload kept inline in the
	// message content; a payload whose posted wire string is strictly
	// larger is stored in the blob store and the content keeps a reference
	// to it.
	InlineMaxBytes int64

	Queue QueueConfig
}

type QueueConfig struct {
	MaxPending    int64
	MaxPendingAge time.Duration
	MaxFailed     int
	MaxFailedAge  time.Duration

	StatsRefreshInterval time.Duration
	StatsCacheTTL        time.Duration
}

func (c QueueConfig) IsEmpty() bool {
	return c.MaxPending <= 0 && c.MaxPendingAge <= 0 && c.MaxFailed <= 0
}
