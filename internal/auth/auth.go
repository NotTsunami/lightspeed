// Package auth gets Twitch user tokens with the device-code flow for a Public
// app (no client secret), caches them encrypted where the platform allows,
// refreshes them before they expire, and validates them with Twitch.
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

	"github.com/NotTsunami/lightspeed/internal/fsutil"
)

func log() *zap.SugaredLogger { return zap.S().Named("auth") }

const (
	deviceEndpoint   = "https://id.twitch.tv/oauth2/device"
	tokenEndpoint    = "https://id.twitch.tv/oauth2/token"
	validateEndpoint = "https://id.twitch.tv/oauth2/validate"

	deviceGrant  = "urn:ietf:params:oauth:grant-type:device_code"
	refreshGrant = "refresh_token"

	// refreshSkew refreshes this long before expiry.
	refreshSkew = 10 * time.Minute

	// validateEvery is how often Twitch requires a running app to validate its
	// tokens.
	validateEvery = time.Hour
)

// BotScopes are the bot account's scopes (`lightspeed --auth`).
var BotScopes = []string{
	// Chat, and the sub and gift notices that appear in it.
	"user:read:chat",
	"user:write:chat",
	// Twitch's shoutout card.
	"moderator:manage:shoutouts",
	"moderator:manage:banned_users",
	"moderator:manage:chat_messages",
	"moderator:read:followers",
	// Lists lurkers, so they earn watch time.
	"moderator:read:chatters",
}

// BroadcasterScopes are granted by the channel owner, into a separate token
// (`lightspeed --auth-broadcaster`). Only the stimulus redeem needs it.
var BroadcasterScopes = []string{
	// The stimulus reward and its redemptions.
	"channel:manage:redemptions",
}

var (
	// ErrNoToken means no token is cached; run the device login.
	ErrNoToken = errors.New("no stored token; run the device login flow")

	// ErrReauthRequired means Twitch rejected the saved login for good (it was
	// revoked, or sat unused past the refresh token's lifetime). Retrying cannot
	// help; the device login must be run again.
	ErrReauthRequired = errors.New("the saved Twitch login is no longer valid")

	// ErrWrongAccount means a device login was approved by a different account
	// than the one required.
	ErrWrongAccount = errors.New("approved by the wrong Twitch account")

	// errInvalidToken is Twitch's answer to validating a dead access token.
	errInvalidToken = errors.New("access token is not valid")
)

// Config configures a Manager.
type Config struct {
	ClientID  string
	Scopes    []string // requested by the device login
	TokenPath string
}

// Identity is the Twitch account a token belongs to.
type Identity struct {
	UserID string
	Login  string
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

// Validate checks the token with Twitch and returns the account it belongs to.
// Twitch requires this at startup and hourly. A token Twitch no longer accepts
// is refreshed once; if that fails for good the error is ErrReauthRequired.
func (m *Manager) Validate(ctx context.Context) (Identity, error) {
	id, err := m.validate(ctx, m.AccessToken())
	if !errors.Is(err, errInvalidToken) {
		return id, err
	}
	if err := m.refresh(ctx); err != nil {
		return Identity{}, err
	}
	return m.validate(ctx, m.AccessToken())
}

// validate asks Twitch who accessToken belongs to.
func (m *Manager) validate(ctx context.Context, accessToken string) (Identity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, validateEndpoint, nil)
	if err != nil {
		return Identity{}, err
	}
	req.Header.Set("Authorization", "OAuth "+accessToken)
	resp, err := m.client.Do(req)
	if err != nil {
		return Identity{}, fmt.Errorf("validate token: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return Identity{}, fmt.Errorf("validate token: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var v struct {
			UserID string `json:"user_id"`
			Login  string `json:"login"`
		}
		if err := json.Unmarshal(body, &v); err != nil || v.UserID == "" {
			return Identity{}, fmt.Errorf("validate token: unexpected reply: %s", strings.TrimSpace(string(body)))
		}
		return Identity{UserID: v.UserID, Login: v.Login}, nil
	case http.StatusUnauthorized:
		return Identity{}, errInvalidToken
	default:
		return Identity{}, fmt.Errorf("validate token: status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
}

// RunRefresher keeps the token usable until ctx is cancelled: it refreshes
// ahead of expiry and validates hourly. It returns nil when ctx ends, or
// ErrReauthRequired once Twitch has rejected the login for good.
func (m *Manager) RunRefresher(ctx context.Context) error {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	validated := time.Now() // the caller validated at startup
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		t := m.current()
		if t.RefreshToken == "" {
			continue
		}
		var err error
		switch {
		case !t.fresh():
			if err = m.refresh(ctx); err == nil {
				validated = time.Now() // a token Twitch just issued is valid
				log().Infow("refreshed token", "path", m.cfg.TokenPath)
			}
		case time.Since(validated) >= validateEvery:
			if _, err = m.Validate(ctx); err == nil {
				validated = time.Now()
			}
		default:
			continue
		}
		switch {
		case err == nil:
			if failures > 0 {
				log().Infow("token check recovered", "path", m.cfg.TokenPath, "after_attempts", failures)
				failures = 0
			}
		case ctx.Err() != nil:
			return nil
		case errors.Is(err, ErrReauthRequired):
			return err
		default:
			// A network or Twitch outage: retried every minute, logged every 15.
			failures++
			if failures == 1 || failures%15 == 0 {
				log().Warnw("could not refresh or validate the token; retrying every minute",
					"path", m.cfg.TokenPath, "attempts", failures, "err", err)
			}
		}
	}
}

// DeviceLogin prints a URL and code, polls until the user approves, caches the
// token, and returns the account that approved. When wantLogin is set, that
// account must be the one approving: any other fails with ErrWrongAccount and
// its token is not saved.
func (m *Manager) DeviceLogin(ctx context.Context, wantLogin string) (Identity, error) {
	var dc struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	form := url.Values{"client_id": {m.cfg.ClientID}, "scopes": {strings.Join(m.cfg.Scopes, " ")}}
	if err := m.postForm(ctx, deviceEndpoint, form, &dc); err != nil {
		return Identity{}, fmt.Errorf("request device code: %w", err)
	}
	if dc.DeviceCode == "" {
		return Identity{}, errors.New("empty device code from Twitch")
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
			return Identity{}, ctx.Err()
		case <-tick.C:
		}
		if time.Now().After(deadline) {
			return Identity{}, errors.New("device code expired before authorization")
		}
		t, status, err := m.pollToken(ctx, dc.DeviceCode)
		switch {
		case err != nil:
			return Identity{}, err
		case status == pollSlowDown:
			// RFC 8628: slow down by 5 seconds.
			interval += 5 * time.Second
			tick.Reset(interval)
		case status == pollAuthorized:
			id, err := m.validate(ctx, t.AccessToken)
			if err != nil {
				return Identity{}, fmt.Errorf("check the new token: %w", err)
			}
			if wantLogin != "" && !strings.EqualFold(id.Login, wantLogin) {
				return id, fmt.Errorf("%w: %s approved, but it must be %s", ErrWrongAccount, id.Login, wantLogin)
			}
			return id, m.update(t)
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
// A refresh token Twitch refuses is ErrReauthRequired; anything else (network,
// 5xx, rate limit) is worth retrying.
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
	status, body, err := m.post(ctx, tokenEndpoint, form)
	if err != nil {
		return fmt.Errorf("refresh token: %w", err)
	}
	var tr tokenResponse
	_ = json.Unmarshal(body, &tr)
	switch {
	case status >= 400 && status < 500 && status != http.StatusTooManyRequests:
		return fmt.Errorf("%w: Twitch refused the refresh token (%d %s)", ErrReauthRequired, status, tr.Message)
	case status != http.StatusOK:
		return fmt.Errorf("refresh token: status %d: %s", status, strings.TrimSpace(string(body)))
	case tr.AccessToken == "":
		return fmt.Errorf("refresh returned no access token: %s", strings.TrimSpace(string(body)))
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

// update makes t current and writes it to the cache. The write is atomic:
// refresh tokens are single-use, so a truncated cache would mean logging in
// again.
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
	return fsutil.WriteFile(m.cfg.TokenPath, blob, 0o600)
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
