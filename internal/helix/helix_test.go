package helix

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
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

// request is what one call sent to Helix.
type request struct {
	method, path string
	query        map[string]string
	body         string
	clientID     string
	auth         string
}

// recordingHelix answers every request with status and reply, and reports
// what was asked.
func recordingHelix(t *testing.T, status int, reply string) (*Channel, func() request) {
	t.Helper()
	var (
		mu  sync.Mutex
		got request
	)
	ch := fakeHelix(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		asked := request{
			method: r.Method, path: r.URL.Path, query: map[string]string{},
			body: string(body), clientID: r.Header.Get("Client-Id"), auth: r.Header.Get("Authorization"),
		}
		for k, v := range r.URL.Query() {
			asked.query[k] = v[0]
		}
		mu.Lock()
		got = asked
		mu.Unlock()
		w.WriteHeader(status)
		io.WriteString(w, reply)
	})
	return ch, func() request {
		mu.Lock()
		defer mu.Unlock()
		return got
	}
}

// TestCallsAreMadeAsTheBotInItsChannel: each call goes to the right endpoint,
// carries the channel and the acting account, and is authenticated.
func TestCallsAreMadeAsTheBotInItsChannel(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		status int
		reply  string
		call   func(*Channel) error
		want   request
	}{
		"timeout": {
			http.StatusOK, `{"data":[{}]}`,
			func(ch *Channel) error { return ch.Timeout(ctx, "77", 600, "links are not allowed") },
			request{method: "POST", path: "/helix/moderation/bans",
				query: map[string]string{"broadcaster_id": "b1", "moderator_id": "m1"},
				body:  `{"data":{"user_id":"77","duration":600,"reason":"links are not allowed"}}`},
		},
		"delete message": {
			http.StatusNoContent, ``,
			func(ch *Channel) error { return ch.DeleteMessage(ctx, "msg-1") },
			request{method: "DELETE", path: "/helix/moderation/chat",
				query: map[string]string{"broadcaster_id": "b1", "moderator_id": "m1", "message_id": "msg-1"}},
		},
		"send chat": {
			http.StatusOK, `{"data":[{"message_id":"x","is_sent":true}]}`,
			func(ch *Channel) error { return ch.SendChatMessage(ctx, "hello chat") },
			request{method: "POST", path: "/helix/chat/messages", query: map[string]string{},
				body: `{"broadcaster_id":"b1","message":"hello chat","sender_id":"m1"}`},
		},
		"shoutout": {
			http.StatusNoContent, ``,
			func(ch *Channel) error { return ch.Shoutout(ctx, "55") },
			request{method: "POST", path: "/helix/chat/shoutouts",
				query: map[string]string{"from_broadcaster_id": "b1", "to_broadcaster_id": "55", "moderator_id": "m1"}},
		},
		"subscribe": {
			http.StatusAccepted, `{"data":[{}]}`,
			func(ch *Channel) error {
				return ch.Subscribe(ctx, "channel.follow", "2", map[string]string{"broadcaster_user_id": "b1"}, "sess")
			},
			request{method: "POST", path: "/helix/eventsub/subscriptions", query: map[string]string{},
				body: `{"condition":{"broadcaster_user_id":"b1"},"transport":{"method":"websocket","session_id":"sess"},"type":"channel.follow","version":"2"}`},
		},
	} {
		ch, sent := recordingHelix(t, c.status, c.reply)
		if err := c.call(ch); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		got := sent()
		if got.clientID != "cid" || got.auth != "Bearer tok" {
			t.Errorf("%s: sent as client %q with %q", name, got.clientID, got.auth)
		}
		got.clientID, got.auth = "", ""
		if got.method != c.want.method || got.path != c.want.path || got.body != c.want.body || !maps.Equal(got.query, c.want.query) {
			t.Errorf("%s:\n sent %+v\n want %+v", name, got, c.want)
		}
	}
}

func TestLookups(t *testing.T) {
	ctx := context.Background()

	ch, sent := recordingHelix(t, http.StatusOK, `{"data":[{"followed_at":"2024-03-01T12:00:00Z"}]}`)
	since, following, err := ch.FollowedAt(ctx, "77")
	if err != nil || !following || !since.Equal(time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("FollowedAt = %v, %v, %v", since, following, err)
	}
	if q := sent().query; q["broadcaster_id"] != "b1" || q["user_id"] != "77" {
		t.Errorf("FollowedAt asked %v", q)
	}
	ch, _ = recordingHelix(t, http.StatusOK, `{"data":[]}`)
	if _, following, err := ch.FollowedAt(ctx, "77"); following || err != nil {
		t.Errorf("FollowedAt for a non-follower = %v, %v", following, err)
	}

	ch, _ = recordingHelix(t, http.StatusOK, `{"data":[{"started_at":"2024-03-01T12:00:00Z"}]}`)
	if started, live, err := ch.StreamStartedAt(ctx); err != nil || !live || started.IsZero() {
		t.Errorf("StreamStartedAt while live = %v, %v, %v", started, live, err)
	}

	ch, sent = recordingHelix(t, http.StatusOK, `{"data":[{"game_name":"Celeste","title":"any%"}]}`)
	if info, err := ch.GetChannelInfo(ctx, "55"); err != nil || info.Game != "Celeste" || info.Title != "any%" {
		t.Errorf("GetChannelInfo = %+v, %v", info, err)
	}
	if q := sent().query; q["broadcaster_id"] != "55" {
		t.Errorf("GetChannelInfo asked about %v, want the other channel", q)
	}
	ch, _ = recordingHelix(t, http.StatusOK, `{"data":[]}`)
	if _, err := ch.GetChannelInfo(ctx, "55"); err == nil {
		t.Error("GetChannelInfo for a missing channel should be an error")
	}

	ch, _ = recordingHelix(t, http.StatusOK, `{"data":[{"session_id":"s"}]}`)
	if active, err := ch.SharedChatActive(ctx); err != nil || !active {
		t.Errorf("SharedChatActive during a session = %v, %v", active, err)
	}
	ch, _ = recordingHelix(t, http.StatusOK, `{"data":[]}`)
	if active, err := ch.SharedChatActive(ctx); err != nil || active {
		t.Errorf("SharedChatActive outside a session = %v, %v", active, err)
	}

	ch, _ = recordingHelix(t, http.StatusOK, `{"data":[]}`)
	if _, err := ch.GetUserByLogin(ctx, "nobody"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("GetUserByLogin for an unknown login = %v, want ErrUserNotFound", err)
	}
}

// TestAPIErrorCarriesTheReply: a refusal keeps Twitch's status and message,
// which the EventSub client and the logs rely on.
func TestAPIErrorCarriesTheReply(t *testing.T) {
	ch, _ := recordingHelix(t, http.StatusUnauthorized, `{"error":"Unauthorized","message":"Invalid OAuth token"}`)
	err := ch.Subscribe(context.Background(), "channel.follow", "2", nil, "sess")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized || !strings.Contains(apiErr.Body, "Invalid OAuth token") {
		t.Fatalf("err = %v, want an APIError with the 401 and its message", err)
	}
	if !strings.Contains(err.Error(), "/helix/eventsub/subscriptions") {
		t.Errorf("error %q does not name the endpoint", err)
	}

	// A message Twitch drops without saying why is still an error.
	ch, _ = recordingHelix(t, http.StatusOK, `{"data":[{"is_sent":false}]}`)
	if err := ch.SendChatMessage(context.Background(), "hi"); err == nil {
		t.Error("a dropped message was reported as sent")
	}
}

// TestCancelledWhileRateLimited: a caller that gives up during the wait for
// the rate limit to reset gets its context's error, not a retry.
func TestCancelledWhileRateLimited(t *testing.T) {
	ch := fakeHelix(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Ratelimit-Reset", strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10))
		w.WriteHeader(http.StatusTooManyRequests)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := ch.GetUserByLogin(ctx, "someone"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's deadline", err)
	}
}
