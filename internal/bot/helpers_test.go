package bot

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/eventsub"
	"github.com/NotTsunami/lightspeed/internal/helix"
	"github.com/NotTsunami/lightspeed/internal/store"
)

// fakeTwitch is a Twitch that records what the bot does and answers from the
// fields below.
type fakeTwitch struct {
	mu        sync.Mutex
	sent      []string
	deleted   []string // message IDs
	timeouts  []timeoutCall
	shoutouts []string // target user IDs

	live        bool
	shared      bool
	streamErr   error
	follows     map[string]time.Duration // user ID -> how long they have followed
	ids         map[string]string        // login -> user ID; when set, no other login exists
	chatters    []helix.User
	chattersErr error
	// hold, when set, blocks moderation calls until it is closed.
	hold chan struct{}
}

type timeoutCall struct {
	userID  string
	seconds int
	reason  string
}

func (f *fakeTwitch) SendChatMessage(_ context.Context, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, text)
	return nil
}

func (f *fakeTwitch) DeleteMessage(_ context.Context, messageID string) error {
	if f.hold != nil {
		<-f.hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, messageID)
	return nil
}

func (f *fakeTwitch) Timeout(_ context.Context, userID string, seconds int, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.timeouts = append(f.timeouts, timeoutCall{userID, seconds, reason})
	return nil
}

func (f *fakeTwitch) StreamStartedAt(context.Context) (time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.streamErr != nil || !f.live {
		return time.Time{}, false, f.streamErr
	}
	return time.Now().Add(-90 * time.Minute), true, nil
}

func (f *fakeTwitch) SharedChatActive(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.shared, nil
}

func (f *fakeTwitch) FollowedAt(_ context.Context, userID string) (time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	age, ok := f.follows[userID]
	return time.Now().Add(-age), ok, nil
}

func (f *fakeTwitch) Chatters(context.Context) ([]helix.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chatters, f.chattersErr
}

func (f *fakeTwitch) GetUserByLogin(_ context.Context, login string) (helix.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := "id-" + login
	if f.ids != nil {
		var ok bool
		if id, ok = f.ids[login]; !ok {
			return helix.User{}, fmt.Errorf("%w: %q", helix.ErrUserNotFound, login)
		}
	}
	return helix.User{ID: id, Login: login, Name: strings.ToUpper(login[:1]) + login[1:]}, nil
}

func (f *fakeTwitch) GetChannelInfo(context.Context, string) (helix.ChannelInfo, error) {
	return helix.ChannelInfo{Game: "Celeste", Title: "any%"}, nil
}

func (f *fakeTwitch) Shoutout(_ context.Context, toID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shoutouts = append(f.shoutouts, toID)
	return nil
}

// set changes the fake's answers under its lock.
func (f *fakeTwitch) set(change func(*fakeTwitch)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(f)
}

// recorded returns a copy of one of the fake's call lists.
func recorded[T any](f *fakeTwitch, list func(*fakeTwitch) []T) []T {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]T(nil), list(f)...)
}

func (f *fakeTwitch) sentLines() []string {
	return recorded(f, func(f *fakeTwitch) []string { return f.sent })
}
func (f *fakeTwitch) deletedIDs() []string {
	return recorded(f, func(f *fakeTwitch) []string { return f.deleted })
}
func (f *fakeTwitch) shoutoutCalls() []string {
	return recorded(f, func(f *fakeTwitch) []string { return f.shoutouts })
}
func (f *fakeTwitch) timeoutCalls() []timeoutCall {
	return recorded(f, func(f *fakeTwitch) []timeoutCall { return f.timeouts })
}

// eventually polls until ok reports true, failing the test after five seconds.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The channel and the separate bot account most tests run as.
const (
	testChannelID = "100"
	testBotID     = "999"
)

// newBot builds a Bot on a real store and a fakeTwitch, chatting as a separate
// bot account. Tests read its outbound queue directly instead of running the
// sender.
func newBot(t *testing.T, mutate func(*config.Config)) (*Bot, *store.Store, *fakeTwitch) {
	t.Helper()
	return newBotAs(t, Account{ID: testBotID, Login: "lightspeedbot"}, mutate)
}

// newBotAs is newBot chatting as the given account.
func newBotAs(t *testing.T, bot Account, mutate func(*config.Config)) (*Bot, *store.Store, *fakeTwitch) {
	t.Helper()
	b, st, tw, _ := newStoppableBot(t, bot, mutate)
	return b, st, tw
}

// newStoppableBot is newBotAs, also returning the function that shuts the bot
// down.
func newStoppableBot(t *testing.T, bot Account, mutate func(*config.Config)) (*Bot, *store.Store, *fakeTwitch, context.CancelFunc) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{}
	cfg.Twitch.Channel = "mychannel"
	cfg.Commands.Prefix = "!"
	cfg.Loyalty = config.LoyaltyConfig{Enabled: true, IntervalSeconds: 300, PointsPerInterval: 10, SubMultiplier: 2, FollowerMultiplier: 1.5, CurrencyName: "points"}
	cfg.Duel.AcceptSeconds = 60
	cfg.Shoutout = config.ShoutoutConfig{Enabled: true, Native: true, AutoOnRaid: true, MinRaidViewers: 5, Message: config.DefaultShoutoutMessage}
	if mutate != nil {
		mutate(cfg)
	}
	tw := &fakeTwitch{}
	ctx, stop := context.WithCancel(context.Background())
	b, err := New(ctx, cfg, st, tw, testChannelID, bot)
	if err != nil {
		t.Fatal(err)
	}
	// Runs before the store closes: stop the bot and let its jobs finish.
	t.Cleanup(func() {
		stop()
		b.jobs.Wait()
	})
	return b, st, tw, stop
}

func chatEvent(userID, login, text string, badges map[string]int) eventsub.Event {
	return eventsub.Event{
		Type: "channel.chat.message", BroadcasterID: testChannelID, MessageID: "m-" + text,
		UserID: userID, UserLogin: login, UserName: login, Message: text, Prose: text, Badges: badges,
	}
}

// nextLine waits for the next queued outbound chat line.
func nextLine(t *testing.T, b *Bot) string {
	t.Helper()
	select {
	case m := <-b.outbound:
		return m
	case <-time.After(3 * time.Second):
		t.Fatal("no chat line was sent")
		return ""
	}
}

// noLine fails if a chat line is queued within a short wait.
func noLine(t *testing.T, b *Bot) {
	t.Helper()
	select {
	case m := <-b.outbound:
		t.Fatalf("unexpected chat line %q", m)
	case <-time.After(150 * time.Millisecond):
	}
}

// queued drains the outbound queue without waiting.
func queued(b *Bot) []string {
	var lines []string
	for {
		select {
		case m := <-b.outbound:
			lines = append(lines, m)
		default:
			return lines
		}
	}
}
