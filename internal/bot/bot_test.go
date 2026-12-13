package bot

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/loyalty"
	"github.com/NotTsunami/lightspeed/internal/store"
)

// fakeChatters is a ChatterLister stub for bulk-grant tests.
type fakeChatters struct {
	users []Chatter
	err   error
}

func (f fakeChatters) Chatters(context.Context) ([]Chatter, error) { return f.users, f.err }

// newTestBot builds a Bot with only the fields the pure-logic helpers use (no
// chat sender or store).
func newTestBot(cfg *config.Config) *Bot {
	return &Bot{
		cfg:           cfg,
		custom:        customByName(cfg.Commands.Custom),
		outbound:      make(chan string, 16),
		lastCmd:       newCooldowns(),
		gambleCD:      newCooldowns(),
		duelCD:        newCooldowns(),
		customCD:      newCooldowns(),
		warnCD:        newCooldowns(),
		duels:         make(map[string]*pendingDuel),
		followChecked: make(map[string]followCheck),
	}
}

// TestBuiltinCommandsMatchHandlers keeps config.BuiltinCommands and the
// handlers in step.
func TestBuiltinCommandsMatchHandlers(t *testing.T) {
	registered := map[string]bool{}
	for _, bc := range config.BuiltinCommands {
		registered[bc.Name] = true
		if h, ok := builtins[bc.Name]; !ok || h.run == nil {
			t.Errorf("config.BuiltinCommands lists %q but it has no handler", bc.Name)
		}
	}
	for name := range builtins {
		if !registered[name] {
			t.Errorf("handler %q is not in config.BuiltinCommands", name)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{30 * time.Second, "less than a minute"},
		{90 * time.Second, "1 minute"},
		{5 * time.Minute, "5 minutes"},
		{65 * time.Minute, "1 hour, 5 minutes"},
		{25 * time.Hour, "1 day, 1 hour"},
		{48 * time.Hour, "2 days"},
		{366 * 24 * time.Hour, "1 year, 1 day"},
	}
	for _, c := range cases {
		if got := formatDuration(c.d); got != c.want {
			t.Errorf("formatDuration(%s) = %q, want %q", c.d, got, c.want)
		}
	}
}

// TestSweepReclaimsStaleEntries drops entries past their window and keeps the
// rest.
func TestSweepReclaimsStaleEntries(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gamble.CooldownSeconds = 10
	cfg.Duel.CooldownSeconds = 30
	b := newTestBot(cfg)

	now := time.Now()
	b.lastCmd.last["fresh"] = now.Add(-500 * time.Millisecond) // < 1s window: keep
	b.lastCmd.last["stale"] = now.Add(-5 * time.Second)        // > 1s window: drop
	b.gambleCD.last["fresh"] = now.Add(-5 * time.Second)       // < 10s window: keep
	b.gambleCD.last["stale"] = now.Add(-30 * time.Second)      // > 10s window: drop
	b.duelCD.last["fresh"] = now.Add(-10 * time.Second)        // < 30s window: keep
	b.duelCD.last["stale"] = now.Add(-2 * time.Minute)         // > 30s window: drop
	b.duels["open"] = &pendingDuel{expires: now.Add(time.Minute)}
	b.duels["expired"] = &pendingDuel{expires: now.Add(-time.Second)}
	b.followChecked["fresh"] = followCheck{when: now.Add(-time.Hour), success: true}
	b.followChecked["stale"] = followCheck{when: now.Add(-7 * time.Hour), success: true}

	b.sweep(now)

	for name, cd := range map[string]*cooldowns{"lastCmd": b.lastCmd, "gamble": b.gambleCD, "duel": b.duelCD} {
		if _, ok := cd.last["stale"]; ok {
			t.Errorf("stale %s cooldown not swept", name)
		}
		if _, ok := cd.last["fresh"]; !ok {
			t.Errorf("fresh %s cooldown wrongly swept", name)
		}
	}
	if _, ok := b.duels["expired"]; ok {
		t.Error("expired duel challenge not swept")
	}
	if _, ok := b.duels["open"]; !ok {
		t.Error("open duel challenge wrongly swept")
	}
	if _, ok := b.followChecked["stale"]; ok {
		t.Error("stale follow check not swept")
	}
	if _, ok := b.followChecked["fresh"]; !ok {
		t.Error("fresh follow check wrongly swept")
	}
}

// TestSweepCustomDropsUnknownCommands removes cooldown entries for custom
// commands that no longer exist in config.
func TestSweepCustomDropsUnknownCommands(t *testing.T) {
	cfg := &config.Config{}
	cfg.Commands.Custom = []config.CustomCommand{{Name: "discord", CooldownSeconds: 30, Response: "x"}}
	b := newTestBot(cfg)

	now := time.Now()
	b.customCD.last["discord"] = now.Add(-5 * time.Second) // active, known: keep
	b.customCD.last["removed"] = now.Add(-1 * time.Second) // unknown command: drop
	b.sweep(now)

	if _, ok := b.customCD.last["removed"]; ok {
		t.Error("cooldown for a removed custom command not swept")
	}
	if _, ok := b.customCD.last["discord"]; !ok {
		t.Error("active custom-command cooldown wrongly swept")
	}
}

// TestResolveFollowerThrottle: failures retry after a backoff, successes last
// the recheck TTL.
func TestResolveFollowerThrottle(t *testing.T) {
	b := newTestBot(&config.Config{})

	if !b.resolveFollowerThrottled("u1") {
		t.Fatal("first lookup should be allowed")
	}
	if b.resolveFollowerThrottled("u1") {
		t.Fatal("repeat lookup within failure backoff should be blocked")
	}

	// Age the provisional failure marker past the backoff: a retry is allowed.
	b.followMu.Lock()
	b.followChecked["u1"] = followCheck{when: time.Now().Add(-2 * followRetryBackoff), success: false}
	b.followMu.Unlock()
	if !b.resolveFollowerThrottled("u1") {
		t.Fatal("lookup after backoff should be allowed to retry")
	}

	// A fresh success should block until the long recheck TTL elapses.
	b.followMu.Lock()
	b.followChecked["u1"] = followCheck{when: time.Now(), success: true}
	b.followMu.Unlock()
	if b.resolveFollowerThrottled("u1") {
		t.Fatal("lookup within success TTL should be blocked")
	}
}

// TestDeping checks the centered, capped mask, and that every login a viewer
// could have comes back changed, so printing it can't ping them.
func TestDeping(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"a", "a"},
		{"ab", "*b"},
		{"bob", "b*b"},
		{"abcd", "a*cd"},
		{"abcde", "ab*de"},   // one masked, edges kept
		{"abcdef", "ab*def"}, // centered single mask
		{"abcdefghi", "abcd*fghi"},
		{"abcdefghijkl", "abcde**hijkl"},   // two masked
		{"abcdefghijklm", "abcde***ijklm"}, // capped at three
		{"abcdefghijklmnopqrst", "abcdefgh***lmnopqrst"}, // long name still capped at three
	}
	for _, c := range cases {
		got := deping(c.in)
		if got != c.want {
			t.Errorf("deping(%q) = %q, want %q", c.in, got, c.want)
		}
		if len(c.in) >= 2 && (got == c.in || len(got) != len(c.in)) {
			t.Errorf("deping(%q) = %q must change the login and keep its length", c.in, got)
		}
	}
}

// TestGrantAll credits everyone present except blocked logins, and errors on an
// empty or unavailable chatter list.
func TestGrantAll(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{}
	cfg.Loyalty.CurrencyName = "points"
	b := &Bot{
		cfg:     cfg,
		store:   st,
		loyalty: loyalty.New(st, cfg.Loyalty),
		chatters: fakeChatters{users: []Chatter{
			{ID: "1", Login: "alice"},
			{ID: "2", Login: "bob"},
			{ID: "3", Login: "nightbot"}, // a DefaultBlockedBot: excluded
		}},
	}

	credited, err := b.grantAll(context.Background(), 150_000)
	if err != nil {
		t.Fatalf("grantAll: %v", err)
	}
	if credited != 2 {
		t.Errorf("credited = %d, want 2 (nightbot is excluded)", credited)
	}
	if got := st.Get("1", "alice").Points; got != 150_000 {
		t.Errorf("alice points = %d, want 150000", got)
	}
	if got := st.Get("3", "nightbot").Points; got != 0 {
		t.Errorf("blocked bot points = %d, want 0", got)
	}

	// An empty list is an error, so the caller can refund.
	b.chatters = fakeChatters{users: nil}
	if _, err := b.grantAll(context.Background(), 1); err == nil {
		t.Error("grantAll on an empty chatter list should error")
	}
}

func recvOut(ch chan string) (string, bool) {
	select {
	case m := <-ch:
		return m, true
	default:
		return "", false
	}
}

// TestAnnounce expands placeholders and honors the enabled flag and blank
// templates.
func TestAnnounce(t *testing.T) {
	cfg := &config.Config{}
	cfg.Twitch.Channel = "chan"
	cfg.Events.Enabled = true
	b := newTestBot(cfg)

	b.announce("welcome {user} to {channel}!", "{user}", "Bob")
	msg, ok := recvOut(b.outbound)
	if !ok {
		t.Fatal("expected a queued announcement")
	}
	if want := "welcome Bob to chan!"; msg != want {
		t.Errorf("announce text = %q, want %q", msg, want)
	}

	// Blank template: silenced for that event.
	b.announce("", "{user}", "Bob")
	if _, ok := recvOut(b.outbound); ok {
		t.Error("blank template should not enqueue a message")
	}

	// Master switch off: nothing announced.
	b.cfg.Events.Enabled = false
	b.announce("welcome {user}", "{user}", "Bob")
	if _, ok := recvOut(b.outbound); ok {
		t.Error("disabled events should not enqueue a message")
	}
}

func TestSplitMessage(t *testing.T) {
	if got := splitMessage("short", 500); len(got) != 1 || got[0] != "short" {
		t.Fatalf("short message split: %q", got)
	}
	long := strings.Repeat("word ", 250) // 1250 runes
	parts := splitMessage(long, 500)
	if len(parts) != 3 {
		t.Fatalf("got %d parts, want 3", len(parts))
	}
	for _, p := range parts {
		if n := len([]rune(p)); n > 500 || n == 0 {
			t.Fatalf("part length %d out of range", n)
		}
		if strings.HasPrefix(p, " ") || strings.HasSuffix(p, " ") || strings.Contains(p, "wor d") {
			t.Fatalf("bad cut: %q", p)
		}
	}
	// A run with no spaces is still hard-split at the limit.
	if parts := splitMessage(strings.Repeat("x", 1001), 500); len(parts) != 3 || len(parts[2]) != 1 {
		t.Fatalf("unbroken run split wrong: %d parts", len(parts))
	}
}

func TestMentionName(t *testing.T) {
	cases := []struct{ display, login, want string }{
		{"CoolGuy", "coolguy", "CoolGuy"},
		{"日本語", "nihongo", "nihongo"},
		{"", "plain", "plain"},
	}
	for _, c := range cases {
		if got := mentionName(User{DisplayName: c.display, Name: c.login}); got != c.want {
			t.Errorf("mentionName(%q,%q) = %q, want %q", c.display, c.login, got, c.want)
		}
	}
}

// TestSanitizeOutbound defuses a leading '/' or '.', even behind whitespace
// or zero-width characters, and drops control and bidi characters.
func TestSanitizeOutbound(t *testing.T) {
	cases := []struct{ in, want string }{
		{"hello", "hello"},
		{"/ban someone", " /ban someone"},
		{"  .timeout x", " .timeout x"},
		{"\u3000/ban x", " /ban x"},
		{"\u200b/ban x", " /ban x"},
		{"\ufeff.mod x", " .mod x"},
		{"a\u2028b\u0085c", "a b c"},
		{"x\u202egnp.exe", "xgnp.exe"},
		{"bell\x07\u009b", "bell"},
		{"ok 1/2 or .5", "ok 1/2 or .5"},
	}
	for _, c := range cases {
		if got := sanitizeOutbound(c.in); got != c.want {
			t.Errorf("sanitizeOutbound(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestSayGuardsEveryPart: a long line split at a space can't leave a '/' or
// '.' at the start of a later part, and no part goes over the limit.
func TestSayGuardsEveryPart(t *testing.T) {
	b := newTestBot(&config.Config{})
	head := strings.Repeat("a", maxChatRunes-2)
	b.say(head + " /ban victim")
	var parts []string
	for {
		p, ok := recvOut(b.outbound)
		if !ok {
			break
		}
		parts = append(parts, p)
	}
	if len(parts) != 2 {
		t.Fatalf("got %d parts, want 2: %q", len(parts), parts)
	}
	for _, p := range parts {
		if config.StartsWithCommandSigil(p) && !strings.HasPrefix(p, " ") {
			t.Errorf("part runs as a command: %q", p)
		}
		if n := len([]rune(p)); n > maxChatRunes {
			t.Errorf("part has %d runes, over the %d limit", n, maxChatRunes)
		}
	}
	if parts[1] != " /ban victim" {
		t.Errorf("second part = %q, want it defused", parts[1])
	}
}
