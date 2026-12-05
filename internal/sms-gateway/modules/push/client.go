package push

import (
	"errors"
	"fmt"

	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push/client"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push/fcm"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push/upstream"
)

var ErrInvalidPushMode = errors.New("invalid push mode")

func newClient(config Config) (client.Client, error) {
	var (
		c   client.Client
		err error
	)

	config = config.normalize()

	switch config.Mode {
	case ModeFCM:
		c, err = fcm.New(config.ClientOptions, config.Timeout)
	case ModeUpstream:
		c, err = upstream.New(config.ClientOptions, config.Timeout)
	default:
		return nil, fmt.Errorf("%w: %s", ErrInvalidPushMode, config.Mode)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to create client: %w", err)
	}

	return c, nil
}
