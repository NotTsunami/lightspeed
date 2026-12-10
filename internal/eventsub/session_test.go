package eventsub

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeSubscriber records Subscribe calls.
type fakeSubscriber struct {
	mu       sync.Mutex
	sessions []string
}

func (f *fakeSubscriber) Subscribe(_ context.Context, _, _ string, _ map[string]string, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = append(f.sessions, sessionID)
	return nil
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
