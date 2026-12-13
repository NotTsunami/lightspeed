// Package eventsub is a Twitch EventSub WebSocket client: it subscribes on
// connect (retrying when Twitch's API is failing), dispatches notifications,
// and handles keepalives, reconnects, and drops.
package eventsub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"go.uber.org/zap"

	"github.com/NotTsunami/lightspeed/internal/helix"
)

// DefaultURL is Twitch's EventSub WebSocket endpoint.
const DefaultURL = "wss://eventsub.wss.twitch.tv/ws"

// Subscriber creates EventSub subscriptions (the Helix client).
type Subscriber interface {
	Subscribe(ctx context.Context, subType, version string, condition map[string]string, sessionID string) error
}

// SubSpec describes one subscription to register on connect.
type SubSpec struct {
	Type      string
	Version   string
	Condition map[string]string
}

// Event is a notification, reduced to the fields the bot uses.
type Event struct {
	Type      string // subscription type, e.g. "channel.follow"
	UserID    string
	UserLogin string
	UserName  string

	// Chat text (channel.chat.message). Prose is the same text without its
	// emotes, cheermotes and mentions, for filters that judge how a message is
	// written rather than what it says.
	Message string
	Prose   string

	// Chat notices (channel.chat.notification): the User fields are the chatter
	// the notice is about, empty when Anonymous.
	NoticeType       string // "sub", "resub", "sub_gift", "community_sub_gift", ...
	Anonymous        bool   // an anonymous gifter
	CumulativeMonths int    // resub: total months subscribed
	Total            int    // community_sub_gift: how many subs were gifted
	// sub_gift: who received it, and the community gift it is part of ("" for a
	// gift to one chosen viewer).
	RecipientID     string
	RecipientLogin  string
	CommunityGiftID string

	FromBroadcasterLogin string
	FromBroadcasterName  string
	Viewers              int

	// Chat (channel.chat.message and .notification): the User fields are the
	// chatter.
	BroadcasterID string
	MessageID     string
	Badges        map[string]int // set -> version, e.g. "subscriber" -> 12
	// SourceBroadcasterID is set for messages from another shared-chat channel.
	SourceBroadcasterID string
}

type Handler func(Event)

// Client is an EventSub WebSocket consumer.
type Client struct {
	url        string
	subscriber Subscriber
	specs      []SubSpec
	handler    Handler
	log        *zap.SugaredLogger

	// seen drops redelivered notifications: Twitch delivers at least once.
	seen dedupe

	// handlerMu serializes the handler during a reconnect handoff, when two
	// connections deliver at once.
	handlerMu sync.Mutex

	// draining counts connections still being read after a handoff.
	draining sync.WaitGroup
}

// New builds a Client; an empty url means DefaultURL.
func New(url string, subscriber Subscriber, specs []SubSpec, handler Handler) *Client {
	if url == "" {
		url = DefaultURL
	}
	return &Client{
		url:        url,
		subscriber: subscriber,
		specs:      specs,
		handler:    handler,
		log:        zap.S().Named("eventsub"),
		seen:       dedupe{ttl: dedupeTTL},
	}
}

// Reconnect backoff after a drop.
const (
	minBackoff = time.Second
	maxBackoff = 30 * time.Second
)

// Run keeps a connection up until ctx is cancelled. Once it returns, the
// handler is not called again.
func (c *Client) Run(ctx context.Context) error {
	defer c.draining.Wait()
	url := c.url
	backoff := minBackoff
	var prev *websocket.Conn // still draining during a handoff
	for {
		if ctx.Err() != nil {
			if prev != nil {
				prev.CloseNow()
			}
			return ctx.Err()
		}
		res := c.session(ctx, url, prev)
		prev = nil // session closes it
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if res.reconnectURL != "" {
			// Twitch asked us to move: no backoff, and the old connection keeps
			// delivering until the new one is welcomed.
			c.log.Infow("reconnecting at Twitch's request")
			url, prev, backoff = res.reconnectURL, res.handoff, minBackoff
			continue
		}
		if res.healthy {
			backoff = minBackoff
		}
		c.log.Warnw("disconnected; will retry", "err", res.err, "retry_in", backoff)
		url = c.url
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// envelope is an EventSub message frame.
type envelope struct {
	Metadata struct {
		MessageID        string `json:"message_id"`
		MessageType      string `json:"message_type"`
		SubscriptionType string `json:"subscription_type"`
	} `json:"metadata"`
	Payload json.RawMessage `json:"payload"`
}

type sessionPayload struct {
	Session struct {
		ID                      string `json:"id"`
		KeepaliveTimeoutSeconds int    `json:"keepalive_timeout_seconds"`
		ReconnectURL            string `json:"reconnect_url"`
		Status                  string `json:"status"`
	} `json:"session"`
}

// sessionResult reports how a connection ended.
type sessionResult struct {
	reconnectURL string          // set when Twitch asked us to move
	handoff      *websocket.Conn // the old connection, still draining
	healthy      bool            // welcomed, with its subscriptions in place
	err          error
}

// session runs one connection. prev, after a session_reconnect, is the
// connection being replaced: it is closed once this one is welcomed, and
// subscriptions carry over rather than being re-created.
func (c *Client) session(ctx context.Context, url string, prev *websocket.Conn) (res sessionResult) {
	defer func() {
		if prev != nil {
			prev.CloseNow()
		}
	}()

	dialCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	conn, _, err := websocket.Dial(dialCtx, url, nil)
	cancel()
	if err != nil {
		res.err = fmt.Errorf("dial: %w", err)
		return res
	}
	handedOff := false
	defer func() {
		if !handedOff {
			conn.CloseNow()
		}
	}()
	// Frames can exceed the default 32 KiB limit.
	conn.SetReadLimit(1 << 20)

	// The welcome sets the real keepalive.
	keepalive := 30 * time.Second
	welcomed := false

	for {
		readCtx, cancelRead := context.WithTimeout(ctx, keepalive+10*time.Second)
		_, data, rerr := conn.Read(readCtx)
		cancelRead()
		if rerr != nil {
			res.err = describeReadError(rerr)
			return res
		}

		var env envelope
		if err := json.Unmarshal(data, &env); err != nil {
			c.log.Debugw("ignoring malformed frame", "err", err)
			continue
		}

		switch env.Metadata.MessageType {
		case "session_welcome":
			var sp sessionPayload
			if err := json.Unmarshal(env.Payload, &sp); err != nil {
				res.err = fmt.Errorf("welcome: %w", err)
				return res
			}
			if sp.Session.KeepaliveTimeoutSeconds > 0 {
				keepalive = time.Duration(sp.Session.KeepaliveTimeoutSeconds) * time.Second
			}
			if welcomed {
				continue
			}
			welcomed = true
			if prev != nil {
				prev.CloseNow()
				prev = nil
				c.log.Infow("reconnected", "session_id", sp.Session.ID)
			} else {
				c.log.Infow("connected", "session_id", sp.Session.ID)
				// A session missing a subscription would look fine while staying
				// deaf to those events, so it is dropped and started over instead.
				if err := c.registerSubs(ctx, sp.Session.ID); err != nil {
					res.err = err
					return res
				}
			}
			res.healthy = true

		case "session_keepalive":

		case "session_reconnect":
			var sp sessionPayload
			if err := json.Unmarshal(env.Payload, &sp); err != nil || sp.Session.ReconnectURL == "" {
				res.err = fmt.Errorf("reconnect message without a usable URL: %v", err)
				return res
			}
			// Twitch may still deliver on this connection until the new one is
			// welcomed, so keep reading it.
			handedOff = true
			c.draining.Go(func() { c.drain(ctx, conn) })
			res.reconnectURL, res.handoff = sp.Session.ReconnectURL, conn
			return res

		default:
			c.handleFrame(env)
		}
	}
}

// drain delivers notifications from a connection being replaced until it
// closes, or for at most a minute.
func (c *Client) drain(ctx context.Context, conn *websocket.Conn) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	defer conn.CloseNow()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var env envelope
		if json.Unmarshal(data, &env) == nil {
			c.handleFrame(env)
		}
	}
}

// handleFrame handles frames from a live or draining connection.
func (c *Client) handleFrame(env envelope) {
	switch env.Metadata.MessageType {
	case "notification":
		if !c.seen.firstSeen(env.Metadata.MessageID, time.Now()) {
			c.log.Debugw("skipped duplicate notification", "type", env.Metadata.SubscriptionType, "message_id", env.Metadata.MessageID)
			return
		}
		c.dispatch(env.Metadata.SubscriptionType, env.Payload)

	case "revocation":
		var p struct {
			Subscription struct {
				Status string `json:"status"`
			} `json:"subscription"`
		}
		_ = json.Unmarshal(env.Payload, &p)
		c.log.Errorw("subscription revoked by Twitch; its events will be missing until the bot restarts",
			"type", env.Metadata.SubscriptionType, "reason", p.Subscription.Status)

	case "session_keepalive", "session_welcome", "session_reconnect":

	default:
		c.log.Debugw("ignoring unknown message", "type", env.Metadata.MessageType)
	}
}

// twitchCloseReasons explains EventSub's close codes.
var twitchCloseReasons = map[websocket.StatusCode]string{
	4000: "Twitch internal server error",
	4001: "client sent inbound traffic",
	4002: "client failed ping-pong",
	4003: "connection unused (no subscription created in time)",
	4004: "reconnect grace time expired",
	4005: "network timeout",
	4006: "network error",
	4007: "invalid reconnect URL",
}

// describeReadError says why a connection ended.
func describeReadError(err error) error {
	code := websocket.CloseStatus(err)
	if code == -1 {
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("no message or keepalive from Twitch within the keepalive window")
		}
		return fmt.Errorf("read: %w", err)
	}
	if reason, ok := twitchCloseReasons[code]; ok {
		return fmt.Errorf("closed by Twitch: %s (%d)", reason, int(code))
	}
	return fmt.Errorf("closed by Twitch with status %d: %w", int(code), err)
}

// dedupeTTL is how long message IDs are remembered; Twitch's retries fall well
// inside it.
const dedupeTTL = 10 * time.Minute

// dedupe remembers recently seen message IDs.
type dedupe struct {
	ttl       time.Duration
	mu        sync.Mutex
	seen      map[string]time.Time
	nextSweep time.Time
}

// firstSeen records id and reports whether it is new. An empty id is always new.
func (d *dedupe) firstSeen(id string, now time.Time) bool {
	if id == "" {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen = make(map[string]time.Time)
	}
	if now.After(d.nextSweep) {
		for k, t := range d.seen {
			if now.Sub(t) > d.ttl {
				delete(d.seen, k)
			}
		}
		d.nextSweep = now.Add(d.ttl)
	}
	if t, ok := d.seen[id]; ok && now.Sub(t) <= d.ttl {
		return false
	}
	d.seen[id] = now
	return true
}

// A subscription that fails because Twitch's API is failing is tried
// subscribeAttempts times, subscribeRetryWait longer apart each time.
const subscribeAttempts = 3

var subscribeRetryWait = time.Second

// registerSubs creates the session's subscriptions. One Twitch refuses (a
// missing scope, or the bot not being a moderator) is logged and skipped: a
// retry cannot fix it. One that fails any other way is retried, and if it still
// fails the error is returned so the session starts over.
func (c *Client) registerSubs(ctx context.Context, sessionID string) error {
	var done []string
	pending := c.specs
	for attempt := 1; len(pending) > 0; attempt++ {
		var failed []SubSpec
		var lastErr error
		for _, s := range pending {
			subCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			err := c.subscriber.Subscribe(subCtx, s.Type, s.Version, s.Condition, sessionID)
			cancel()
			switch {
			case err == nil:
				done = append(done, s.Type)
			case refused(err):
				c.log.Errorw("Twitch refused a subscription; its events will be missing (check the login's permissions and that the bot is a moderator)",
					"type", s.Type, "err", err)
			default:
				failed, lastErr = append(failed, s), err
			}
		}
		if len(failed) == 0 {
			break
		}
		if attempt == subscribeAttempts {
			return fmt.Errorf("could not subscribe to %s: %w", specTypes(failed), lastErr)
		}
		c.log.Warnw("could not subscribe; retrying", "events", specTypes(failed), "err", lastErr)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * subscribeRetryWait):
		}
		pending = failed
	}
	if len(done) > 0 {
		c.log.Infow("subscribed", "events", strings.Join(done, ","))
	} else if len(c.specs) > 0 {
		c.log.Errorw("no subscriptions succeeded; Twitch will close this session and it will be retried")
	}
	return nil
}

// refused reports whether a subscribe error is Twitch saying no (a 4xx other
// than a rate limit), as opposed to the request or Twitch's API failing.
func refused(err error) bool {
	var apiErr *helix.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.Status >= 400 && apiErr.Status < 500 && apiErr.Status != http.StatusTooManyRequests
}

func specTypes(specs []SubSpec) string {
	types := make([]string, len(specs))
	for i, s := range specs {
		types[i] = s.Type
	}
	return strings.Join(types, ",")
}

// eventEnvelope is the union of the notification payloads we subscribe to.
type eventEnvelope struct {
	Event struct {
		UserID    string `json:"user_id"`
		UserLogin string `json:"user_login"`
		UserName  string `json:"user_name"`

		Message struct {
			Text      string `json:"text"`
			Fragments []struct {
				Type string `json:"type"` // text, emote, cheermote or mention
				Text string `json:"text"`
			} `json:"fragments"`
		} `json:"message"`

		FromBroadcasterUserLogin string `json:"from_broadcaster_user_login"`
		FromBroadcasterUserName  string `json:"from_broadcaster_user_name"`
		Viewers                  int    `json:"viewers"`

		// channel.chat.message
		BroadcasterUserID string `json:"broadcaster_user_id"`
		ChatterUserID     string `json:"chatter_user_id"`
		ChatterUserLogin  string `json:"chatter_user_login"`
		ChatterUserName   string `json:"chatter_user_name"`
		MessageID         string `json:"message_id"`
		Badges            []struct {
			SetID string `json:"set_id"`
			ID    string `json:"id"`
		} `json:"badges"`
		SourceBroadcasterUserID *string `json:"source_broadcaster_user_id"`

		// channel.chat.notification: only the object for NoticeType is set.
		NoticeType         string `json:"notice_type"`
		ChatterIsAnonymous bool   `json:"chatter_is_anonymous"`
		Resub              *struct {
			CumulativeMonths int `json:"cumulative_months"`
		} `json:"resub"`
		SubGift *struct {
			RecipientUserID    string  `json:"recipient_user_id"`
			RecipientUserLogin string  `json:"recipient_user_login"`
			CommunityGiftID    *string `json:"community_gift_id"`
		} `json:"sub_gift"`
		CommunitySubGift *struct {
			Total int `json:"total"`
		} `json:"community_sub_gift"`
	} `json:"event"`
}

func (c *Client) dispatch(subType string, payload json.RawMessage) {
	var ee eventEnvelope
	if err := json.Unmarshal(payload, &ee); err != nil {
		c.log.Warnw("could not decode notification", "type", subType, "err", err)
		return
	}
	c.handlerMu.Lock()
	defer c.handlerMu.Unlock()
	// A panic in one event must not take the connection down.
	defer func() {
		if r := recover(); r != nil {
			c.log.Errorw("event handler panicked", "type", subType, "panic", r)
			c.log.Debugw("panic stack", "stack", string(debug.Stack()))
		}
	}()
	e := &ee.Event
	ev := Event{
		Type:                 subType,
		UserID:               e.UserID,
		UserLogin:            e.UserLogin,
		UserName:             e.UserName,
		Message:              e.Message.Text,
		NoticeType:           e.NoticeType,
		Anonymous:            e.ChatterIsAnonymous,
		FromBroadcasterLogin: e.FromBroadcasterUserLogin,
		FromBroadcasterName:  e.FromBroadcasterUserName,
		Viewers:              e.Viewers,
		BroadcasterID:        e.BroadcasterUserID,
		MessageID:            e.MessageID,
	}
	if e.ChatterUserID != "" {
		ev.UserID, ev.UserLogin, ev.UserName = e.ChatterUserID, e.ChatterUserLogin, e.ChatterUserName
	}
	// A message Twitch sent without fragments is all prose.
	ev.Prose = ev.Message
	if len(e.Message.Fragments) > 0 {
		var prose strings.Builder
		for _, f := range e.Message.Fragments {
			if f.Type == "text" {
				prose.WriteString(f.Text)
			}
		}
		ev.Prose = prose.String()
	}
	if e.SourceBroadcasterUserID != nil {
		ev.SourceBroadcasterID = *e.SourceBroadcasterUserID
	}
	if e.Resub != nil {
		ev.CumulativeMonths = e.Resub.CumulativeMonths
	}
	if g := e.SubGift; g != nil {
		ev.RecipientID, ev.RecipientLogin = g.RecipientUserID, g.RecipientUserLogin
		if g.CommunityGiftID != nil {
			ev.CommunityGiftID = *g.CommunityGiftID
		}
	}
	if e.CommunitySubGift != nil {
		ev.Total = e.CommunitySubGift.Total
	}
	if len(e.Badges) > 0 {
		ev.Badges = make(map[string]int, len(e.Badges))
		for _, b := range e.Badges {
			v, _ := strconv.Atoi(b.ID)
			ev.Badges[b.SetID] = v
		}
	}
	c.handler(ev)
}
