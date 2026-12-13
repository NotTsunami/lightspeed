package bot

import (
	"strings"
	"testing"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
)

// duelBot is a bot with two chatters holding 1000 points each.
func duelBot(t *testing.T) (*Bot, func(userID, login, text string) string) {
	t.Helper()
	b, st, _ := newBot(t, func(c *config.Config) {
		c.Duel = config.DuelConfig{MinWager: 10, AcceptSeconds: 60, WinMessage: "{winner} beats {loser} for {amount} {currency}"}
	})
	for id, login := range map[string]string{"1": "alice", "2": "bob", "3": "carol"} {
		st.AddPoints(id, login, 1000)
	}
	say := func(userID, login, text string) string {
		t.Helper()
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent(userID, login, text, nil))
		return nextLine(t, b)
	}
	return b, say
}

func TestDuelAcceptedMovesTheWager(t *testing.T) {
	b, say := duelBot(t)
	if got := say("1", "alice", "!duel @bob 200"); !strings.Contains(got, "@bob") || !strings.Contains(got, "200 points") || !strings.Contains(got, "!accept") {
		t.Fatalf("challenge line = %q", got)
	}
	if got := say("2", "bob", "!accept"); !strings.Contains(got, " beats ") || !strings.Contains(got, "for 200 points") {
		t.Fatalf("result line = %q", got)
	}
	alice, bob := b.store.Get("1", "").Points, b.store.Get("2", "").Points
	if alice+bob != 2000 || (alice != 1200 && alice != 800) {
		t.Fatalf("balances after the duel: alice %d, bob %d; want 200 moved one way", alice, bob)
	}
	// The challenge is spent: a second !accept does nothing.
	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("2", "bob", "!accept", nil))
	noLine(t, b)
}

func TestDuelDeclined(t *testing.T) {
	b, say := duelBot(t)
	say("1", "alice", "!duel bob 200")
	if got := say("2", "bob", "!decline"); !strings.Contains(got, "declined") {
		t.Fatalf("decline line = %q", got)
	}
	if a, bo := b.store.Get("1", "").Points, b.store.Get("2", "").Points; a != 1000 || bo != 1000 {
		t.Fatalf("a declined duel moved points: alice %d, bob %d", a, bo)
	}
}

// TestDuelChallengeIsNotReplaced: a third chatter can't cancel an open
// challenge by challenging the same target; the challenger can change theirs.
func TestDuelChallengeIsNotReplaced(t *testing.T) {
	b, say := duelBot(t)
	say("1", "alice", "!duel @bob 200")
	if got := say("3", "carol", "!duel @bob 10"); !strings.Contains(got, "already has a duel") {
		t.Fatalf("second challenger got %q", got)
	}
	if d := b.duels["2"]; d == nil || d.challengerID != "1" || d.amount != 200 {
		t.Fatalf("alice's challenge was replaced: %+v", d)
	}

	if got := say("1", "alice", "!duel @bob 300"); !strings.Contains(got, "300 points") {
		t.Fatalf("the challenger raising their own challenge got %q", got)
	}

	// Once a challenge has expired, the target is free again.
	b.duelMu.Lock()
	b.duels["2"].expires = time.Now().Add(-time.Second)
	b.duelMu.Unlock()
	if got := say("3", "carol", "!duel @bob 10"); !strings.Contains(got, "@carol challenges you") {
		t.Fatalf("challenge after the first expired got %q", got)
	}
}

func TestDuelRefusals(t *testing.T) {
	b, say := duelBot(t)
	for text, want := range map[string]string{
		"!duel":               "usage:",
		"!duel @alice 50":     "can't duel yourself",
		"!duel @bob 5":        "minimum duel wager is 10",
		"!duel @bob 5000":     "you only have 1000",
		"!duel @bob nonsense": "couldn't read that amount",
		"!duel @stranger 50":  "don't know @stranger",
	} {
		if got := say("1", "alice", text); !strings.Contains(got, want) {
			t.Errorf("%q answered %q, want it to mention %q", text, got, want)
		}
	}
	b.store.AddPoints("2", "bob", -950) // bob can no longer cover much
	if got := say("1", "alice", "!duel @bob 500"); !strings.Contains(got, "@bob can't cover 500") {
		t.Errorf("uncoverable challenge answered %q", got)
	}

	// An accepted duel is called off if someone spent their stake meanwhile.
	say("1", "alice", "!duel @bob 40")
	b.store.AddPoints("1", "alice", -1000)
	if got := say("2", "bob", "!accept"); !strings.Contains(got, "duel off") {
		t.Errorf("accept with an empty stake answered %q", got)
	}

	// An expired challenge can't be accepted.
	b.store.AddPoints("1", "alice", 1000)
	say("1", "alice", "!duel @bob 40")
	b.duelMu.Lock()
	b.duels["2"].expires = time.Now().Add(-time.Second)
	b.duelMu.Unlock()
	if got := say("2", "bob", "!accept"); !strings.Contains(got, "expired") {
		t.Errorf("accepting an expired challenge answered %q", got)
	}
}

func TestDuelCooldown(t *testing.T) {
	b, say := duelBot(t)
	b.cfg.Duel.CooldownSeconds = 30
	say("1", "alice", "!duel @bob 50")
	if got := say("1", "alice", "!duel @carol 50"); !strings.Contains(got, "slow down") {
		t.Fatalf("a second challenge inside the cooldown answered %q", got)
	}
}
