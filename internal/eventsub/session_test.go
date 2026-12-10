package eventsub

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeSubscriber records Subscribe calls. fail, when set, decides each call's
// result from the subscription type and how many times it has been tried.
type fakeSubscriber struct {
	mu       sync.Mutex
	sessions []string
	tries    map[string]int
	fail     func(subType string, try int) error
}

func (f *fakeSubscriber) Subscribe(_ context.Context, subType, _ string, _ map[string]string, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = append(f.sessions, sessionID)
	if f.tries == nil {
		f.tries = make(map[string]int)
	}
	f.tries[subType]++
	if f.fail != nil {
		return f.fail(subType, f.tries[subType])
	}
	return nil
}

func (f *fakeSubscriber) triesOf(subType string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tries[subType]
}

// statusErr is an API error carrying an HTTP status, like helix.APIError.
type statusErr int

func (e statusErr) Error() string   { return fmt.Sprintf("status %d", int(e)) }
func (e statusErr) HTTPStatus() int { return int(e) }

var testSpecs = []SubSpec{{Type: "channel.chat.message", Version: "1"}, {Type: "channel.follow", Version: "2"}}

func fastSubscribeRetries(t *testing.T) {
	t.Helper()
	old := subscribeRetryWait
	subscribeRetryWait = time.Millisecond
	t.Cleanup(func() { subscribeRetryWait = old })
}

// TestSubscribeRetriesOutage: a subscription that fails while Twitch's API is
// down is tried again rather than left missing.
func TestSubscribeRetriesOutage(t *testing.T) {
	fastSubscribeRetries(t)
	sub := &fakeSubscriber{fail: func(subType string, try int) error {
		if subType == "channel.chat.message" && try < 3 {
			return statusErr(503)
		}
		return nil
	}}
	c := New("", sub, testSpecs, func(Event) {})
	if err := c.registerSubs(context.Background(), "s1"); err != nil {
		t.Fatalf("registerSubs: %v", err)
	}
	if got := sub.triesOf("channel.chat.message"); got != 3 {
		t.Fatalf("chat subscription tried %d times, want 3", got)
	}
	if got := sub.triesOf("channel.follow"); got != 1 {
		t.Fatalf("the subscription that succeeded was repeated: %d tries", got)
	}
}

// TestSubscribeGivesUpOnOutage: when retries don't help, the session is
// abandoned instead of running without the subscription.
func TestSubscribeGivesUpOnOutage(t *testing.T) {
	fastSubscribeRetries(t)
	sub := &fakeSubscriber{fail: func(subType string, _ int) error {
		if subType == "channel.chat.message" {
			return errors.New("connection reset")
		}
		return nil
	}}
	c := New("", sub, testSpecs, func(Event) {})
	err := c.registerSubs(context.Background(), "s1")
	if err == nil || !strings.Contains(err.Error(), "channel.chat.message") {
		t.Fatalf("err = %v, want the failed subscription named", err)
	}
	if got := sub.triesOf("channel.chat.message"); got != subscribeAttempts {
		t.Fatalf("tried %d times, want %d", got, subscribeAttempts)
	}
}

// TestSubscribeRefusalIsNotRetried: a refusal (the bot isn't a moderator, a
// scope is missing) can't be fixed by retrying and must not take the session
// down with it.
func TestSubscribeRefusalIsNotRetried(t *testing.T) {
	fastSubscribeRetries(t)
	sub := &fakeSubscriber{fail: func(subType string, _ int) error {
		if subType == "channel.follow" {
			return fmt.Errorf("subscribe: %w", statusErr(403))
		}
		return nil
	}}
	c := New("", sub, testSpecs, func(Event) {})
	if err := c.registerSubs(context.Background(), "s1"); err != nil {
		t.Fatalf("a refused subscription failed the session: %v", err)
	}
	if got := sub.triesOf("channel.follow"); got != 1 {
		t.Fatalf("refused subscription tried %d times, want 1", got)
	}
}

// TestSessionRestartsWhenSubscribingFails: end to end, a session whose
// subscriptions can't be created is dropped and a new one is started.
func TestSessionRestartsWhenSubscribingFails(t *testing.T) {
	fastSubscribeRetries(t)
	var conns atomic.Int32
	srv := wsServer(t, func(ctx context.Context, c *websocket.Conn) {
		n := conns.Add(1)
		send(ctx, c, welcome(fmt.Sprintf("s%d", n)))
		if n > 1 {
			send(ctx, c, notification("m1", "alice"))
		}
	}, nil)
	sub := &fakeSubscriber{fail: func(_ string, try int) error {
		if try <= subscribeAttempts {
			return statusErr(500) // the whole first session
		}
		return nil
	}}
	col := newCollector()
	c := New(wsURL(srv), sub, testSpecs[:1], col.handle)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)

	col.waitFor(t, 1)
	if got := conns.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2 (the first dropped, the second kept)", got)
	}
	if calls := sub.calls(); calls[len(calls)-1] != "s2" {
		t.Fatalf("last subscribe was for session %q, want s2", calls[len(calls)-1])
	}
}

func (f *fakeSubscriber) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sessions...)
}

func welcome(id string) string {
	return fmt.Sprintf(`{"metadata":{"message_id":"w-%s","message_type":"session_welcome"},
		"payload":{"session":{"id":%q,"keepalive_timeout_seconds":10}}}`, id, id)
}

func notification(msgID, login string) string {
	return fmt.Sprintf(`{"metadata":{"message_id":%q,"message_type":"notification","subscription_type":"channel.follow"},
		"payload":{"event":{"user_id":"1","user_login":%q}}}`, msgID, login)
}

func reconnect(url string) string {
	return fmt.Sprintf(`{"metadata":{"message_id":"r","message_type":"session_reconnect"},
		"payload":{"session":{"id":"old","reconnect_url":%q}}}`, url)
}

// wsServer serves one scripted WebSocket connection per request, then holds the
// connection open until the client closes it. closed is signalled when the
// client side goes away.
func wsServer(t *testing.T, script func(ctx context.Context, c *websocket.Conn), closed chan<- struct{}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		script(r.Context(), c)
		// Block until the client closes the connection.
		_, _, _ = c.Read(context.Background())
		if closed != nil {
			closed <- struct{}{}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func send(ctx context.Context, c *websocket.Conn, msgs ...string) {
	for _, m := range msgs {
		_ = c.Write(ctx, websocket.MessageText, []byte(m))
	}
}

func wsURL(s *httptest.Server) string { return "ws" + strings.TrimPrefix(s.URL, "http") }

type collector struct {
	mu     sync.Mutex
	events []Event
	notify chan struct{}
}

func newCollector() *collector { return &collector{notify: make(chan struct{}, 16)} }

func (c *collector) handle(ev Event) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
	c.notify <- struct{}{}
}

func (c *collector) logins() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, e := range c.events {
		out = append(out, e.UserLogin)
	}
	return out
}

func (c *collector) waitFor(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for len(c.logins()) < n {
		select {
		case <-c.notify:
		case <-deadline:
			t.Fatalf("timed out waiting for %d events; got %v", n, c.logins())
		}
	}
}

func TestDuplicateNotificationsDeliveredOnce(t *testing.T) {
	srv := wsServer(t, func(ctx context.Context, c *websocket.Conn) {
		send(ctx, c, welcome("s1"),
			notification("m1", "alice"),
			notification("m1", "alice"), // redelivery of the same message
			notification("m2", "bob"))
	}, nil)

	col := newCollector()
	sub := &fakeSubscriber{}
	cl := New(wsURL(srv), sub, []SubSpec{{Type: "channel.follow", Version: "2"}}, col.handle)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = cl.Run(ctx); close(done) }()

	col.waitFor(t, 2)
	time.Sleep(100 * time.Millisecond) // give a wrongly delivered duplicate time to show up
	cancel()
	<-done

	if got := col.logins(); len(got) != 2 || got[0] != "alice" || got[1] != "bob" {
		t.Fatalf("events = %v, want [alice bob]", got)
	}
	if got := sub.calls(); len(got) != 1 || got[0] != "s1" {
		t.Fatalf("subscribe calls = %v, want one for s1", got)
	}
}

func TestReconnectHandoff(t *testing.T) {
	oldClosed := make(chan struct{}, 1)
	newSrv := wsServer(t, func(ctx context.Context, c *websocket.Conn) {
		// Twitch may redeliver m1 on the new connection after the handoff.
		send(ctx, c, welcome("s2"), notification("m1", "alice"), notification("m3", "carol"))
	}, nil)
	oldSrv := wsServer(t, func(ctx context.Context, c *websocket.Conn) {
		send(ctx, c, welcome("s1"), reconnect(wsURL(newSrv)))
		// The old connection keeps delivering until the new one is welcomed.
		send(ctx, c, notification("m1", "alice"))
	}, oldClosed)

	col := newCollector()
	sub := &fakeSubscriber{}
	cl := New(wsURL(oldSrv), sub, []SubSpec{{Type: "channel.follow", Version: "2"}}, col.handle)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = cl.Run(ctx); close(done) }()

	col.waitFor(t, 2)
	select {
	case <-oldClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("old connection was not closed after the new session was welcomed")
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done

	got := col.logins()
	if len(got) != 2 {
		t.Fatalf("events = %v, want alice and carol exactly once", got)
	}
	if subs := sub.calls(); len(subs) != 1 || subs[0] != "s1" {
		t.Fatalf("subscribe calls = %v; subscriptions must not be re-created after a reconnect", subs)
	}
}

func TestDedupeExpires(t *testing.T) {
	d := dedupe{ttl: time.Minute}
	now := time.Now()
	if !d.firstSeen("a", now) || d.firstSeen("a", now.Add(30*time.Second)) {
		t.Fatal("duplicate within TTL not detected")
	}
	if !d.firstSeen("a", now.Add(2*time.Minute)) {
		t.Fatal("id should be accepted again after the TTL")
	}
	if !d.firstSeen("", now) || !d.firstSeen("", now) {
		t.Fatal("empty ids must always pass")
	}
}

func TestDescribeReadError(t *testing.T) {
	err := describeReadError(websocket.CloseError{Code: 4003, Reason: "x"})
	if !strings.Contains(err.Error(), "connection unused") {
		t.Fatalf("got %v", err)
	}
	err = describeReadError(context.DeadlineExceeded)
	if !strings.Contains(err.Error(), "keepalive") {
		t.Fatalf("got %v", err)
	}
}
