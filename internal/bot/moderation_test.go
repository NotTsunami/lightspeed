package bot

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
)

func filtersWith(action string) func(*config.Config) {
	return func(c *config.Config) {
		c.Filters = config.FiltersConfig{Enabled: true, Action: action, TimeoutSeconds: 600, BlockedWords: []string{"badword"}}
	}
}

// spam sends n distinct blocked messages from one chatter.
func spam(b *Bot, userID, login string, n int) {
	for i := range n {
		ev := chatEvent(userID, login, "badword", nil)
		ev.MessageID = fmt.Sprint(login, "-", i)
		b.HandleEvent(ev)
	}
}

func TestDeleteActionRemovesEachMessage(t *testing.T) {
	b, _, tw := newBot(t, filtersWith("delete"))
	spam(b, "7", "spammer", 3)
	eventually(t, "three deletions", func() bool { return len(tw.deletedIDs()) == 3 })
	if len(tw.timeoutCalls()) != 0 {
		t.Fatal("the delete action also timed the chatter out")
	}
	if got := queued(b); len(got) != 0 {
		t.Fatalf("the delete action spoke in chat: %q", got)
	}
}

// TestTimeoutSentOncePerChatter: the messages a chatter gets in before a
// timeout lands don't each cost another one.
func TestTimeoutSentOncePerChatter(t *testing.T) {
	b, _, tw := newBot(t, filtersWith("timeout"))
	spam(b, "7", "spammer", 5)
	spam(b, "8", "another", 2)
	eventually(t, "both chatters to be timed out", func() bool { return len(tw.timeoutCalls()) == 2 })
	b.jobs.Wait()
	calls := tw.timeoutCalls()
	if len(calls) != 2 {
		t.Fatalf("%d timeouts for two chatters: %+v", len(calls), calls)
	}
	for _, c := range calls {
		if c.seconds != 600 || c.reason == "" {
			t.Errorf("timeout %+v, want 600 seconds and a reason", c)
		}
	}
}

// TestModerationIsBounded: a spam wave queues a bounded number of Helix calls
// and drops the rest, instead of starting one goroutine per message.
func TestModerationIsBounded(t *testing.T) {
	b, _, tw := newBot(t, filtersWith("delete"))
	tw.hold = make(chan struct{})
	spam(b, "7", "spammer", 1000)
	if n := b.modJobs.admitted.Load(); n != b.modJobs.max {
		t.Fatalf("%d moderation calls queued for 1000 messages, want the cap of %d", n, b.modJobs.max)
	}
	close(tw.hold)
	b.jobs.Wait()
	if n := len(tw.deletedIDs()); n != int(b.modJobs.max) {
		t.Fatalf("%d deletions, want %d", n, b.modJobs.max)
	}
}

// TestVIPsBypassFiltersAndCooldowns: a VIP's messages aren't filtered and
// their commands don't wait on cooldowns, but VIP is not a moderator: the
// mod-only commands stay closed.
func TestVIPsBypassFiltersAndCooldowns(t *testing.T) {
	b, st, tw := newBot(t, func(c *config.Config) {
		filtersWith("timeout")(c)
		c.Filters.Presets = []string{"link_spam", "caps_spam"}
		c.Gamble = config.GambleConfig{WinChance: 1, PayoutMultiplier: 2, CooldownSeconds: 3600, MinWager: 1, WinMessage: "won", LoseMessage: "lost"}
		c.Duel = config.DuelConfig{CooldownSeconds: 3600, MinWager: 1, AcceptSeconds: 60}
		c.Commands.Custom = []config.CustomCommand{{Name: "discord", Response: "join us", CooldownSeconds: 3600}}
	})
	vip := map[string]int{"vip": 1}
	st.AddPoints("7", "vipviewer", 1000)
	st.AddPoints("8", "regular", 1000)

	for _, text := range []string{"badword", "LOOK AT THIS AMAZING THING", "my clip: example.com/clip"} {
		b.HandleEvent(chatEvent("7", "vipviewer", text, vip))
	}
	b.jobs.Wait()
	if calls := tw.timeoutCalls(); len(calls) != 0 {
		t.Fatalf("a VIP was moderated: %+v", calls)
	}

	// Back-to-back commands, inside both the per-user spacing and the game
	// cooldowns.
	for range 2 {
		b.HandleEvent(chatEvent("7", "vipviewer", "!gamble 10", vip))
		if got := nextLine(t, b); got != "@vipviewer won" {
			t.Fatalf("a VIP's gamble answered %q", got)
		}
	}
	for range 2 {
		b.HandleEvent(chatEvent("7", "vipviewer", "!duel @regular 10", vip))
		if got := nextLine(t, b); !strings.Contains(got, "challenges you") {
			t.Fatalf("a VIP's duel answered %q", got)
		}
	}

	// A regular chatter starts the custom command's cooldown; the VIP isn't
	// held by it, and a second regular chatter still is.
	b.HandleEvent(chatEvent("8", "regular", "!discord", nil))
	if got := nextLine(t, b); got != "join us" {
		t.Fatalf("custom command = %q", got)
	}
	b.HandleEvent(chatEvent("7", "vipviewer", "!discord", vip))
	if got := nextLine(t, b); got != "join us" {
		t.Fatalf("a VIP inside the cooldown got %q", got)
	}
	b.HandleEvent(chatEvent("9", "third", "!discord", nil))
	noLine(t, b)

	// Not a moderator.
	b.HandleEvent(chatEvent("7", "vipviewer", "!addpoints @regular 500", vip))
	noLine(t, b)
	if p := st.Get("8", "").Points; p != 1000 {
		t.Fatalf("a VIP ran a mod-only command: balance %d", p)
	}

	// A regular chatter is still held to all of it.
	b.HandleEvent(chatEvent("8", "regular", "badword", nil))
	eventually(t, "the regular chatter's timeout", func() bool { return len(tw.timeoutCalls()) == 1 })
}

// TestPermitOpensTheLinkFilterOnly: a permitted viewer may post links for the
// permit window; every other rule still applies to them, and to everyone else
// the link rule does too.
func TestPermitOpensTheLinkFilterOnly(t *testing.T) {
	b, _, tw := newBot(t, func(c *config.Config) {
		filtersWith("delete")(c)
		c.Filters.Presets = []string{"link_spam"}
		c.Filters.PermitSeconds = 60
	})
	mod := map[string]int{"moderator": 1}
	post := func(userID, login, id, text string) {
		ev := chatEvent(userID, login, text, nil)
		ev.MessageID = id
		b.HandleEvent(ev)
		b.jobs.Wait()
	}

	post("7", "viewer", "before", "my clip: example.com/clip")
	if got := tw.deletedIDs(); len(got) != 1 || got[0] != "before" {
		t.Fatalf("an unpermitted link was not deleted: %v", got)
	}

	// Viewers can't permit anyone, themselves included.
	b.HandleEvent(chatEvent("7", "viewer", "!permit @viewer", nil))
	noLine(t, b)

	b.HandleEvent(chatEvent("5", "amod", "!permit @Viewer", mod))
	if got := nextLine(t, b); got != "@viewer you can post links for the next 60 seconds." {
		t.Fatalf("permit line = %q", got)
	}
	post("7", "viewer", "permitted", "my clip: example.com/clip")
	post("7", "viewer", "swearing", "badword example.com/clip")
	post("8", "other", "someone-else", "also see example.com")
	if got := tw.deletedIDs(); len(got) != 3 || got[1] != "swearing" || got[2] != "someone-else" {
		t.Fatalf("deleted %v; want the permitted link kept, the blocked word and the other chatter's link removed", got)
	}

	// The permit runs out.
	b.permits.mark("viewer", time.Now().Add(-2*time.Minute))
	post("7", "viewer", "expired", "my clip: example.com/clip")
	if got := tw.deletedIDs(); len(got) != 4 || got[3] != "expired" {
		t.Fatalf("a link after the permit ran out was not deleted: %v", got)
	}

	for text, want := range map[string]string{"!permit": "usage:", "!permit https://x.example/y": notAUsername} {
		b.HandleEvent(chatEvent("5", "amod", text, mod))
		if got := nextLine(t, b); !strings.Contains(got, want) {
			t.Errorf("%q answered %q", text, got)
		}
	}
}

func TestFormatSeconds(t *testing.T) {
	for n, want := range map[int]string{1: "1 second", 60: "60 seconds", 90: "90 seconds", 120: "2 minutes", 300: "5 minutes", 3600: "60 minutes"} {
		if got := formatSeconds(n); got != want {
			t.Errorf("formatSeconds(%d) = %q, want %q", n, got, want)
		}
	}
}
