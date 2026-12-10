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
		Scopes:       BotScopes,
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
	err := m.Ensure(context.Background())
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("a refused refresh token should be ErrReauthRequired, got %v", err)
	}
	if m.AccessToken() != "old" {
		t.Fatal("a failed refresh must not drop the current token")
	}
}

// TestTransientRefreshFailureIsRetryable: an outage is not a reason to log in
// again.
func TestTransientRefreshFailureIsRetryable(t *testing.T) {
	m, _ := Open(Config{ClientID: "cid", TokenPath: filepath.Join(t.TempDir(), "t.json")})
	m.token = Token{AccessToken: "old", RefreshToken: "r1"}
	fakeTwitch(t, m, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream down", http.StatusServiceUnavailable)
	})
	if err := m.Ensure(context.Background()); err == nil || errors.Is(err, ErrReauthRequired) {
		t.Fatalf("a 503 should be a retryable error, got %v", err)
	}
}

// TestValidate: a live token reports its account; a dead one is refreshed
// once and validated again.
func TestValidate(t *testing.T) {
	m, _ := Open(Config{ClientID: "cid", TokenPath: filepath.Join(t.TempDir(), "t.json")})
	m.token = Token{AccessToken: "revoked", RefreshToken: "r1", ExpiresAt: time.Now().Add(time.Hour)}
	var refreshes int
	fakeTwitch(t, m, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/validate":
			if r.Header.Get("Authorization") != "OAuth new" {
				http.Error(w, `{"status":401,"message":"invalid access token"}`, http.StatusUnauthorized)
				return
			}
			w.Write([]byte(`{"client_id":"cid","login":"thebot","user_id":"999","scopes":[],"expires_in":5000}`))
		case "/oauth2/token":
			refreshes++
			w.Write([]byte(`{"access_token":"new","refresh_token":"r2","expires_in":14400}`))
		default:
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
	})

	id, err := m.Validate(context.Background())
	if err != nil || id != (Identity{UserID: "999", Login: "thebot"}) {
		t.Fatalf("Validate = %+v, %v", id, err)
	}
	if refreshes != 1 || m.AccessToken() != "new" {
		t.Fatalf("refreshes = %d, token = %q; want one refresh to the new token", refreshes, m.AccessToken())
	}
	if _, err := m.Validate(context.Background()); err != nil || refreshes != 1 {
		t.Fatalf("a live token should validate without another refresh: %v, refreshes = %d", err, refreshes)
	}
}

// TestValidateRevokedLogin: when the refresh is refused too, the caller is told
// to log in again.
func TestValidateRevokedLogin(t *testing.T) {
	m, _ := Open(Config{ClientID: "cid", TokenPath: filepath.Join(t.TempDir(), "t.json")})
	m.token = Token{AccessToken: "revoked", RefreshToken: "r1", ExpiresAt: time.Now().Add(time.Hour)}
	fakeTwitch(t, m, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oauth2/validate" {
			http.Error(w, `{"status":401,"message":"invalid access token"}`, http.StatusUnauthorized)
			return
		}
		http.Error(w, `{"status":400,"message":"Invalid refresh token"}`, http.StatusBadRequest)
	})
	if _, err := m.Validate(context.Background()); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("err = %v, want ErrReauthRequired", err)
	}
}

// TestDeviceLoginRejectsWrongAccount: a login that must come from one account
// is not saved when another approves it.
func TestDeviceLoginRejectsWrongAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.json")
	m, _ := Open(Config{ClientID: "cid", TokenPath: path})
	fakeTwitch(t, m, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth2/device":
			w.Write([]byte(`{"device_code":"dc","user_code":"ABCD","verification_uri":"https://example.invalid","expires_in":60,"interval":1}`))
		case "/oauth2/token":
			w.Write([]byte(`{"access_token":"a","refresh_token":"r","expires_in":14400}`))
		case "/oauth2/validate":
			w.Write([]byte(`{"login":"thebot","user_id":"999"}`))
		}
	})

	id, err := m.DeviceLogin(context.Background(), "TheStreamer")
	if !errors.Is(err, ErrWrongAccount) || id.Login != "thebot" {
		t.Fatalf("DeviceLogin = %+v, %v; want ErrWrongAccount naming thebot", id, err)
	}
	if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("the wrong account's token was saved")
	}
	if id, err := m.DeviceLogin(context.Background(), "THEBOT"); err != nil || id.UserID != "999" {
		t.Fatalf("matching account: %+v, %v", id, err)
	}
	if reloaded, _ := Open(Config{ClientID: "cid", TokenPath: path}); reloaded.AccessToken() != "a" {
		t.Fatal("the right account's token was not saved")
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
