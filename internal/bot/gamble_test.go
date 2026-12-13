package bot

import (
	"strings"
	"testing"

	"github.com/NotTsunami/lightspeed/internal/config"
)

func gambleBot(t *testing.T) *Bot {
	t.Helper()
	b, st, _ := newBot(t, func(c *config.Config) {
		c.Gamble = config.GambleConfig{WinChance: 0.6, PayoutMultiplier: 2, MinWager: 10, MaxWager: 500,
			WinMessage: "won {amount} {currency}, balance {balance}", LoseMessage: "lost {amount} of {wager}, balance {balance}"}
	})
	st.AddPoints("7", "viewer", 1000)
	return b
}

// restarted returns a new bot over b's database, with b's config after
// mutate.
func restarted(t *testing.T, b *Bot, mutate func(*config.Config)) *Bot {
	t.Helper()
	cfg := *b.cfg
	if mutate != nil {
		mutate(&cfg)
	}
	next, err := New(b.ctx, &cfg, b.store, b.tw, testChannelID, Account{ID: testBotID, Login: "lightspeedbot"})
	if err != nil {
		t.Fatal(err)
	}
	return next
}

// TestGambleWinRateSurvivesRestart: the rate set from chat is still in force
// after a restart, until gamble.win_chance is edited.
func TestGambleWinRateSurvivesRestart(t *testing.T) {
	b := gambleBot(t)
	if got := restarted(t, b, nil).gambleWinChance(); got != 0.6 {
		t.Fatalf("with nothing set from chat the win chance is %v, want the config's 0.6", got)
	}

	asMod(t, b, "!gamblewinrate 33.33%")
	b = restarted(t, b, nil)
	if got := b.gambleWinChance(); got != 0.3333 {
		t.Fatalf("after a restart the win chance is %v, want the 0.3333 set from chat", got)
	}
	// Set again after a restart, it is still measured against the config.
	asMod(t, b, "!gamblewinrate 0.1")
	if got := restarted(t, b, nil).gambleWinChance(); got != 0.1 {
		t.Fatalf("after a second change and restart the win chance is %v, want 0.1", got)
	}

	// Editing the config is the newer change: it applies, and going back to the
	// old config value doesn't bring the chat rate back.
	edited := restarted(t, b, func(c *config.Config) { c.Gamble.WinChance = 0.7 })
	if got := edited.gambleWinChance(); got != 0.7 {
		t.Fatalf("after editing gamble.win_chance the win chance is %v, want 0.7", got)
	}
	if got := restarted(t, b, nil).gambleWinChance(); got != 0.6 {
		t.Fatalf("the discarded chat rate came back: win chance %v, want 0.6", got)
	}
}

// TestGambleWinRateIgnoresUnreadableSetting: a saved value that isn't a rate
// is discarded, not applied.
func TestGambleWinRateIgnoresUnreadableSetting(t *testing.T) {
	b := gambleBot(t)
	for _, saved := range []string{"", "lots", "0.5", "1.5 0.6", "-1 0.6", "NaN 0.6"} {
		if err := b.store.SaveSetting(winRateSetting, saved); err != nil {
			t.Fatal(err)
		}
		if got := restarted(t, b, nil).gambleWinChance(); got != 0.6 {
			t.Errorf("a saved %q gave a win chance of %v, want the config's 0.6", saved, got)
		}
		if _, ok, _ := b.store.Setting(winRateSetting); ok {
			t.Errorf("a saved %q was kept", saved)
		}
	}
}

// TestGambleWinRateNotChangedWhenUnsaved: if the rate can't be saved it isn't
// applied either, so chat and the next restart agree.
func TestGambleWinRateNotChangedWhenUnsaved(t *testing.T) {
	b := gambleBot(t)
	b.store.Close()
	if got := asMod(t, b, "!gamblewinrate 0.9"); got != "@amod I couldn't save that. Try again." {
		t.Fatalf("a failed save answered %q", got)
	}
	if got := b.gambleWinChance(); got != 0.6 {
		t.Fatalf("a rate that wasn't saved was applied: %v", got)
	}
}

func TestGambleWinRateCommand(t *testing.T) {
	b := gambleBot(t)

	// Mod-only: a viewer or a VIP gets nothing and changes nothing.
	for _, badges := range []map[string]int{nil, {"vip": 1}} {
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent("7", "viewer", "!gamblewinrate 1", badges))
		noLine(t, b)
	}
	if got := asMod(t, b, "!gamblewinrate"); got != "@amod the gamble win rate is 60%." {
		t.Fatalf("showing the rate answered %q", got)
	}

	if got := asMod(t, b, "!gamblewinrate 1.0"); got != "@amod the gamble win rate is now 100% (it was 60%)." {
		t.Fatalf("setting 1.0 answered %q", got)
	}
	for range 20 {
		b.gambleCD = newCooldowns()
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent("7", "viewer", "!gamble 10", nil))
		if got := nextLine(t, b); !strings.Contains(got, "won 10 points") {
			t.Fatalf("at a 100%% win rate a gamble answered %q", got)
		}
	}

	if got := asMod(t, b, "!winrate 0 %"); !strings.Contains(got, "now 0%") || !strings.Contains(got, "it was 100%") {
		t.Fatalf("setting 0 %% answered %q", got)
	}
	for range 20 {
		b.gambleCD = newCooldowns()
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent("7", "viewer", "!gamble 10", nil))
		if got := nextLine(t, b); !strings.Contains(got, "lost 10") {
			t.Fatalf("at a 0%% win rate a gamble answered %q", got)
		}
	}

	if got := asMod(t, b, "!gamblewinrate 12.5%"); !strings.Contains(got, "now 12.5%") {
		t.Fatalf("setting 12.5%% answered %q", got)
	}
	for _, bad := range []string{"45", "1.5", "-0.2", "150%", "nan", "lots", "0.5 0.6"} {
		if got := asMod(t, b, "!gamblewinrate "+bad); !strings.Contains(got, "give a rate from 0 to 1") {
			t.Errorf("%q answered %q", bad, got)
		}
	}
	if got := b.gambleWinChance(); got != 0.125 {
		t.Fatalf("a refused rate changed the win chance to %v", got)
	}
	// The config itself is untouched: the rate is kept in the database.
	if b.cfg.Gamble.WinChance != 0.6 {
		t.Fatalf("the config's win chance changed to %v", b.cfg.Gamble.WinChance)
	}
}

func TestFormatPercent(t *testing.T) {
	for rate, want := range map[float64]string{0: "0%", 1: "100%", 0.6: "60%", 0.45: "45%", 0.125: "12.5%", 0.3333: "33.33%", 0.005: "0.5%", 0.29: "29%"} {
		if got := formatPercent(rate); got != want {
			t.Errorf("formatPercent(%v) = %q, want %q", rate, got, want)
		}
	}
}

func TestGambleRules(t *testing.T) {
	b := gambleBot(t)
	say := func(text string) string {
		t.Helper()
		b.gambleCD = newCooldowns()
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent("7", "viewer", text, nil))
		return nextLine(t, b)
	}
	for text, want := range map[string]string{
		"!gamble":      "usage:",
		"!gamble 5":    "minimum wager is 10",
		"!gamble -5":   "wager must be positive",
		"!gamble lots": "couldn't read that amount",
		"!gamble 5000": "of 500,", // capped at max_wager
	} {
		b.winChance.Store(0) // a sure loss, so the reply shows the stake
		if got := say(text); !strings.Contains(got, want) {
			t.Errorf("%q answered %q, want it to mention %q", text, got, want)
		}
	}

	// The cooldown names the wait.
	b.cfg.Gamble.CooldownSeconds = 30
	say("!gamble 10")
	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("7", "viewer", "!bet 10", nil))
	if got := nextLine(t, b); !strings.Contains(got, "slow down") {
		t.Errorf("a gamble inside the cooldown answered %q", got)
	}

	// With nothing left there is nothing to wager.
	b.store.AddPoints("7", "viewer", -1_000_000)
	if got := say("!gamble all"); !strings.Contains(got, "no points to gamble") {
		t.Errorf("gambling with nothing answered %q", got)
	}
}
