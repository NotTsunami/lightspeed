// Package helix is a minimal Twitch Helix client covering only what the bot
// uses.
package helix

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"go.uber.org/zap"
)

func log() *zap.SugaredLogger { return zap.S().Named("helix") }

const base = "https://api.twitch.tv/helix"

// Client talks to Helix. It reads the token per request, so refreshes apply.
type Client struct {
	clientID string
	token    func() string
	http     *http.Client
}

// New constructs a Client. tokenFn returns the current access token.
func New(clientID string, tokenFn func() string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	return &Client{clientID: clientID, token: tokenFn, http: httpClient}
}

// do sends an authenticated request; the caller closes the body. A 429 is
// retried once after Twitch's reset time.
func (c *Client) do(ctx context.Context, method, endpoint string, query url.Values, body any) (*http.Response, error) {
	u := base + endpoint
	if len(query) > 0 {
		u += "?" + query.Encode()
	}

	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}

	for attempt := 0; ; attempt++ {
		var reader io.Reader
		if payload != nil {
			reader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, reader)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Client-Id", c.clientID)
		req.Header.Set("Authorization", "Bearer "+c.token())
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests || attempt > 0 {
			return resp, nil
		}
		wait := retryDelay(resp.Header.Get("Ratelimit-Reset"), time.Now())
		resp.Body.Close()
		log().Warnw("rate limited by Twitch; retrying", "endpoint", endpoint, "in", wait)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// retryDelay turns a Ratelimit-Reset header (Unix seconds) into a wait,
// clamped to 0.5 to 10 seconds.
func retryDelay(reset string, now time.Time) time.Duration {
	const minWait, maxWait = 500 * time.Millisecond, 10 * time.Second
	sec, err := strconv.ParseInt(reset, 10, 64)
	if err != nil {
		return time.Second
	}
	return min(max(time.Unix(sec, 0).Sub(now), minWait), maxWait)
}

// APIError is a Helix response with an unexpected status.
type APIError struct {
	Path   string
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("helix %s: %d %s", e.Path, e.Status, e.Body)
}

// HTTPStatus lets callers tell a refusal (4xx) from an outage without
// importing this package.
func (e *APIError) HTTPStatus() int { return e.Status }

func apiError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	return &APIError{Path: resp.Request.URL.Path, Status: resp.StatusCode, Body: string(bytes.TrimSpace(b))}
}

// call sends a request, requires status want, and decodes the JSON reply into
// out when out is non-nil.
func (c *Client) call(ctx context.Context, method, endpoint string, query url.Values, body any, want int, out any) error {
	resp, err := c.do(ctx, method, endpoint, query, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		return apiError(resp)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// data calls an endpoint that answers 200 with a "data" list.
func data[T any](ctx context.Context, c *Client, method, endpoint string, query url.Values, body any) ([]T, error) {
	var out struct {
		Data []T `json:"data"`
	}
	err := c.call(ctx, method, endpoint, query, body, http.StatusOK, &out)
	return out.Data, err
}

// ErrUserNotFound means no account has the login.
var ErrUserNotFound = errors.New("no such user")

// User is a subset of the /users response.
type User struct {
	ID    string `json:"id"`
	Login string `json:"login"`
	Name  string `json:"display_name"`
}

// GetUserByLogin resolves a login. An empty login returns the token's owner.
func (c *Client) GetUserByLogin(ctx context.Context, login string) (User, error) {
	q := url.Values{}
	if login != "" {
		q.Set("login", login)
	}
	users, err := data[User](ctx, c, http.MethodGet, "/users", q, nil)
	if err != nil {
		return User{}, err
	}
	if len(users) == 0 {
		return User{}, fmt.Errorf("%w: %q", ErrUserNotFound, login)
	}
	return users[0], nil
}

// DeleteMessage removes a chat message. Needs moderator:manage:chat_messages.
func (c *Client) DeleteMessage(ctx context.Context, broadcasterID, moderatorID, messageID string) error {
	q := url.Values{
		"broadcaster_id": {broadcasterID},
		"moderator_id":   {moderatorID},
		"message_id":     {messageID},
	}
	return c.call(ctx, http.MethodDelete, "/moderation/chat", q, nil, http.StatusNoContent, nil)
}

// Timeout times a user out. A duration <= 0 is a permanent ban. Needs
// moderator:manage:banned_users.
func (c *Client) Timeout(ctx context.Context, broadcasterID, moderatorID, userID string, seconds int, reason string) error {
	type banData struct {
		UserID   string `json:"user_id"`
		Duration int    `json:"duration,omitempty"`
		Reason   string `json:"reason,omitempty"`
	}
	payload := map[string]banData{"data": {UserID: userID, Duration: seconds, Reason: reason}}
	q := url.Values{"broadcaster_id": {broadcasterID}, "moderator_id": {moderatorID}}
	return c.call(ctx, http.MethodPost, "/moderation/bans", q, payload, http.StatusOK, nil)
}

// FollowedAt returns when userID followed; false when they don't. Needs
// moderator:read:followers.
func (c *Client) FollowedAt(ctx context.Context, broadcasterID, userID string) (time.Time, bool, error) {
	q := url.Values{"broadcaster_id": {broadcasterID}, "user_id": {userID}}
	follows, err := data[struct {
		FollowedAt time.Time `json:"followed_at"`
	}](ctx, c, http.MethodGet, "/channels/followers", q, nil)
	if err != nil || len(follows) == 0 {
		return time.Time{}, false, err
	}
	return follows[0].FollowedAt, true, nil
}

// StreamStartedAt returns when the current stream went live; false when
// offline.
func (c *Client) StreamStartedAt(ctx context.Context, broadcasterID string) (time.Time, bool, error) {
	streams, err := data[struct {
		StartedAt time.Time `json:"started_at"`
	}](ctx, c, http.MethodGet, "/streams", url.Values{"user_id": {broadcasterID}}, nil)
	if err != nil || len(streams) == 0 {
		return time.Time{}, false, err
	}
	return streams[0].StartedAt, true, nil
}

// GetChatters returns everyone in chat, across all pages. Needs
// moderator:read:chatters.
func (c *Client) GetChatters(ctx context.Context, broadcasterID, moderatorID string) ([]User, error) {
	var all []User
	q := url.Values{
		"broadcaster_id": {broadcasterID},
		"moderator_id":   {moderatorID},
		"first":          {"1000"},
	}
	for {
		var page struct {
			Data []struct {
				UserID    string `json:"user_id"`
				UserLogin string `json:"user_login"`
				UserName  string `json:"user_name"`
			} `json:"data"`
			Pagination struct {
				Cursor string `json:"cursor"`
			} `json:"pagination"`
		}
		if err := c.call(ctx, http.MethodGet, "/chat/chatters", q, nil, http.StatusOK, &page); err != nil {
			return nil, err
		}
		for _, d := range page.Data {
			all = append(all, User{ID: d.UserID, Login: d.UserLogin, Name: d.UserName})
		}
		if page.Pagination.Cursor == "" {
			return all, nil
		}
		q.Set("after", page.Pagination.Cursor)
	}
}

// CustomReward is a channel-point reward.
type CustomReward struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// GetCustomRewards lists the channel's rewards; onlyManageable limits it to
// this app's own. Needs channel:manage:redemptions (or :read:).
func (c *Client) GetCustomRewards(ctx context.Context, broadcasterID string, onlyManageable bool) ([]CustomReward, error) {
	q := url.Values{"broadcaster_id": {broadcasterID}}
	if onlyManageable {
		q.Set("only_manageable_rewards", "true")
	}
	return data[CustomReward](ctx, c, http.MethodGet, "/channel_points/custom_rewards", q, nil)
}

// CreateCustomReward creates a reward owned by this app, without viewer text
// input. Twitch rejects a title already in use. Needs channel:manage:redemptions.
func (c *Client) CreateCustomReward(ctx context.Context, broadcasterID, title string, cost int, prompt string) (CustomReward, error) {
	body := map[string]any{"title": title, "cost": cost}
	if prompt != "" {
		body["prompt"] = prompt
		body["is_user_input_required"] = false
	}
	q := url.Values{"broadcaster_id": {broadcasterID}}
	rewards, err := data[CustomReward](ctx, c, http.MethodPost, "/channel_points/custom_rewards", q, body)
	if err != nil {
		return CustomReward{}, err
	}
	if len(rewards) == 0 {
		return CustomReward{}, errors.New("create custom reward: empty response")
	}
	return rewards[0], nil
}

// UpdateRedemptionStatus marks a redemption FULFILLED or CANCELED (refunding
// the viewer). The reward must belong to this app.
func (c *Client) UpdateRedemptionStatus(ctx context.Context, broadcasterID, rewardID, redemptionID, status string) error {
	q := url.Values{
		"broadcaster_id": {broadcasterID},
		"reward_id":      {rewardID},
		"id":             {redemptionID},
	}
	return c.call(ctx, http.MethodPatch, "/channel_points/custom_rewards/redemptions", q,
		map[string]string{"status": status}, http.StatusOK, nil)
}

// Subscribe creates an EventSub subscription on a WebSocket session.
func (c *Client) Subscribe(ctx context.Context, subType, version string, condition map[string]string, sessionID string) error {
	payload := map[string]any{
		"type":      subType,
		"version":   version,
		"condition": condition,
		"transport": map[string]string{"method": "websocket", "session_id": sessionID},
	}
	resp, err := c.do(ctx, http.MethodPost, "/eventsub/subscriptions", nil, payload)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 409 means it already exists.
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusConflict {
		return nil
	}
	return apiError(resp)
}

// SendChatMessage posts to broadcasterID's chat as senderID. A message Twitch
// accepts but drops (AutoMod, followers-only) is an error with its reason.
// Needs user:write:chat.
func (c *Client) SendChatMessage(ctx context.Context, broadcasterID, senderID, message string) error {
	body := map[string]string{
		"broadcaster_id": broadcasterID,
		"sender_id":      senderID,
		"message":        message,
	}
	sent, err := data[struct {
		IsSent     bool `json:"is_sent"`
		DropReason *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"drop_reason"`
	}](ctx, c, http.MethodPost, "/chat/messages", nil, body)
	switch {
	case err != nil:
		return fmt.Errorf("send chat message: %w", err)
	case len(sent) == 0 || sent[0].IsSent:
		return nil
	case sent[0].DropReason != nil:
		return fmt.Errorf("message dropped by Twitch: %s (%s)", sent[0].DropReason.Message, sent[0].DropReason.Code)
	}
	return errors.New("message dropped by Twitch")
}

// Channel is the part of /channels used for shoutouts.
type Channel struct {
	Game  string `json:"game_name"`
	Title string `json:"title"`
}

// GetChannel returns a channel's current or last category and title.
func (c *Client) GetChannel(ctx context.Context, broadcasterID string) (Channel, error) {
	channels, err := data[Channel](ctx, c, http.MethodGet, "/channels", url.Values{"broadcaster_id": {broadcasterID}}, nil)
	if err != nil {
		return Channel{}, err
	}
	if len(channels) == 0 {
		return Channel{}, fmt.Errorf("no channel found for id %s", broadcasterID)
	}
	return channels[0], nil
}

// Shoutout fires Twitch's shoutout card: live only, one per 2 minutes, once
// per hour per target. Needs moderator:manage:shoutouts.
func (c *Client) Shoutout(ctx context.Context, fromID, toID, moderatorID string) error {
	q := url.Values{
		"from_broadcaster_id": {fromID},
		"to_broadcaster_id":   {toID},
		"moderator_id":        {moderatorID},
	}
	return c.call(ctx, http.MethodPost, "/chat/shoutouts", q, nil, http.StatusNoContent, nil)
}

// SharedChatActive reports whether the channel is in a shared-chat session.
func (c *Client) SharedChatActive(ctx context.Context, broadcasterID string) (bool, error) {
	sessions, err := data[json.RawMessage](ctx, c, http.MethodGet, "/shared_chat/session", url.Values{"broadcaster_id": {broadcasterID}}, nil)
	return len(sessions) > 0, err
}
