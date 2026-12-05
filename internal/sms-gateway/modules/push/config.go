package push

import "time"

const (
	defaultDebounce    = 5 * time.Second
	defaultSendTimeout = 10 * time.Second
)

type Config struct {
	Mode Mode

	ClientOptions map[string]string

	Debounce time.Duration
	Timeout  time.Duration
}

func (c Config) normalize() Config {
	c.Timeout = max(c.Timeout, defaultSendTimeout)
	c.Debounce = max(c.Debounce, defaultDebounce)

	return c
}
