package smsgateway_test

import (
	"testing"

	smsgateway "github.com/android-sms-gateway/server/internal/sms-gateway"
	"github.com/capcom6/go-infra-fx/cli"
	"github.com/go-core-fx/logger"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

// TestServerGraphResolves pins that the production assembly - the exact
// option list Run() passes to fx.New (cmd/sms-gateway/main.go entry) - is
// constructible. It has caught the wiring defects of this plan: the
// module-private appconfig.Config injected by the old body-limit invoke
// (the server could not boot while direct-call tests stayed green), and it
// now covers server.Module(), the fiber-configuration module that owns the
// body-limit apply logic (A20(iii)).
func TestServerGraphResolves(t *testing.T) {
	t.Parallel()

	err := fx.ValidateApp(
		cli.GetModule(),
		smsgateway.Module(),
		logger.WithFxDefaultLogger(),
	)
	require.NoError(t, err)
}
