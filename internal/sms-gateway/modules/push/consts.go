package push

import "time"

const (
	maxRetries       = 3
	blacklistTimeout = 15 * time.Minute
	batchTimeout     = 30 * time.Second
	cacheTimeout     = 5 * time.Second
)
