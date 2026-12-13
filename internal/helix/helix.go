// Package helix is a minimal Twitch Helix client covering only what the bot
// uses. A Client makes the calls that concern no particular channel; its
// Channel makes the rest, as one account in one channel.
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

// Channel is a Client acting in one channel as one account: the bot, which
// chats there and moderates it.
type Channel struct {
	*Client
	broadcasterID string
	userID        string
}

// Channel binds the client to broadcasterID's channel, acting as userID.
func (c *Client) Channel(broadcasterID, userID string) *Channel {
	return &Channel{Client: c, broadcasterID: broadcasterID, userID: userID}
}

// moderated is the query every moderator-scoped call starts from.
func (ch *Channel) moderated() url.Values {
	return url.Values{"broadcaster_id": {ch.broadcasterID}, "moderator_id": {ch.userID}}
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

// GetUserByLogin resolves a login.
func (c *Client) GetUserByLogin(ctx context.Context, login string) (User, error) {
	users, err := data[User](ctx, c, http.MethodGet, "/users", url.Values{"login": {login}}, nil)
	if err != nil {
		return User{}, err
	}
	if len(users) == 0 {
		return User{}, fmt.Errorf("%w: %q", ErrUserNotFound, login)
	}
	return users[0], nil
}

// DeleteMessage removes a chat message. Needs moderator:manage:chat_messages.
func (ch *Channel) DeleteMessage(ctx context.Context, messageID string) error {
	q := ch.moderated()
	q.Set("message_id", messageID)
	return ch.call(ctx, http.MethodDelete, "/moderation/chat", q, nil, http.StatusNoContent, nil)
}

// Timeout times a user out. A duration <= 0 is a permanent ban. Needs
// moderator:manage:banned_users.
func (ch *Channel) Timeout(ctx context.Context, userID string, seconds int, reason string) error {
	type banData struct {
		UserID   string `json:"user_id"`
		Duration int    `json:"duration,omitempty"`
		Reason   string `json:"reason,omitempty"`
	}
	payload := map[string]banData{"data": {UserID: userID, Duration: seconds, Reason: reason}}
	return ch.call(ctx, http.MethodPost, "/moderation/bans", ch.moderated(), payload, http.StatusOK, nil)
}

// FollowedAt returns when userID followed the channel; false when they don't.
// Needs moderator:read:followers.
func (ch *Channel) FollowedAt(ctx context.Context, userID string) (time.Time, bool, error) {
	q := url.Values{"broadcaster_id": {ch.broadcasterID}, "user_id": {userID}}
	follows, err := data[struct {
		FollowedAt time.Time `json:"followed_at"`
	}](ctx, ch.Client, http.MethodGet, "/channels/followers", q, nil)
	if err != nil || len(follows) == 0 {
		return time.Time{}, false, err
	}
	return follows[0].FollowedAt, true, nil
}

// StreamStartedAt returns when the current stream went live; false when
// offline.
func (ch *Channel) StreamStartedAt(ctx context.Context) (time.Time, bool, error) {
	streams, err := data[struct {
		StartedAt time.Time `json:"started_at"`
	}](ctx, ch.Client, http.MethodGet, "/streams", url.Values{"user_id": {ch.broadcasterID}}, nil)
	if err != nil || len(streams) == 0 {
		return time.Time{}, false, err
	}
	return streams[0].StartedAt, true, nil
}

// Chatters returns everyone in chat, across all pages. Needs
// moderator:read:chatters.
func (ch *Channel) Chatters(ctx context.Context) ([]User, error) {
	var all []User
	q := ch.moderated()
	q.Set("first", "1000")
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
		if err := ch.call(ctx, http.MethodGet, "/chat/chatters", q, nil, http.StatusOK, &page); err != nil {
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

// SendChatMessage posts to the channel's chat. A message Twitch accepts but
// drops (AutoMod, followers-only) is an error with its reason. Needs
// user:write:chat.
func (ch *Channel) SendChatMessage(ctx context.Context, message string) error {
	body := map[string]string{
		"broadcaster_id": ch.broadcasterID,
		"sender_id":      ch.userID,
		"message":        message,
	}
	sent, err := data[struct {
		IsSent     bool `json:"is_sent"`
		DropReason *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"drop_reason"`
	}](ctx, ch.Client, http.MethodPost, "/chat/messages", nil, body)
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

// ChannelInfo is the part of /channels used for shoutouts.
type ChannelInfo struct {
	Game  string `json:"game_name"`
	Title string `json:"title"`
}

// GetChannelInfo returns any channel's current or last category and title.
func (c *Client) GetChannelInfo(ctx context.Context, broadcasterID string) (ChannelInfo, error) {
	channels, err := data[ChannelInfo](ctx, c, http.MethodGet, "/channels", url.Values{"broadcaster_id": {broadcasterID}}, nil)
	if err != nil {
		return ChannelInfo{}, err
	}
	if len(channels) == 0 {
		return ChannelInfo{}, fmt.Errorf("no channel found for id %s", broadcasterID)
	}
	return channels[0], nil
}

// Shoutout fires Twitch's shoutout card for toID: live only, one per 2
// minutes, once per hour per target. Needs moderator:manage:shoutouts.
func (ch *Channel) Shoutout(ctx context.Context, toID string) error {
	q := url.Values{
		"from_broadcaster_id": {ch.broadcasterID},
		"to_broadcaster_id":   {toID},
		"moderator_id":        {ch.userID},
	}
	return ch.call(ctx, http.MethodPost, "/chat/shoutouts", q, nil, http.StatusNoContent, nil)
}

// SharedChatActive reports whether the channel is in a shared-chat session.
func (ch *Channel) SharedChatActive(ctx context.Context) (bool, error) {
	sessions, err := data[json.RawMessage](ctx, ch.Client, http.MethodGet, "/shared_chat/session", url.Values{"broadcaster_id": {ch.broadcasterID}}, nil)
	return len(sessions) > 0, err
}
