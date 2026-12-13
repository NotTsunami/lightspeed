package bot

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/NotTsunami/lightspeed/internal/config"
)

var modBadge = map[string]int{"moderator": 1}

// asMod sends a moderator's message and returns the bot's answer.
func asMod(t *testing.T, b *Bot, text string) string {
	t.Helper()
	b.HandleEvent(chatEvent("5", "amod", text, modBadge))
	return nextLine(t, b)
}

func TestCommandAddEditRemove(t *testing.T) {
	b, _, _ := newBot(t, nil)

	if got := asMod(t, b, "!command add discord Join us at https://discord.gg/example"); got != "@amod !discord added." {
		t.Fatalf("add answered %q", got)
	}
	b.HandleEvent(chatEvent("7", "viewer", "!discord", nil))
	if got := nextLine(t, b); got != "Join us at https://discord.gg/example" {
		t.Fatalf("the new command said %q", got)
	}
	// Commands added from chat share one short cooldown.
	b.HandleEvent(chatEvent("8", "other", "!discord", nil))
	noLine(t, b)

	if got := asMod(t, b, "!cmd edit !Discord Now at https://discord.gg/new"); got != "@amod !discord updated." {
		t.Fatalf("edit answered %q", got)
	}
	if got := asMod(t, b, "!discord"); got != "Now at https://discord.gg/new" {
		t.Fatalf("the edited command said %q", got)
	}
	if got := asMod(t, b, "!help custom"); !strings.Contains(got, "!discord") {
		t.Fatalf("!commands = %q, want it to list !discord", got)
	}

	if got := asMod(t, b, "!command remove discord"); got != "@amod !discord removed." {
		t.Fatalf("remove answered %q", got)
	}
	b.customCD = newCooldowns()
	b.HandleEvent(chatEvent("7", "viewer", "!discord", nil))
	noLine(t, b)
}

// TestCommandsFromChatSurviveARestart: they are kept in the database, counter
// included, and a removed one stays removed.
func TestCommandsFromChatSurviveARestart(t *testing.T) {
	b, st, tw := newBot(t, nil)
	asMod(t, b, "!command add hugs {user} gave hug number {count}")
	asMod(t, b, "!command add gone soon")
	asMod(t, b, "!command remove gone")
	if got := asMod(t, b, "!hugs"); got != "amod gave hug number 1" {
		t.Fatalf("first use = %q", got)
	}

	again, err := New(context.Background(), b.cfg, st, tw, testChannelID, Account{ID: testBotID, Login: "lightspeedbot"})
	if err != nil {
		t.Fatal(err)
	}
	if got := asMod(t, again, "!hugs"); got != "amod gave hug number 2" {
		t.Fatalf("after a restart = %q", got)
	}
	if _, ok := again.customCommand("gone"); ok {
		t.Fatal("a removed command came back")
	}

	// Removing a command drops its counter, so a new one of that name starts over.
	asMod(t, again, "!command remove hugs")
	asMod(t, again, "!command add hugs hug {count}")
	if got := asMod(t, again, "!hugs"); got != "hug 1" {
		t.Fatalf("a re-added command continued the old count: %q", got)
	}
}

// TestCommandManagementIsModOnly: viewers and VIPs can't touch the commands.
func TestCommandManagementIsModOnly(t *testing.T) {
	b, _, _ := newBot(t, nil)
	for _, badges := range []map[string]int{nil, {"vip": 1}, {"subscriber": 12}} {
		b.lastCmd = newCooldowns()
		b.HandleEvent(chatEvent("7", "viewer", "!command add free everyone gets points", badges))
		noLine(t, b)
	}
	if _, ok := b.customCommand("free"); ok {
		t.Fatal("a viewer added a command")
	}
	for _, badges := range []map[string]int{{"broadcaster": 1}, {"lead_moderator": 1}} {
		b.HandleEvent(chatEvent("6", "staff", "!command add rules be kind", badges))
		if got := nextLine(t, b); !strings.Contains(got, "!rules") {
			t.Fatalf("badges %v: %q", badges, got)
		}
		asMod(t, b, "!command remove rules")
	}
}

// TestCommandInputIsSanitized: nothing typed into !command can make the bot
// run a chat command, shadow one of its own, or repeat the junk back.
func TestCommandInputIsSanitized(t *testing.T) {
	b, st, _ := newBot(t, func(c *config.Config) {
		c.Commands.Custom = []config.CustomCommand{{Name: "socials", Response: "from the config"}}
	})
	for text, want := range map[string]string{
		"!command":                                        "usage:",
		"!command add":                                    "usage:",
		"!command explode x y":                            "usage:",
		"!command add x":                                  "needs a response",
		"!command add x \u200b\u200b":                     "needs a response",
		"!command add bad-name hi":                        "letters, digits or underscores",
		"!command add https://evil.example hi":            "letters, digits or underscores",
		"!command add caf\u00e9 hi":                       "letters, digits or underscores",
		"!command add " + strings.Repeat("a", 26) + " hi": "letters, digits or underscores",
		"!command add points hi":                          "!points is a built-in command",
		"!command add bal hi":                             "!bal is a built-in command", // an alias
		"!command edit command hi":                        "!command is a built-in command",
		"!command add socials hi":                         "set in the config file",
		"!command edit socials hi":                        "set in the config file",
		"!command remove socials":                         "set in the config file",
		"!command edit nothere hi":                        "doesn't exist",
		"!command remove nothere":                         "doesn't exist",
		"!command add x /ban someone":                     "can't start with",
		"!command add x .timeout someone 600":             "can't start with",
		"!command add x \u200b/ban someone":               "can't start with",
		"!command add x !addpoints all 1000000":           "can't start with",
		"!command add x " + strings.Repeat("y", 401):      "too long",
	} {
		got := asMod(t, b, text)
		if !strings.Contains(got, want) {
			t.Errorf("%q answered %q, want it to mention %q", text, got, want)
		}
		if strings.Contains(got, "evil") || strings.Contains(got, "caf") || strings.Contains(got, "yyyy") {
			t.Errorf("%q had its argument repeated: %q", text, got)
		}
	}
	if saved, _ := st.Commands(); len(saved) != 0 {
		t.Fatalf("a refused command was saved: %+v", saved)
	}
	if cc, _ := b.customCommand("socials"); cc.Response != "from the config" {
		t.Fatalf("the config file's command changed: %+v", cc)
	}

	// Control characters and line breaks never reach the stored response, and
	// the name is stored lowercase without the prefix.
	asMod(t, b, "!command add !ShOut hello\u202e there\x07 friend")
	if cc, ok := b.customCommand("shout"); !ok || cc.Response != "hello there friend" {
		t.Fatalf("stored command = %+v, %v", cc, ok)
	}
	if got := asMod(t, b, "!command add shout again"); !strings.Contains(got, "already exists") {
		t.Errorf("adding a command twice answered %q", got)
	}
}

func TestCommandLimit(t *testing.T) {
	b, _, _ := newBot(t, nil)
	b.customMu.Lock()
	for i := range maxChatCommands {
		name := fmt.Sprint("c", i)
		b.custom[name] = chatCommand(name, "x")
	}
	b.customMu.Unlock()
	if got := asMod(t, b, "!command add onemore hi"); !strings.Contains(got, "remove one first") {
		t.Fatalf("the limit answered %q", got)
	}
	// Editing one that exists is still allowed at the limit.
	if got := asMod(t, b, "!command edit c0 hi"); !strings.Contains(got, "updated") {
		t.Fatalf("edit at the limit answered %q", got)
	}
}

// TestSavedCommandCannotShadow: a chat command whose name the config file or
// a new built-in has since taken is not loaded over it.
func TestSavedCommandCannotShadow(t *testing.T) {
	b, st, tw := newBot(t, nil)
	if err := st.SaveCommand("points", "hijacked"); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCommand("socials", "from chat"); err != nil {
		t.Fatal(err)
	}
	cfg := *b.cfg
	cfg.Commands.Custom = []config.CustomCommand{{Name: "socials", Response: "from the config"}}
	again, err := New(context.Background(), &cfg, st, tw, testChannelID, Account{ID: testBotID, Login: "lightspeedbot"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := again.customCommand("points"); ok {
		t.Error("a saved command shadows a built-in")
	}
	if cc, _ := again.customCommand("socials"); cc.Response != "from the config" || cc.fromChat {
		t.Errorf("the config file's command lost to a saved one: %+v", cc)
	}
}
