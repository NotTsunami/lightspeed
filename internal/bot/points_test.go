package bot

import (
	"errors"
	"strings"
	"testing"

	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/helix"
)

// pointsBot is a bot whose viewers alice and bob hold 1000 points each.
func pointsBot(t *testing.T) (*Bot, *fakeTwitch, func(userID, login, text string, badges map[string]int) string) {
	t.Helper()
	b, st, tw := newBot(t, func(c *config.Config) {
		c.Loyalty.BlockedUsers = []string{"altaccount"}
	})
	st.AddPoints("1", "alice", 1000)
	st.AddPoints("2", "bob", 1000)
	say := func(userID, login, text string, badges map[string]int) string {
		t.Helper()
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent(userID, login, text, badges))
		return nextLine(t, b)
	}
	return b, tw, say
}

func TestPointsAndGive(t *testing.T) {
	b, _, say := pointsBot(t)
	if got := say("1", "alice", "!points", nil); got != "@alice you have 1000 points." {
		t.Fatalf("!points = %q", got)
	}
	if got := say("1", "alice", "!give @bob 250", nil); got != "@alice you gave 250 points to @bob. balance: 750." {
		t.Fatalf("!give = %q", got)
	}
	if got := say("1", "alice", "!tip bob 50%", nil); !strings.Contains(got, "you gave 375 points to @bob") {
		t.Fatalf("!tip 50%% = %q", got)
	}
	if a, bo := b.store.Get("1", "").Points, b.store.Get("2", "").Points; a != 375 || bo != 1625 {
		t.Fatalf("balances: alice %d, bob %d", a, bo)
	}
	for text, want := range map[string]string{
		"!give":             "usage:",
		"!give @bob":        "usage:",
		"!give @alice 5":    "can't give to yourself",
		"!give @bob 0":      "couldn't read that amount",
		"!give @bob lots":   "couldn't read that amount",
		"!give @bob 9999":   "you only have 375",
		"!give @stranger 5": "don't know @stranger",
		"!give !!! 5":       "who do you want to give to",
	} {
		if got := say("1", "alice", text, nil); !strings.Contains(got, want) {
			t.Errorf("%q answered %q, want it to mention %q", text, got, want)
		}
	}
	b.store.AddPoints("1", "alice", -375)
	if got := say("1", "alice", "!give @bob 5", nil); !strings.Contains(got, "no points to give") {
		t.Errorf("giving with nothing answered %q", got)
	}
}

// TestGiveToExcludedAccountIsAllowed: exclusion stops an account earning and
// being granted points by !addpoints. A viewer may still give it their own.
func TestGiveToExcludedAccountIsAllowed(t *testing.T) {
	b, _, say := pointsBot(t)
	b.HandleEvent(chatEvent("9", "altaccount", "hello", nil)) // known to the bot

	if got := say("1", "alice", "!give @altaccount 100", nil); !strings.Contains(got, "you gave 100 points to @altaccount") {
		t.Fatalf("giving to an excluded account answered %q", got)
	}
	if p := b.store.Get("9", "").Points; p != 100 {
		t.Fatalf("the excluded account holds %d points, want the 100 it was given", p)
	}
	if got := say("5", "amod", "!addpoints @altaccount 100", modBadge); !strings.Contains(got, "is excluded from points") {
		t.Fatalf("!addpoints to an excluded account answered %q", got)
	}
}

func TestAddPoints(t *testing.T) {
	b, tw, say := pointsBot(t)
	// In order: each balance follows from the one before.
	for _, c := range []struct{ text, want string }{
		{"!addpoints", "usage:"},
		{"!addpoints @alice", "usage:"},
		{"!addpoints @alice lots", "couldn't read that amount"},
		{"!addpoints @alice 0", "couldn't read that amount"},
		{"!addpoints @alice 1.5k", "added 1500 points to @alice. balance: 2500."},
		{"!addpoints @alice -500", "removed 500 points from @alice. balance: 2000."},
		{"!addpoints @alice -999999", "balance: 0."}, // never below zero
		{"!addpoints @stranger 5", "don't know @stranger"},
	} {
		if got := say("5", "amod", c.text, modBadge); !strings.Contains(got, c.want) {
			t.Errorf("%q answered %q, want it to mention %q", c.text, got, c.want)
		}
	}

	tw.set(func(f *fakeTwitch) {
		f.chatters = []helix.User{{ID: "1", Login: "alice"}, {ID: "2", Login: "bob"}, {ID: "9", Login: "altaccount"}}
	})
	if got := say("5", "amod", "!addpoints all 100", modBadge); got != "@amod added 100 points to 2 chatters." {
		t.Fatalf("!addpoints all = %q", got)
	}
	if a, alt := b.store.Get("1", "").Points, b.store.Get("9", "").Points; a != 100 || alt != 0 {
		t.Fatalf("after addpoints all: alice %d, excluded account %d", a, alt)
	}
	tw.set(func(f *fakeTwitch) { f.chattersErr = errors.New("not a moderator") })
	if got := say("5", "amod", "!addpoints all 100", modBadge); !strings.Contains(got, "couldn't read the chatter list") {
		t.Fatalf("!addpoints all with no chatter list = %q", got)
	}
}

func TestLeaderboardAndUptime(t *testing.T) {
	b, tw, say := pointsBot(t)
	b.store.AddPoints("2", "bob", 500)
	got := say("1", "alice", "!top", nil)
	if !strings.HasPrefix(got, "🏆 1. ") || !strings.Contains(got, "(1500)") || !strings.Contains(got, "(1000)") {
		t.Fatalf("leaderboard = %q", got)
	}
	if strings.Contains(got, "bob") || strings.Contains(got, "alice") {
		t.Fatalf("the leaderboard pings its viewers: %q", got)
	}

	if got := say("1", "alice", "!uptime", nil); got != "mychannel is offline." {
		t.Fatalf("offline uptime = %q", got)
	}
	tw.set(func(f *fakeTwitch) { f.live = true })
	if got := say("1", "alice", "!uptime", nil); got != "@alice the stream has been live for 1 hour, 30 minutes." {
		t.Fatalf("live uptime = %q", got)
	}
}

func TestEightBall(t *testing.T) {
	b, _, _ := newBot(t, func(c *config.Config) {
		c.Fun = config.FunConfig{Enabled: true, EightBallResponses: []string{"Yes."}}
	})
	b.HandleEvent(chatEvent("7", "viewer", "!8ball", nil))
	if got := nextLine(t, b); !strings.Contains(got, "ask me a yes/no question") {
		t.Fatalf("no question = %q", got)
	}
	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("7", "viewer", "!eightball will it rain?", nil))
	if got := nextLine(t, b); got != "@viewer 🎱 Yes." {
		t.Fatalf("answer = %q", got)
	}
}

// TestCustomCommandPlaceholders: {user}, {channel} and a persistent {count}.
func TestCustomCommandPlaceholders(t *testing.T) {
	b, _, _ := newBot(t, func(c *config.Config) {
		c.Commands.Custom = []config.CustomCommand{
			{Name: "hugs", Response: "{user} hugged {channel}: {count} so far"},
			{Name: "staff", Response: "staff only", ModOnly: true},
		}
	})
	for i, want := range []string{"viewer hugged mychannel: 1 so far", "viewer hugged mychannel: 2 so far"} {
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent("7", "viewer", "!hugs", nil))
		if got := nextLine(t, b); got != want {
			t.Fatalf("use %d = %q, want %q", i+1, got, want)
		}
	}
	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("7", "viewer", "!staff", nil))
	noLine(t, b)
	if got := asMod(t, b, "!staff"); got != "staff only" {
		t.Fatalf("mod-only command for a mod = %q", got)
	}
}
