// Package auth gets Twitch user tokens with the device-code flow for a Public
// app (no client secret), caches them encrypted where the platform allows, and
// refreshes them before they expire.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

func log() *zap.SugaredLogger { return zap.S().Named("auth") }

const (
	deviceEndpoint = "https://id.twitch.tv/oauth2/device"
	tokenEndpoint  = "https://id.twitch.tv/oauth2/token"

	deviceGrant  = "urn:ietf:params:oauth:grant-type:device_code"
	refreshGrant = "refresh_token"

	// refreshSkew refreshes this long before expiry.
	refreshSkew = 10 * time.Minute
)

// DefaultScopes are the bot account's scopes.
var DefaultScopes = []string{
	"user:read:chat",
	"user:write:chat",
	// Twitch's shoutout card.
	"moderator:manage:shoutouts",
	"moderator:manage:banned_users",
	"moderator:manage:chat_messages",
	"channel:read:subscriptions",
	"moderator:read:followers",
	// Lists lurkers, so they earn watch time.
	"moderator:read:chatters",
}

// BroadcasterScopes are granted by the channel owner, into a separate token
// (`lightspeed --auth-broadcaster`).
var BroadcasterScopes = []string{
	// Subscriber EventSub events.
	"channel:read:subscriptions",
	// The stimulus reward and its redemptions.
	"channel:manage:redemptions",
}

// ErrNoToken means no token is cached; run the device login.
var ErrNoToken = errors.New("no stored token; run the device login flow")

// Config configures a Manager.
type Config struct {
	ClientID  string
	Scopes    []string // empty means DefaultScopes
	TokenPath string
}

// Token is the cached credential set.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	Scopes       []string  `json:"scopes"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// fresh reports whether the access token exists and isn't about to expire.
func (t Token) fresh() bool {
	return t.AccessToken != "" && time.Now().Add(refreshSkew).Before(t.ExpiresAt)
}

// Manager holds one token and its cache file.
type Manager struct {
	cfg    Config
	client *http.Client

	mu    sync.RWMutex
	token Token
}

// Open returns a Manager with any cached token loaded. A missing cache is fine;
// one that can't be decrypted or parsed is logged and treated as no token.
func Open(cfg Config) (*Manager, error) {
	if len(cfg.Scopes) == 0 {
		cfg.Scopes = DefaultScopes
	}
	m := &Manager{cfg: cfg, client: &http.Client{Timeout: 15 * time.Second}}

	raw, err := os.ReadFile(cfg.TokenPath)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	data, err := unprotect(raw)
	if err != nil {
		log().Warnw("could not decrypt the token cache; log in again", "path", cfg.TokenPath, "err", err)
		return m, nil
	}
	if err := json.Unmarshal(data, &m.token); err != nil {
		log().Warnw("the token cache is not valid JSON; log in again", "path", cfg.TokenPath, "err", err)
		m.token = Token{}
	}
	return m, nil
}

// AccessToken returns the current access token, or "".
func (m *Manager) AccessToken() string {
	return m.current().AccessToken
}

// MissingScopes reports which of want the token lacks.
func (m *Manager) MissingScopes(want []string) []string {
	have := m.current().Scopes
	var missing []string
	for _, w := range want {
		if !slices.Contains(have, w) {
			missing = append(missing, w)
		}
	}
	return missing
}

// Ensure refreshes the token if it is about to expire. With nothing cached it
// returns ErrNoToken; it never starts a login.
func (m *Manager) Ensure(ctx context.Context) error {
	t := m.current()
	switch {
	case t.fresh():
		return nil
	case t.RefreshToken == "":
		return ErrNoToken
	}
	return m.refresh(ctx)
}

// RunRefresher refreshes the token ahead of expiry until ctx is cancelled.
func (m *Manager) RunRefresher(ctx context.Context) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if t := m.current(); t.fresh() || t.RefreshToken == "" {
			continue
		}
		if err := m.refresh(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			// Retried every minute, logged every 15.
			failures++
			if failures == 1 || failures%15 == 0 {
				log().Errorw("token refresh failed; retrying every minute (if this persists, log in again)",
					"path", m.cfg.TokenPath, "attempts", failures, "err", err)
			}
			continue
		}
		if failures > 0 {
			log().Infow("token refresh recovered", "path", m.cfg.TokenPath, "after_attempts", failures)
			failures = 0
		}
		log().Infow("refreshed token", "path", m.cfg.TokenPath)
	}
}

// DeviceLogin prints a URL and code, polls until the user approves, and caches
// the token.
func (m *Manager) DeviceLogin(ctx context.Context) error {
	var dc struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	form := url.Values{"client_id": {m.cfg.ClientID}, "scopes": {strings.Join(m.cfg.Scopes, " ")}}
	if err := m.postForm(ctx, deviceEndpoint, form, &dc); err != nil {
		return fmt.Errorf("request device code: %w", err)
	}
	if dc.DeviceCode == "" {
		return errors.New("empty device code from Twitch")
	}

	fmt.Println()
	fmt.Println("  ┌─ Lightspeed authorization ───────────────────────")
	fmt.Printf("  │  1. Open: %s\n", dc.VerificationURI)
	fmt.Printf("  │  2. Enter code: %s\n", dc.UserCode)
	fmt.Println("  └──────────────────────────────────────────────────────────")
	fmt.Println()

	interval := time.Duration(max(dc.Interval, 1)) * time.Second
	deadline := time.Now().Add(time.Duration(dc.ExpiresIn) * time.Second)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		if time.Now().After(deadline) {
			return errors.New("device code expired before authorization")
		}
		t, status, err := m.pollToken(ctx, dc.DeviceCode)
		switch {
		case err != nil:
			return err
		case status == pollSlowDown:
			// RFC 8628: slow down by 5 seconds.
			interval += 5 * time.Second
			tick.Reset(interval)
		case status == pollAuthorized:
			if err := m.update(t); err != nil {
				return err
			}
			fmt.Println("Authorization complete. Token saved.")
			return nil
		}
	}
}

// pollStatus is the outcome of one device-code poll.
type pollStatus int

const (
	pollPending pollStatus = iota
	pollSlowDown
	pollAuthorized
)

// pollToken asks once whether the user has approved.
func (m *Manager) pollToken(ctx context.Context, deviceCode string) (Token, pollStatus, error) {
	form := url.Values{
		"client_id":   {m.cfg.ClientID},
		"scopes":      {strings.Join(m.cfg.Scopes, " ")},
		"device_code": {deviceCode},
		"grant_type":  {deviceGrant},
	}
	status, body, err := m.post(ctx, tokenEndpoint, form)
	if err != nil {
		if ctx.Err() != nil {
			return Token{}, pollPending, ctx.Err()
		}
		// A network blip shouldn't abort the login; the next tick retries.
		log().Warnw("could not reach Twitch; still waiting for authorization", "err", err)
		return Token{}, pollPending, nil
	}
	var tr tokenResponse
	_ = json.Unmarshal(body, &tr)
	if status == http.StatusOK {
		return tr.token(), pollAuthorized, nil
	}
	// Twitch reports waiting states in the message.
	switch msg := strings.ToLower(tr.Message); {
	case strings.Contains(msg, "authorization_pending"):
		return Token{}, pollPending, nil
	case strings.Contains(msg, "slow_down"):
		return Token{}, pollSlowDown, nil
	}
	return Token{}, pollPending, fmt.Errorf("token poll failed (%d): %s", status, strings.TrimSpace(string(body)))
}

// refresh exchanges the single-use refresh token for a new token and caches it.
func (m *Manager) refresh(ctx context.Context) error {
	old := m.current().RefreshToken
	if old == "" {
		return ErrNoToken
	}
	form := url.Values{
		"grant_type":    {refreshGrant},
		"refresh_token": {old},
		"client_id":     {m.cfg.ClientID},
	}
	var tr tokenResponse
	if err := m.postForm(ctx, tokenEndpoint, form, &tr); err != nil {
		return fmt.Errorf("refresh token: %w", err)
	}
	if tr.AccessToken == "" {
		return fmt.Errorf("refresh returned no access token: %s", tr.Message)
	}
	t := tr.token()
	if t.RefreshToken == "" {
		t.RefreshToken = old // Twitch didn't rotate it
	}
	if err := m.update(t); err != nil {
		// The new token is live; only the cache is stale.
		log().Warnw("refreshed token could not be saved; it will be refreshed again after a restart", "path", m.cfg.TokenPath, "err", err)
	}
	return nil
}

// current returns a copy of the token.
func (m *Manager) current() Token {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.token
}

// update makes t current and writes it to the cache.
func (m *Manager) update(t Token) error {
	m.mu.Lock()
	m.token = t
	m.mu.Unlock()
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	blob, err := protect(data)
	if err != nil {
		return fmt.Errorf("encrypt token: %w", err)
	}
	return os.WriteFile(m.cfg.TokenPath, blob, 0o600)
}

// tokenResponse is the token endpoint's reply. Message is set on errors.
type tokenResponse struct {
	AccessToken  string   `json:"access_token"`
	RefreshToken string   `json:"refresh_token"`
	ExpiresIn    int      `json:"expires_in"`
	Scope        []string `json:"scope"`
	Message      string   `json:"message"`
}

func (tr tokenResponse) token() Token {
	return Token{
		AccessToken:  tr.AccessToken,
		RefreshToken: tr.RefreshToken,
		Scopes:       tr.Scope,
		ExpiresAt:    time.Now().Add(time.Duration(tr.ExpiresIn) * time.Second),
	}
}

// post sends a form and returns the status and body (capped at 64 KiB).
func (m *Manager) post(ctx context.Context, endpoint string, form url.Values) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return resp.StatusCode, body, err
}

// postForm sends a form and decodes a 2xx reply into out.
func (m *Manager) postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	status, body, err := m.post(ctx, endpoint, form)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("status %d: %s", status, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}
