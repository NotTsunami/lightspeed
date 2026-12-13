package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/NotTsunami/lightspeed/internal/auth"
	"github.com/NotTsunami/lightspeed/internal/helix"
)

// toServer sends every request to the test server regardless of host.
type toServer struct{ host string }

func (t toServer) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme, req.URL.Host = "http", t.host
	return http.DefaultTransport.RoundTrip(req)
}

func fakeHelix(t *testing.T, handler http.HandlerFunc) *helix.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return helix.New("cid", func() string { return "tok" }, &http.Client{Transport: toServer{srv.Listener.Addr().String()}})
}

func TestChannelID(t *testing.T) {
	ctx := context.Background()
	bot := auth.Identity{UserID: "999", Login: "thebot"}

	// Running on the channel owner's own account needs no lookup.
	noCalls := fakeHelix(t, func(http.ResponseWriter, *http.Request) {
		t.Error("looked up a channel that is the bot's own account")
	})
	if id, err := channelID(ctx, noCalls, "TheBot", bot); err != nil || id != "999" {
		t.Fatalf("own channel = %q, %v", id, err)
	}

	found := fakeHelix(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("login"); got != "streamer" {
			t.Errorf("looked up %q", got)
		}
		w.Write([]byte(`{"data":[{"id":"100","login":"streamer","display_name":"Streamer"}]}`))
	})
	if id, err := channelID(ctx, found, "streamer", bot); err != nil || id != "100" {
		t.Fatalf("another channel = %q, %v", id, err)
	}

	missing := fakeHelix(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"data":[]}`)) })
	if _, err := channelID(ctx, missing, "typo", bot); err == nil || !strings.Contains(err.Error(), `"typo" is not a Twitch account`) {
		t.Fatalf("a channel that doesn't exist: %v", err)
	}

	down := fakeHelix(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) })
	if _, err := channelID(ctx, down, "streamer", bot); err == nil || !strings.Contains(err.Error(), "look up the channel") {
		t.Fatalf("a failed lookup: %v", err)
	}
}

// TestEventSubSpecs: every subscription names the channel, and the ones Twitch
// scopes to an account name the bot.
func TestEventSubSpecs(t *testing.T) {
	specs := eventSubSpecs("100", "999")
	byType := map[string]map[string]string{}
	for _, s := range specs {
		if s.Version == "" {
			t.Errorf("%s has no version", s.Type)
		}
		byType[s.Type] = s.Condition
	}
	for _, typ := range []string{"channel.chat.message", "channel.chat.notification"} {
		if c := byType[typ]; c["broadcaster_user_id"] != "100" || c["user_id"] != "999" {
			t.Errorf("%s condition = %v, want the channel read as the bot", typ, c)
		}
	}
	if c := byType["channel.follow"]; c["broadcaster_user_id"] != "100" || c["moderator_user_id"] != "999" {
		t.Errorf("channel.follow condition = %v, want the bot as moderator", c)
	}
	if c := byType["channel.raid"]; c["to_broadcaster_user_id"] != "100" {
		t.Errorf("channel.raid condition = %v, want raids into the channel", c)
	}
	for _, typ := range []string{"stream.online", "stream.offline", "channel.shared_chat.begin", "channel.shared_chat.end"} {
		if c := byType[typ]; c["broadcaster_user_id"] != "100" {
			t.Errorf("%s condition = %v", typ, c)
		}
	}
	if len(specs) != len(byType) {
		t.Errorf("%d subscriptions for %d event types: one is listed twice", len(specs), len(byType))
	}
}

// TestOpenTokenWithoutALogin: with nothing cached the bot says to log in
// rather than starting a login itself.
func TestOpenTokenWithoutALogin(t *testing.T) {
	_, _, err := openToken(context.Background(), auth.Config{ClientID: "cid", TokenPath: filepath.Join(t.TempDir(), "tokens.json")})
	if !errors.Is(err, auth.ErrNoToken) {
		t.Fatalf("err = %v, want auth.ErrNoToken", err)
	}
}
