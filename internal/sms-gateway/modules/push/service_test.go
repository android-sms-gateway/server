package push_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push"
	"github.com/android-sms-gateway/server/internal/sms-gateway/modules/push/client"
	"github.com/go-core-fx/cachefx"
	"go.uber.org/zap"
)

const attempts = 3

var errTemporary = errors.New("temporary")

type fakeClient struct {
	mu          sync.Mutex
	hasDeadline bool
	deadline    time.Duration
	sent        map[string]int
	failures    map[string]int
	permanent   map[string]bool
}

func (c *fakeClient) Open(context.Context) error {
	return nil
}

func (c *fakeClient) Close(context.Context) error {
	return nil
}

func (c *fakeClient) Send(ctx context.Context, messages []client.Message) ([]error, error) {
	if deadline, ok := ctx.Deadline(); ok {
		c.hasDeadline = true
		c.deadline = time.Until(deadline)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	errs := make([]error, len(messages))
	for i, message := range messages {
		c.sent[message.Token]++

		switch {
		case c.permanent[message.Token]:
			errs[i] = fmt.Errorf("%w: unregistered", client.ErrPermanent)
		case c.failures[message.Token] > 0:
			c.failures[message.Token]--
			errs[i] = errTemporary
		}
	}

	return errs, nil
}

func newFakeClient() *fakeClient {
	return &fakeClient{
		sent:      map[string]int{},
		failures:  map[string]int{},
		permanent: map[string]bool{},
	}
}

func newTestService(t *testing.T, c client.Client) *push.Service {
	t.Helper()

	factory, err := cachefx.NewFactory(cachefx.Config{URL: "memory://"})
	if err != nil {
		t.Fatalf("failed to create cache factory: %v", err)
	}

	svc, err := push.NewTestService(push.Config{Mode: push.ModeFCM}, c, factory, zap.NewNop())
	if err != nil {
		t.Fatalf("failed to create push service: %v", err)
	}

	return svc
}

func enqueue(t *testing.T, svc *push.Service, token string) {
	t.Helper()

	if err := svc.Enqueue(token, "", push.Event{Type: smsgateway.PushMessageEnqueued}); err != nil {
		t.Fatalf("failed to enqueue: %v", err)
	}
}

func TestSendAllDoesNotSetBatchDeadline(t *testing.T) {
	t.Parallel()

	c := newFakeClient()
	svc := newTestService(t, c)

	enqueue(t, svc, "token")
	push.SendAllForTest(svc, context.Background())

	if c.hasDeadline {
		t.Errorf("send deadline = %v, want no batch deadline", c.deadline)
	}
	if c.sent["token"] != 1 {
		t.Errorf("send attempts = %d, want 1", c.sent["token"])
	}
}

func TestPermanentErrorBlacklistsToken(t *testing.T) {
	t.Parallel()

	c := newFakeClient()
	c.permanent["dead"] = true
	svc := newTestService(t, c)

	enqueue(t, svc, "dead")
	enqueue(t, svc, "alive")
	push.SendAllForTest(svc, context.Background())

	enqueue(t, svc, "dead")
	enqueue(t, svc, "alive")
	push.SendAllForTest(svc, context.Background())

	if c.sent["dead"] != 1 {
		t.Errorf("blacklisted token attempts = %d, want 1", c.sent["dead"])
	}
	if c.sent["alive"] != 2 {
		t.Errorf("healthy token attempts = %d, want 2", c.sent["alive"])
	}
}

func TestTransientErrorsDoNotBlacklist(t *testing.T) {
	t.Parallel()

	c := newFakeClient()
	c.failures["flaky"] = 99
	svc := newTestService(t, c)

	enqueue(t, svc, "flaky")
	for range attempts {
		push.SendAllForTest(svc, context.Background())
	}
	if c.sent["flaky"] != attempts {
		t.Fatalf("attempts = %d, want %d", c.sent["flaky"], attempts)
	}

	c.failures["flaky"] = 0
	enqueue(t, svc, "flaky")
	push.SendAllForTest(svc, context.Background())

	if c.sent["flaky"] != attempts+1 {
		t.Errorf("attempts after exhausted retries = %d, want %d", c.sent["flaky"], attempts+1)
	}
}
