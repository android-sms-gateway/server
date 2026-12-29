package server_test

import (
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/android-sms-gateway/server/internal/server"
	"github.com/gofiber/fiber/v2"
)

// TestApplyBodyLimitDefaultKeepsFiberDefault pins the unset path: a
// non-positive configured value resolves to fiber.DefaultBodyLimit
// (byte-exact 4194304), so an unset value is a no-op against today's
// behavior. The raw load-time default is pinned in the config package's
// load tests; the fallback resolution here is this package's own
// consumer-owned logic (A20(iii)).
func TestApplyBodyLimitDefaultKeepsFiberDefault(t *testing.T) {
	t.Parallel()

	if fiber.DefaultBodyLimit != 4194304 {
		t.Fatalf("fiber.DefaultBodyLimit = %d, want 4194304 (wave-1 ladder evidence)", fiber.DefaultBodyLimit)
	}

	cases := []struct {
		name string
		cfg  server.Config
	}{
		{name: "zero", cfg: server.Config{}},
		{name: "negative", cfg: server.Config{BodyLimit: -1}},
		{name: "fiber-default", cfg: server.Config{BodyLimit: int64(fiber.DefaultBodyLimit)}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			app := fiber.New()
			server.ApplyBodyLimit(tc.cfg, app)

			if got := app.Server().MaxRequestBodySize; got != fiber.DefaultBodyLimit {
				t.Fatalf("server body limit = %d, want %d", got, fiber.DefaultBodyLimit)
			}
		})
	}
}

// TestApplyBodyLimitConfiguredValue pins that a configured value reaches the
// enforcement point, and that re-applying is idempotent.
func TestApplyBodyLimitConfiguredValue(t *testing.T) {
	t.Parallel()

	cfg := server.Config{BodyLimit: 10485760}

	app := fiber.New()
	server.ApplyBodyLimit(cfg, app)

	if got := app.Server().MaxRequestBodySize; got != 10485760 {
		t.Fatalf("server body limit = %d, want 10485760", got)
	}

	server.ApplyBodyLimit(cfg, app)
	if got := app.Server().MaxRequestBodySize; got != 10485760 {
		t.Fatalf("server body limit after re-apply = %d, want 10485760", got)
	}
}

// TestBodyLimitEnforcedOnRequest pins the observable behavior over a real
// listener (the same path the wave-1 curl ladder exercised): a body above
// the configured limit is rejected with 413 before any handler runs, while
// an in-limit body still reaches the handler.
func TestBodyLimitEnforcedOnRequest(t *testing.T) {
	t.Parallel()

	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Post("/", func(c *fiber.Ctx) error { return c.SendString("ok") })

	server.ApplyBodyLimit(server.Config{BodyLimit: 16}, app)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	go func() {
		_ = app.Listener(ln)
	}()
	t.Cleanup(func() {
		_ = app.Shutdown()
	})

	base := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 5 * time.Second}

	resp, err := client.Post(base+"/", "text/plain", strings.NewReader(strings.Repeat("a", 32)))
	if err != nil {
		t.Fatalf("oversize request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != fiber.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status = %d, want 413", resp.StatusCode)
	}

	resp, err = client.Post(base+"/", "text/plain", strings.NewReader(strings.Repeat("a", 8)))
	if err != nil {
		t.Fatalf("in-limit request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("in-limit status = %d, want 200", resp.StatusCode)
	}
}
