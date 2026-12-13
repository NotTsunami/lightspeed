package helix

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// rewrite sends every request to the test server regardless of host.
type rewrite struct{ target string }

func (r rewrite) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = "http", r.target
	return http.DefaultTransport.RoundTrip(req)
}

func TestRateLimitedRequestIsRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Ratelimit-Reset", strconv.FormatInt(time.Now().Unix(), 10))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"42","login":"someone","display_name":"Someone"}]}`))
	}))
	defer srv.Close()

	c := New("cid", func() string { return "tok" }, &http.Client{Transport: rewrite{srv.Listener.Addr().String()}})
	u, err := c.GetUserByLogin(context.Background(), "someone")
	if err != nil || u.ID != "42" {
		t.Fatalf("GetUserByLogin = %+v, %v", u, err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("calls = %d, want 2", n)
	}
}

func TestRetryDelay(t *testing.T) {
	now := time.Unix(1000, 0)
	if d := retryDelay("1003", now); d != 3*time.Second {
		t.Errorf("got %v, want 3s", d)
	}
	if d := retryDelay("999", now); d != 500*time.Millisecond {
		t.Errorf("past reset: got %v, want the 500ms floor", d)
	}
	if d := retryDelay("5000", now); d != 10*time.Second {
		t.Errorf("far reset: got %v, want the 10s cap", d)
	}
	if d := retryDelay("junk", now); d != time.Second {
		t.Errorf("bad header: got %v, want 1s", d)
	}
}

// fakeHelix serves handler in place of api.twitch.tv, for the bot (user "m1")
// in channel "b1".
func fakeHelix(t *testing.T, handler http.HandlerFunc) *Channel {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := New("cid", func() string { return "tok" }, &http.Client{Transport: rewrite{srv.Listener.Addr().String()}})
	return c.Channel("b1", "m1")
}

func TestGetChattersFollowsPagination(t *testing.T) {
	c := fakeHelix(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("after") == "" {
			w.Write([]byte(`{"data":[{"user_id":"1","user_login":"a"}],"pagination":{"cursor":"next"}}`))
			return
		}
		w.Write([]byte(`{"data":[{"user_id":"2","user_login":"b"}],"pagination":{}}`))
	})
	users, err := c.Chatters(context.Background())
	if err != nil || len(users) != 2 || users[0].Login != "a" || users[1].ID != "2" {
		t.Fatalf("Chatters = %+v, %v", users, err)
	}
}

func TestSendChatMessageDropped(t *testing.T) {
	c := fakeHelix(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"data":[{"message_id":"","is_sent":false,"drop_reason":{"code":"msg_duplicate","message":"duplicate message"}}]}`))
	})
	err := c.SendChatMessage(context.Background(), "hi")
	if err == nil || !strings.Contains(err.Error(), "msg_duplicate") {
		t.Fatalf("err = %v, want the drop reason", err)
	}
}

func TestUnexpectedStatusIsAnError(t *testing.T) {
	c := fakeHelix(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/helix/moderation/chat": // DELETE expects 204
			http.Error(w, `{"message":"not a moderator"}`, http.StatusForbidden)
		case "/helix/eventsub/subscriptions": // already subscribed is fine
			w.WriteHeader(http.StatusConflict)
		case "/helix/streams": // offline: empty data
			w.Write([]byte(`{"data":[]}`))
		}
	})
	ctx := context.Background()
	if err := c.DeleteMessage(ctx, "msg"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("DeleteMessage err = %v, want the 403", err)
	}
	if err := c.Subscribe(ctx, "stream.online", "1", nil, "s"); err != nil {
		t.Errorf("Subscribe on 409 = %v, want nil", err)
	}
	if _, live, err := c.StreamStartedAt(ctx); live || err != nil {
		t.Errorf("StreamStartedAt offline = live %v, err %v", live, err)
	}
}
