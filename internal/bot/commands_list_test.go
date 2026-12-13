package bot

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/NotTsunami/lightspeed/internal/config"
)

// listBot is a bot with config-file text commands, one of them mod-only.
func listBot(t *testing.T) *Bot {
	t.Helper()
	b, _, _ := newBot(t, func(c *config.Config) {
		c.Commands.Custom = []config.CustomCommand{
			{Name: "discord", Response: "join"},
			{Name: "modnote", Response: "secret", ModOnly: true},
		}
		c.Filters.Enabled, c.Filters.PermitSeconds = true, 60 // so !permit is available
	})
	return b
}

func TestCommandsListHidesModOnly(t *testing.T) {
	b := listBot(t)

	b.HandleEvent(chatEvent("7", "viewer", "!commands", nil))
	viewer := nextLine(t, b)
	for _, hidden := range []string{"!addpoints", "!permit", "!so", "!command ", "!gamblewinrate", "!discord"} {
		if strings.Contains(viewer, hidden) {
			t.Errorf("a viewer's !commands %q lists %s", viewer, strings.TrimSpace(hidden))
		}
	}
	if !strings.Contains(viewer, "!points") || !strings.HasSuffix(viewer, "· text commands: !commands custom") {
		t.Errorf("a viewer's !commands = %q", viewer)
	}

	mod := asMod(t, b, "!commands")
	for _, want := range []string{"!addpoints", "!permit", "!so", "!command", "!gamblewinrate", "!points"} {
		if !strings.Contains(mod, want) {
			t.Errorf("a mod's !commands %q is missing %s", mod, want)
		}
	}

	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("7", "viewer", "!commands custom", nil))
	if got := nextLine(t, b); got != "@viewer text commands: !discord" {
		t.Errorf("a viewer's !commands custom = %q", got)
	}
	if got := asMod(t, b, "!help custom"); got != "@amod text commands: !discord !modnote" {
		t.Errorf("a mod's !commands custom = %q", got)
	}
}

func TestCommandsListPages(t *testing.T) {
	b, st, _ := newBot(t, nil)
	for i := range maxChatCommands {
		if err := st.SaveCommand(fmt.Sprintf("a_long_command_name_%04d", i), "x"); err != nil {
			t.Fatal(err)
		}
	}
	custom, err := loadCustomCommands(b.cfg, st)
	if err != nil {
		t.Fatal(err)
	}
	b.custom = custom

	seen := 0
	pages := 0
	for page := 1; ; page++ {
		got := asMod(t, b, fmt.Sprintf("!commands custom %d", page))
		if n := utf8.RuneCountInString(got); n > maxChatRunes {
			t.Fatalf("page %d is %d runes, over one message", page, n)
		}
		if extra := queued(b); len(extra) != 0 {
			t.Fatalf("page %d took more than one message: %q", page, extra)
		}
		seen += strings.Count(got, "!a_long_command_name_")
		pages = page
		if !strings.Contains(got, "next: !commands custom") {
			break
		}
		if !strings.Contains(got, fmt.Sprintf("next: !commands custom %d)", page+1)) {
			t.Fatalf("page %d doesn't name the next one: %q", page, got)
		}
	}
	if seen != maxChatCommands {
		t.Fatalf("the pages listed %d commands, want %d", seen, maxChatCommands)
	}
	if got := asMod(t, b, fmt.Sprintf("!commands custom %d", pages+1)); got != fmt.Sprintf("@amod there are only %d pages.", pages) {
		t.Errorf("a page past the end answered %q", got)
	}
	for _, bad := range []string{"!commands 0", "!commands two", "!commands custom 1 2"} {
		if got := asMod(t, b, bad); got != "@amod usage: commands [custom] [page]" {
			t.Errorf("%q answered %q", bad, got)
		}
	}
}

func TestCommandsListCooldown(t *testing.T) {
	b := listBot(t)
	b.HandleEvent(chatEvent("7", "viewer", "!commands", nil))
	nextLine(t, b)

	// Another viewer asking for the same list inside the cooldown gets nothing.
	b.HandleEvent(chatEvent("8", "other", "!help", nil))
	noLine(t, b)
	// A different list has its own cooldown.
	b.lastCmd = newCooldowns()
	b.HandleEvent(chatEvent("8", "other", "!commands custom", nil))
	nextLine(t, b)
	// VIPs and mods are exempt.
	b.HandleEvent(chatEvent("9", "avip", "!commands", map[string]int{"vip": 1}))
	nextLine(t, b)
}

func TestCommandsListEmpty(t *testing.T) {
	b, _, _ := newBot(t, nil)
	if got := asMod(t, b, "!commands custom"); got != "@amod there are no text commands." {
		t.Errorf("an empty custom list answered %q", got)
	}
	if got := asMod(t, b, "!commands"); strings.Contains(got, "text commands") {
		t.Errorf("!commands points to an empty custom list: %q", got)
	}
}

func TestPaginate(t *testing.T) {
	got := paginate([]string{"aaaa", "bbb", "cc", "dddddddddd", "e"}, 8)
	want := [][]string{{"aaaa", "bbb"}, {"cc"}, {"dddddddddd"}, {"e"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("paginate = %v, want %v", got, want)
	}
	if got := paginate(nil, 8); len(got) != 0 {
		t.Fatalf("paginate(nil) = %v", got)
	}
}
