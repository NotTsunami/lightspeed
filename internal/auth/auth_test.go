package auth

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestTokenCacheRoundTrip verifies a cached token reloads correctly. On Windows
// this exercises real DPAPI protect/unprotect; elsewhere the identity transform.
func TestTokenCacheRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	m, err := Open(Config{ClientID: "cid", TokenPath: path})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.update(Token{
		AccessToken:  "access-xyz",
		RefreshToken: "refresh-xyz",
		Scopes:       DefaultScopes,
		ExpiresAt:    time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("update: %v", err)
	}

	// Where at-rest protection exists, the file must not be plaintext.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if protectionAvailable && bytes.Contains(raw, []byte("access-xyz")) {
		t.Fatal("token appears in plaintext despite protection being available")
	}

	m2, err := Open(Config{ClientID: "cid", TokenPath: path})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if got := m2.AccessToken(); got != "access-xyz" {
		t.Fatalf("access token = %q, want access-xyz", got)
	}
	if err := m2.Ensure(context.Background()); err != nil {
		t.Fatalf("a fresh cached token should need no refresh: %v", err)
	}
}

// TestUndecryptableCacheIsLenient: a cache that can't be decrypted means "no
// token", not a failed start. Only meaningful where protection is active.
func TestUndecryptableCacheIsLenient(t *testing.T) {
	if !protectionAvailable {
		t.Skip("no at-rest protection on this platform")
	}
	path := filepath.Join(t.TempDir(), "tokens.json")
	if err := os.WriteFile(path, []byte{0x01, 0x02, 0x03, 0x04}, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	m, err := Open(Config{ClientID: "cid", TokenPath: path})
	if err != nil {
		t.Fatalf("Open should be lenient on a bad cache, got: %v", err)
	}
	if !errors.Is(m.Ensure(context.Background()), ErrNoToken) {
		t.Fatal("an undecryptable cache should leave no token")
	}
}

func TestMissingScopes(t *testing.T) {
	m, _ := Open(Config{ClientID: "cid", TokenPath: filepath.Join(t.TempDir(), "t.json")})
	if got := m.MissingScopes([]string{"a"}); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("no token: missing = %v, want everything", got)
	}
	m.token = Token{Scopes: []string{"a", "b"}}
	if got := m.MissingScopes([]string{"a", "c", "b"}); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("missing = %v, want [c]", got)
	}
}

// fakeTwitch routes the Manager's requests to handler instead of id.twitch.tv.
func fakeTwitch(t *testing.T, m *Manager, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	target, _ := url.Parse(srv.URL)
	m.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		return http.DefaultTransport.RoundTrip(r)
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestEnsureRefreshesExpiredToken: an expiring token is refreshed with the
// public-client grant (no client secret), the rotated refresh token is kept,
// and the new token is written to the cache.
func TestEnsureRefreshesExpiredToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.json")
	m, _ := Open(Config{ClientID: "cid", TokenPath: path})
	m.token = Token{AccessToken: "old", RefreshToken: "r1", ExpiresAt: time.Now().Add(time.Minute)}
	fakeTwitch(t, m, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.URL.Path != "/oauth2/token" || r.Form.Get("grant_type") != "refresh_token" ||
			r.Form.Get("refresh_token") != "r1" || r.Form.Get("client_id") != "cid" || r.Form.Has("client_secret") {
			t.Errorf("unexpected refresh request: %s %v", r.URL.Path, r.Form)
		}
		w.Write([]byte(`{"access_token":"new","refresh_token":"r2","expires_in":14400,"scope":["user:read:chat"]}`))
	})

	if err := m.Ensure(context.Background()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got := m.current(); got.AccessToken != "new" || got.RefreshToken != "r2" || !got.fresh() {
		t.Fatalf("token after refresh = %+v", got)
	}
	reloaded, _ := Open(Config{ClientID: "cid", TokenPath: path})
	if reloaded.AccessToken() != "new" {
		t.Fatal("refreshed token was not cached")
	}
}

func TestRefreshFailureKeepsToken(t *testing.T) {
	m, _ := Open(Config{ClientID: "cid", TokenPath: filepath.Join(t.TempDir(), "t.json")})
	m.token = Token{AccessToken: "old", RefreshToken: "r1"}
	fakeTwitch(t, m, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"status":400,"message":"Invalid refresh token"}`, http.StatusBadRequest)
	})
	if err := m.Ensure(context.Background()); err == nil {
		t.Fatal("expected a refresh error")
	}
	if m.AccessToken() != "old" {
		t.Fatal("a failed refresh must not drop the current token")
	}
}

func TestPollToken(t *testing.T) {
	m, _ := Open(Config{ClientID: "cid", TokenPath: filepath.Join(t.TempDir(), "t.json")})
	reply := ""
	code := http.StatusBadRequest
	fakeTwitch(t, m, func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != deviceGrant || r.Form.Get("device_code") != "dc" {
			t.Errorf("unexpected poll: %v", r.Form)
		}
		w.WriteHeader(code)
		w.Write([]byte(reply))
	})
	for _, c := range []struct {
		code    int
		reply   string
		want    pollStatus
		wantErr bool
	}{
		{http.StatusBadRequest, `{"status":400,"message":"authorization_pending"}`, pollPending, false},
		{http.StatusBadRequest, `{"status":400,"message":"slow_down"}`, pollSlowDown, false},
		{http.StatusBadRequest, `{"status":400,"message":"invalid device code"}`, pollPending, true},
		{http.StatusOK, `{"access_token":"a","refresh_token":"r","expires_in":60}`, pollAuthorized, false},
	} {
		code, reply = c.code, c.reply
		tok, status, err := m.pollToken(context.Background(), "dc")
		if status != c.want || (err != nil) != c.wantErr {
			t.Errorf("reply %s: status %v err %v, want %v (error %v)", c.reply, status, err, c.want, c.wantErr)
		}
		if c.want == pollAuthorized && tok.AccessToken != "a" {
			t.Errorf("authorized poll returned token %+v", tok)
		}
	}
}
