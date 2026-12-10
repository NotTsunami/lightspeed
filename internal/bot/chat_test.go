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
	"github.com/NotTsunami/lightspeed/internal/filters"
	"github.com/NotTsunami/lightspeed/internal/loyalty"
	"github.com/NotTsunami/lightspeed/internal/store"
)

type fakeShoutouts struct {
	mu     sync.Mutex
	native []string
}

func (f *fakeShoutouts) Lookup(_ context.Context, login string) (ShoutoutTarget, error) {
	return ShoutoutTarget{ID: "id-" + login, Login: login, Name: strings.ToUpper(login[:1]) + login[1:], Game: "Celeste"}, nil
}

func (f *fakeShoutouts) Shoutout(_ context.Context, toID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.native = append(f.native, toID)
	return nil
}

func (f *fakeShoutouts) nativeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.native...)
}

// pipelineBot builds a real Bot (store, loyalty, filters) whose outbound queue
// the test reads directly instead of running the sender.
func pipelineBot(t *testing.T, mutate func(*config.Config)) (*Bot, *store.Store, *fakeShoutouts) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	cfg := &config.Config{}
	cfg.Twitch.Channel = "mychannel"
	cfg.Commands.Prefix = "!"
	cfg.Loyalty = config.LoyaltyConfig{Enabled: true, CurrencyName: "points"}
	cfg.Shoutout = config.ShoutoutConfig{Enabled: true, Native: true, AutoOnRaid: true, MinRaidViewers: 5, Message: config.DefaultShoutoutMessage}
	if mutate != nil {
		mutate(cfg)
	}
	so := &fakeShoutouts{}
	b := New(cfg, st, filters.New(cfg.Filters), loyalty.New(st, cfg.Loyalty), Deps{
		Shoutouts:     so,
		BroadcasterID: "100",
		BotID:         "999",
	})
	return b, st, so
}

func chatEvent(userID, login, text string, badges map[string]int) eventsub.Event {
	return eventsub.Event{
		Type: "channel.chat.message", BroadcasterID: "100", MessageID: "m-" + text,
		UserID: userID, UserLogin: login, UserName: login, Message: text, Badges: badges,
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

func noLine(t *testing.T, b *Bot) {
	t.Helper()
	select {
	case m := <-b.outbound:
		t.Fatalf("unexpected chat line %q", m)
	case <-time.After(150 * time.Millisecond):
	}
}

func TestChatEventRunsCommands(t *testing.T) {
	b, st, _ := pipelineBot(t, nil)

	b.HandleEvent(chatEvent("7", "viewer", "!ping", nil))
	if got := nextLine(t, b); got != "@viewer pong! ⚡" {
		t.Fatalf("reply = %q", got)
	}
	if u := st.Get("7", ""); u.LastSeen == 0 {
		t.Fatal("chatter presence was not recorded")
	}

	// The bot's own messages are echoed by EventSub and must be ignored.
	b.HandleEvent(chatEvent("999", "lightspeedbot", "!ping", nil))
	noLine(t, b)
}

func TestSharedChatGate(t *testing.T) {
	b, st, _ := pipelineBot(t, func(c *config.Config) { c.Twitch.IgnoreSharedChat = true })
	b.SetSharedChat(true)

	b.HandleEvent(chatEvent("7", "viewer", "!ping", nil))
	noLine(t, b) // commands are off during shared chat
	if st.Get("7", "").LastSeen == 0 {
		t.Fatal("own viewer should still earn presence during shared chat")
	}

	foreign := chatEvent("8", "visitor", "hello", nil)
	foreign.SourceBroadcasterID = "200"
	b.HandleEvent(foreign)
	if u, ok := st.GetByLogin("visitor"); ok {
		t.Fatalf("a participating channel's viewer was recorded: %+v", u)
	}

	b.SetSharedChat(false)
	b.HandleEvent(chatEvent("7", "viewer", "!ping", nil))
	if got := nextLine(t, b); !strings.Contains(got, "pong") {
		t.Fatalf("reply after shared chat ended = %q", got)
	}
}

func TestStatsCommand(t *testing.T) {
	b, st, _ := pipelineBot(t, nil)
	st.AddPoints("7", "viewer", 5000)
	for _, won := range []bool{true, false, true, true} {
		st.TryWager("7", "viewer", 1000)
		payout := int64(0)
		if won {
			payout = 2000
		}
		st.SettleWager("7", 1000, payout, won)
	}

	b.HandleEvent(chatEvent("7", "viewer", "!stats", nil))
	got := nextLine(t, b)
	for _, want := range []string{"your gamble record", "4 bets", "3W–1L (75%)", "net +2,000 points", "best win +1,000", "worst loss -1,000", "2-win streak"} {
		if !strings.Contains(got, want) {
			t.Errorf("stats line %q missing %q", got, want)
		}
	}

	b.HandleEvent(chatEvent("8", "other", "!stats @nobody", nil))
	if got := nextLine(t, b); !strings.Contains(got, "don't know @nobody") {
		t.Errorf("unknown target reply = %q", got)
	}
}

func TestShoutoutCommand(t *testing.T) {
	b, _, so := pipelineBot(t, nil)
	mod := map[string]int{"moderator": 1}

	// Viewers can't use it.
	b.HandleEvent(chatEvent("7", "viewer", "!so @friend", nil))
	noLine(t, b)

	// Offline: chat message only, no native shoutout.
	b.HandleEvent(chatEvent("5", "amod", "!so @friend", mod))
	if got := nextLine(t, b); !strings.Contains(got, "twitch.tv/friend") || !strings.Contains(got, "Celeste") {
		t.Fatalf("shoutout line = %q", got)
	}
	time.Sleep(50 * time.Millisecond)
	if calls := so.nativeCalls(); len(calls) != 0 {
		t.Fatalf("native shoutout fired while offline: %v", calls)
	}

	// Live: native shoutout too.
	b.SetLive(true)
	b.HandleEvent(chatEvent("5", "amod", "!shoutout pal", mod))
	nextLine(t, b)
	deadline := time.Now().Add(2 * time.Second)
	for len(so.nativeCalls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if calls := so.nativeCalls(); len(calls) != 1 || calls[0] != "id-pal" {
		t.Fatalf("native calls = %v", calls)
	}
}

func TestRaidAutoShoutout(t *testing.T) {
	b, _, _ := pipelineBot(t, nil) // events announcements off; min raid viewers 5

	b.HandleEvent(eventsub.Event{Type: "channel.raid", FromBroadcasterLogin: "tiny", Viewers: 2})
	noLine(t, b)

	b.HandleEvent(eventsub.Event{Type: "channel.raid", FromBroadcasterLogin: "bigraider", Viewers: 250})
	if got := nextLine(t, b); !strings.Contains(got, "twitch.tv/bigraider") {
		t.Fatalf("raid shoutout = %q", got)
	}
}

func TestStreamOnlineOffline(t *testing.T) {
	b, _, _ := pipelineBot(t, nil)
	if b.Live() || b.loyalty.Earning() {
		t.Fatal("should start offline and not earning")
	}
	b.HandleEvent(eventsub.Event{Type: "stream.online"})
	if !b.Live() || !b.loyalty.Earning() {
		t.Fatal("stream.online did not mark the stream live")
	}
	b.HandleEvent(eventsub.Event{Type: "stream.offline"})
	if b.Live() {
		t.Fatal("stream.offline did not mark the stream offline")
	}
}

func TestCommafy(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", 100000: "100,000"} {
		if got := commafy(in); got != want {
			t.Errorf("commafy(%d) = %q, want %q", in, got, want)
		}
	}
	if got := signed(-1500); got != "-1,500" {
		t.Errorf("signed(-1500) = %q", got)
	}
}

func TestWatchtimeCommand(t *testing.T) {
	b, st, _ := pipelineBot(t, nil)

	b.HandleEvent(chatEvent("7", "viewer", "!watchtime", nil))
	if got := nextLine(t, b); !strings.Contains(got, "haven't been credited any watch time") {
		t.Fatalf("no-watch-time reply = %q", got)
	}

	st.Award("7", "viewer", 65*time.Minute, func(store.User) int64 { return 0 })
	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("7", "viewer", "!watchtime", nil))
	if got := nextLine(t, b); got != "@viewer you've watched for 1 hour, 5 minutes." {
		t.Fatalf("self reply = %q", got)
	}

	b.HandleEvent(chatEvent("8", "other", "!watchtime @viewer", nil))
	if got := nextLine(t, b); !strings.Contains(got, "has watched for 1 hour, 5 minutes") || strings.Contains(got, "@viewer") {
		t.Fatalf("other-user reply = %q (must not ping the target)", got)
	}

	// Watch time is credited by the loyalty engine, so it goes with loyalty.
	b.cfg.Loyalty.Enabled = false
	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("7", "viewer", "!watchtime", nil))
	noLine(t, b)
}

// TestDispatchGates covers the registry's central gates: mod-only commands are
// silent for viewers, a disabled module's commands don't run, and !commands
// advertises only what can run.
func TestDispatchGates(t *testing.T) {
	b, st, _ := pipelineBot(t, func(c *config.Config) {
		c.Commands.Disabled = []string{"followage"}
	})
	st.AddPoints("1", "target", 10)

	b.HandleEvent(chatEvent("7", "viewer", "!addpoints @target 50", nil))
	noLine(t, b)
	b.HandleEvent(chatEvent("5", "amod", "!addpoints @target 50", map[string]int{"moderator": 1}))
	if got := nextLine(t, b); !strings.Contains(got, "added 50 points to @target") {
		t.Fatalf("mod addpoints reply = %q", got)
	}

	b.HandleEvent(chatEvent("9", "third", "!help", nil))
	got := nextLine(t, b)
	for _, want := range []string{"!points", "!gamble", "!stats", "!duel", "!watchtime", "!leaderboard"} {
		if !strings.Contains(got, want) {
			t.Errorf("!commands %q missing %s", got, want)
		}
	}
	for _, hidden := range []string{"!8ball", "!followage", "!addpoints", "!so", "!ping"} {
		if strings.Contains(got, hidden+" ") || strings.HasSuffix(got, hidden) {
			t.Errorf("!commands %q advertises %s", got, hidden)
		}
	}

	// The loyalty module is the whole economy: every point command switches off
	// with it, for mods as well as viewers.
	b.cfg.Loyalty.Enabled = false
	mod := map[string]int{"moderator": 1}
	for _, cmd := range []string{"!points", "!bal", "!leaderboard", "!top", "!give @target 1", "!tip @target 1",
		"!gamble 5", "!bet 5", "!stats", "!duel @target 5", "!accept", "!watchtime"} {
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent("8", "other", cmd, nil))
		noLine(t, b)
	}
	b.HandleEvent(chatEvent("5", "amod", "!addpoints @target 50", mod))
	noLine(t, b)
	if p := st.Get("1", "target").Points; p != 60 {
		t.Errorf("target balance = %d after loyalty-off addpoints, want unchanged 60", p)
	}
	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("9", "third", "!help", nil))
	got = nextLine(t, b)
	for _, hidden := range []string{"!points", "!leaderboard", "!give", "!gamble", "!stats", "!duel", "!watchtime"} {
		if strings.Contains(got, hidden) {
			t.Errorf("loyalty off: !commands %q advertises %s", got, hidden)
		}
	}
	if !strings.Contains(got, "!uptime") {
		t.Errorf("loyalty off: !commands %q should still list !uptime", got)
	}
}

// fakeInfo is a ChannelInfo stub: follows maps user ID to follow age, and ids
// maps login to user ID (a missing login is "no such user").
type fakeInfo struct {
	follows map[string]time.Duration
	ids     map[string]string
}

func (f fakeInfo) Uptime(context.Context) (time.Duration, bool, error) { return 0, false, nil }

func (f fakeInfo) FollowAge(_ context.Context, userID string) (time.Duration, bool, error) {
	d, ok := f.follows[userID]
	return d, ok, nil
}

func (f fakeInfo) UserID(_ context.Context, login string) (string, bool, error) {
	id, ok := f.ids[login]
	return id, ok, nil
}

func TestFollowageCommand(t *testing.T) {
	b, _, _ := pipelineBot(t, nil)
	b.info = fakeInfo{
		follows: map[string]time.Duration{"7": 49 * time.Hour, "42": 2 * time.Hour},
		ids:     map[string]string{"pal": "42", "lurker": "43"},
	}
	run := func(userID, login, text string) string {
		t.Helper()
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent(userID, login, text, nil))
		return nextLine(t, b)
	}

	if got := run("7", "viewer", "!followage"); got != "@viewer you've been following for 2 days, 1 hour." {
		t.Errorf("self = %q", got)
	}
	if got := run("8", "newbie", "!followage"); !strings.Contains(got, "you're not following") {
		t.Errorf("self, not following = %q", got)
	}
	if got := run("8", "newbie", "!followage @Pal"); !strings.Contains(got, "has been following for 2 hours") || strings.Contains(got, "pal ") {
		t.Errorf("other user = %q (must not ping the target)", got)
	}
	if got := run("8", "newbie", "!followage lurker"); !strings.Contains(got, "isn't following the channel") {
		t.Errorf("other user, not following = %q", got)
	}
	if got := run("8", "newbie", "!followage @ghost"); !strings.Contains(got, "couldn't find a user called ghost") {
		t.Errorf("unknown user = %q", got)
	}
	// Naming yourself is the same as asking about yourself.
	if got := run("7", "viewer", "!followage @viewer"); !strings.Contains(got, "you've been following") {
		t.Errorf("self by name = %q", got)
	}
}

// TestWarnRepliesThrottled: a chatter spamming filtered words gets one warning
// per window, not one per message; other chatters still get theirs.
func TestWarnRepliesThrottled(t *testing.T) {
	b, _, _ := pipelineBot(t, func(c *config.Config) {
		c.Filters = config.FiltersConfig{Enabled: true, ProfanityAction: "warn", BlockedWords: []string{"badword"}}
	})
	for i := range 5 {
		ev := chatEvent("7", "spammer", "badword", nil)
		ev.MessageID = fmt.Sprint("spam-", i)
		b.HandleEvent(ev)
	}
	if got := nextLine(t, b); got != "@spammer watch your language." {
		t.Fatalf("warning = %q", got)
	}
	noLine(t, b)

	b.HandleEvent(chatEvent("8", "other", "badword", nil))
	if got := nextLine(t, b); !strings.HasPrefix(got, "@other ") {
		t.Fatalf("another chatter's warning = %q", got)
	}
}

// TestLeadModeratorIsPrivileged: a lead moderator's badge replaces the
// moderator badge, and must carry the same rights.
func TestLeadModeratorIsPrivileged(t *testing.T) {
	b, st, _ := pipelineBot(t, func(c *config.Config) {
		c.Filters = config.FiltersConfig{Enabled: true, ProfanityAction: "warn", BlockedWords: []string{"badword"}}
	})
	lead := map[string]int{"lead_moderator": 1}
	st.AddPoints("1", "target", 10)

	b.HandleEvent(chatEvent("5", "leadmod", "badword", lead))
	noLine(t, b) // exempt from filters

	b.HandleEvent(chatEvent("5", "leadmod", "!addpoints @target 50", lead))
	if got := nextLine(t, b); !strings.Contains(got, "added 50 points to @target") {
		t.Fatalf("lead mod addpoints reply = %q", got)
	}
}

// TestCommandsDoNotEchoArbitraryText: an argument that can't be a Twitch
// login is never repeated back into chat by the (modded) bot.
func TestCommandsDoNotEchoArbitraryText(t *testing.T) {
	b, st, _ := pipelineBot(t, nil)
	b.info = fakeInfo{}
	st.AddPoints("7", "viewer", 100)
	mod := map[string]int{"moderator": 1}
	const junk = "https://evil.example/free-bits"

	for _, c := range []struct {
		text   string
		badges map[string]int
	}{
		{"!watchtime " + junk, nil},
		{"!stats @" + junk, nil},
		{"!followage " + junk, nil},
		{"!give " + junk + " 5", nil},
		{"!duel " + junk + " 5", nil},
		{"!watchtime a-very-long-name-that-is-not-a-valid-login-at-all", nil},
		{"!so " + junk, mod},
		{"!addpoints " + junk + " 5", mod},
	} {
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent("7", "viewer", c.text, c.badges))
		got := nextLine(t, b)
		if strings.Contains(got, "evil") || strings.Contains(got, "very-long") {
			t.Errorf("%q echoed its argument: %q", c.text, got)
		}
	}
	if p := st.Get("7", "").Points; p != 100 {
		t.Errorf("balance changed to %d", p)
	}

	// A real-looking login still works as before.
	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("7", "viewer", "!watchtime @Some_One1", nil))
	if got := nextLine(t, b); !strings.Contains(got, "don't know @some_one1") {
		t.Errorf("valid login reply = %q", got)
	}
}

func notice(kind string, mutate func(*eventsub.Event)) eventsub.Event {
	ev := eventsub.Event{Type: "channel.chat.notification", NoticeType: kind,
		UserID: "7", UserLogin: "viewer", UserName: "Viewer"}
	if mutate != nil {
		mutate(&ev)
	}
	return ev
}

// TestSubNotices: subs, resubs and gifts arrive as chat notices on the bot's
// own login. Each is announced once and recorded for the sub multiplier.
func TestSubNotices(t *testing.T) {
	b, st, _ := pipelineBot(t, func(c *config.Config) {
		c.Events = config.EventsConfig{Enabled: true,
			SubMessage: "sub {user}", ResubMessage: "resub {user} {months}", GiftSubMessage: "gift {user} {count}"}
	})

	b.HandleEvent(notice("sub", nil))
	if got := nextLine(t, b); got != "sub Viewer" {
		t.Fatalf("sub line = %q", got)
	}
	if !st.Get("7", "").IsSub {
		t.Fatal("a new subscriber was not recorded")
	}

	b.HandleEvent(notice("resub", func(e *eventsub.Event) { e.CumulativeMonths = 14 }))
	if got := nextLine(t, b); got != "resub Viewer 14" {
		t.Fatalf("resub line = %q", got)
	}

	// A batch of five: one line for the gifter, none per recipient.
	b.HandleEvent(notice("community_sub_gift", func(e *eventsub.Event) { e.Total = 5 }))
	if got := nextLine(t, b); got != "gift Viewer 5" {
		t.Fatalf("community gift line = %q", got)
	}
	b.HandleEvent(notice("sub_gift", func(e *eventsub.Event) {
		e.RecipientID, e.RecipientLogin, e.CommunityGiftID = "20", "lucky", "cg1"
	}))
	noLine(t, b)
	if !st.Get("20", "").IsSub {
		t.Fatal("a gift recipient was not recorded as a subscriber")
	}

	// A gift to one chosen viewer has no batch, so it is announced itself.
	b.HandleEvent(notice("sub_gift", func(e *eventsub.Event) { e.RecipientID, e.RecipientLogin = "21", "friend" }))
	if got := nextLine(t, b); got != "gift Viewer 1" {
		t.Fatalf("single gift line = %q", got)
	}

	b.HandleEvent(notice("community_sub_gift", func(e *eventsub.Event) {
		e.UserID, e.UserLogin, e.UserName, e.Anonymous, e.Total = "", "", "", true, 3
	}))
	if got := nextLine(t, b); got != "gift an anonymous gifter 3" {
		t.Fatalf("anonymous gift line = %q", got)
	}

	// Another channel's notices during a shared chat, and unrelated ones.
	for _, kind := range []string{"shared_chat_sub", "shared_chat_community_sub_gift", "announcement", "raid"} {
		b.HandleEvent(notice(kind, func(e *eventsub.Event) { e.UserID, e.UserLogin = "30", "stranger" }))
	}
	noLine(t, b)
	if st.Get("30", "").IsSub {
		t.Fatal("a notice from another channel made someone a subscriber here")
	}
}

// TestSubStatusFollowsChatBadge: once a subscriber chats without the badge,
// they stop earning the multiplier.
func TestSubStatusFollowsChatBadge(t *testing.T) {
	b, st, _ := pipelineBot(t, nil)
	b.HandleEvent(notice("sub", nil))
	b.HandleEvent(chatEvent("7", "viewer", "hi", map[string]int{"subscriber": 3}))
	if !st.Get("7", "").IsSub {
		t.Fatal("subscriber badge should keep the status")
	}
	b.HandleEvent(chatEvent("7", "viewer", "hi again", map[string]int{"founder": 0}))
	if !st.Get("7", "").IsSub {
		t.Fatal("a founder is a subscriber")
	}
	b.HandleEvent(chatEvent("7", "viewer", "sub ran out", nil))
	if st.Get("7", "").IsSub {
		t.Fatal("chatting without a sub badge should end the status")
	}
}

func follow(id, login string) eventsub.Event {
	return eventsub.Event{Type: "channel.follow", UserID: id, UserLogin: login, UserName: login}
}

// TestFollowAlerts: one thank-you per viewer, and a wave of follows can't
// flood chat.
func TestFollowAlerts(t *testing.T) {
	b, st, _ := pipelineBot(t, func(c *config.Config) {
		c.Events = config.EventsConfig{Enabled: true, FollowMessage: "thanks {user}"}
	})

	for range 3 { // following again, or toggling the button
		b.HandleEvent(follow("42", "regular"))
	}
	if got := nextLine(t, b); got != "thanks regular" {
		t.Fatalf("follow line = %q", got)
	}
	noLine(t, b)

	// Someone the bot already knows follows is not thanked again either.
	st.SetFollower("43", "oldfriend", true)
	b.HandleEvent(follow("43", "oldfriend"))
	noLine(t, b)

	for i := range 50 {
		b.HandleEvent(follow(fmt.Sprint("bot", i), fmt.Sprint("followbot", i)))
	}
	lines := 0
	for {
		if _, ok := recvOut(b.outbound); !ok {
			break
		}
		lines++
	}
	if want := followAlertBurst - 1; lines != want { // one was used above
		t.Fatalf("50 follows in a minute produced %d lines, want %d", lines, want)
	}
	if !st.Get("bot49", "").IsFollower {
		t.Fatal("an unannounced follower was not recorded")
	}

	// The next window announces again.
	b.followMu.Lock()
	b.followWindow = time.Now().Add(-2 * followAlertWindow)
	b.followMu.Unlock()
	b.HandleEvent(follow("99", "latecomer"))
	if got := nextLine(t, b); got != "thanks latecomer" {
		t.Fatalf("follow after the window = %q", got)
	}
}

// sentLines is a ChatSender that records what was sent.
type sentLines struct {
	mu    sync.Mutex
	lines []string
}

func (s *sentLines) SendChatMessage(_ context.Context, text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, text)
	return nil
}

// TestOwnerAccountBot: when the bot runs on the channel owner's account, the
// owner's commands still work, and the bot's replies coming back as chat
// events are not treated as the owner typing.
func TestOwnerAccountBot(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{}
	cfg.Twitch.Channel = "streamer"
	cfg.Commands.Prefix = "!"
	// A reply that would run a command again if the bot read it as chat.
	cfg.Commands.Custom = []config.CustomCommand{{Name: "loop", Response: "!loop"}}
	chat := &sentLines{}
	b := New(cfg, st, filters.New(cfg.Filters), loyalty.New(st, cfg.Loyalty, "streamer"), Deps{
		Chat: chat, BroadcasterID: "100", BotID: "100",
	})
	owner := map[string]int{"broadcaster": 1}

	b.HandleEvent(chatEvent("100", "streamer", "!ping", owner))
	reply := nextLine(t, b)
	if !strings.Contains(reply, "pong") {
		t.Fatalf("the owner's command got %q", reply)
	}

	// The reply is sent, then comes back from Twitch with its spacing trimmed.
	b.send(context.Background(), reply)
	b.HandleEvent(chatEvent("100", "streamer", "  "+reply+" ", owner))
	noLine(t, b)

	b.HandleEvent(chatEvent("100", "streamer", "!loop", owner))
	line := nextLine(t, b)
	b.send(context.Background(), line)
	b.HandleEvent(chatEvent("100", "streamer", line, owner))
	noLine(t, b) // "!loop" coming back is the bot's own line, not a new command
}

// The bot's own messages set its chat rate limit from its badges.
func TestSendRateFollowsOwnBadges(t *testing.T) {
	b, _, _ := pipelineBot(t, nil)
	if got := b.sendBurst(); got != sendBurstRegular {
		t.Fatalf("before any own message: burst %d, want %d", got, sendBurstRegular)
	}
	b.handleChat(chatEvent("999", "bot", "hi", map[string]int{"moderator": 1}))
	if got := b.sendBurst(); got != sendBurstElevated {
		t.Fatalf("as a moderator: burst %d, want %d", got, sendBurstElevated)
	}
	ev := chatEvent("999", "bot", "hi", nil)
	ev.SourceBroadcasterID = "555" // shared chat from another channel: ignored
	b.handleChat(ev)
	if got := b.sendBurst(); got != sendBurstElevated {
		t.Fatalf("after a foreign shared-chat line: burst %d, want %d", got, sendBurstElevated)
	}
	b.handleChat(chatEvent("999", "bot", "hi", nil))
	if got := b.sendBurst(); got != sendBurstRegular {
		t.Fatalf("after losing mod: burst %d, want %d", got, sendBurstRegular)
	}
}
