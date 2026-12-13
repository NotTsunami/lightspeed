package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// baseValid returns a minimally valid config the individual tests can mutate.
func baseValid() *Config {
	c := &Config{}
	c.applyDefaults()
	c.Twitch.Channel = "chan"
	c.Auth.ClientID = "cid"
	return c
}

// TestCustomCommandNormalize strips the prefix, lowercases, and trims the name.
func TestCustomCommandNormalize(t *testing.T) {
	c := baseValid()
	c.Commands.Custom = []CustomCommand{{Name: "  !Discord ", Response: "join"}}
	c.Normalize()
	if got := c.Commands.Custom[0].Name; got != "discord" {
		t.Fatalf("normalized name = %q, want %q", got, "discord")
	}
}

// TestGameMessagesBackfillBlank: a blank game message gets the default.
func TestGameMessagesBackfillBlank(t *testing.T) {
	c := baseValid()
	c.Gamble.WinMessage = ""
	c.Gamble.LoseMessage = "   "
	c.Duel.WinMessage = ""
	c.Normalize()
	if c.Gamble.WinMessage != DefaultGambleWinMessage {
		t.Errorf("gamble win = %q, want default", c.Gamble.WinMessage)
	}
	if c.Gamble.LoseMessage != DefaultGambleLoseMessage {
		t.Errorf("gamble lose = %q, want default", c.Gamble.LoseMessage)
	}
	if c.Duel.WinMessage != DefaultDuelWinMessage {
		t.Errorf("duel win = %q, want default", c.Duel.WinMessage)
	}
}

// TestGameMessagesStripControlChars removes CR/LF but keeps the text.
func TestGameMessagesStripControlChars(t *testing.T) {
	c := baseValid()
	c.Gamble.WinMessage = "won {amount}\r\nPRIVMSG #victim :pwned"
	c.Normalize()
	for _, bad := range []string{"\r", "\n"} {
		if got := c.Gamble.WinMessage; strings.Contains(got, bad) {
			t.Fatalf("gamble win still contains control char: %q", got)
		}
	}
}

// TestCustomCommandValidation rejects shadowing, duplicates, and empties.
func TestCustomCommandValidation(t *testing.T) {
	cases := map[string][]CustomCommand{
		"shadows builtin": {{Name: "gamble", Response: "x"}},
		// Built-ins added after the original hand-written shadow list.
		"shadows so":        {{Name: "so", Response: "x"}},
		"shadows shoutout":  {{Name: "shoutout", Response: "x"}},
		"shadows stats":     {{Name: "stats", Response: "x"}},
		"shadows addpoints": {{Name: "addpoints", Response: "x"}},
		"shadows watchtime": {{Name: "watchtime", Response: "x"}},
		"empty response":    {{Name: "discord", Response: ""}},
		"empty name":        {{Name: "", Response: "x"}},
		"duplicate":         {{Name: "x", Response: "a"}, {Name: "x", Response: "b"}},
	}
	for name, cmds := range cases {
		t.Run(name, func(t *testing.T) {
			c := baseValid()
			c.Commands.Custom = cmds
			c.Normalize()
			if err := c.Validate(); err == nil {
				t.Fatalf("expected validation error for %q", name)
			}
		})
	}

	c := baseValid()
	c.Commands.Custom = []CustomCommand{{Name: "discord", Response: "join {user}"}}
	c.Normalize()
	if err := c.Validate(); err != nil {
		t.Fatalf("valid custom command rejected: %v", err)
	}
}

// TestCustomCommandSigilRejected rejects responses Twitch would run as
// commands.
func TestCustomCommandSigilRejected(t *testing.T) {
	for _, resp := range []string{"/ban {user}", ".timeout {user} 600", "   /me waves"} {
		c := baseValid()
		c.Commands.Custom = []CustomCommand{{Name: "x", Response: resp}}
		c.Normalize()
		if err := c.Validate(); err == nil {
			t.Fatalf("expected rejection of command-sigil response %q", resp)
		}
	}
}

// TestCustomCommandStripsControlChars removes CR/LF from name and response.
func TestCustomCommandStripsControlChars(t *testing.T) {
	c := baseValid()
	c.Commands.Custom = []CustomCommand{
		{Name: "disc\x00ord", Response: "line one\r\nPRIVMSG #victim :pwned"},
	}
	c.Normalize()
	got := c.Commands.Custom[0]
	if got.Name != "discord" {
		t.Errorf("name not sanitized: %q", got.Name)
	}
	for _, r := range got.Response {
		if r == '\r' || r == '\n' {
			t.Fatalf("response retained a control char: %q", got.Response)
		}
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("sanitized command should validate: %v", err)
	}
}

// TestLoyaltyOffIsValid: loyalty off with game settings present is valid.
func TestLoyaltyOffIsValid(t *testing.T) {
	c := baseValid()
	c.Loyalty.Enabled = false
	if err := c.Validate(); err != nil {
		t.Fatalf("loyalty-off config rejected: %v", err)
	}
}

// TestBlockedUsersNormalized lowercases, strips a leading @, and drops blanks.
func TestBlockedUsersNormalized(t *testing.T) {
	c := baseValid()
	c.Loyalty.BlockedUsers = []string{"  @StreamBot ", "Nightbot", "   ", "moobot"}
	c.Normalize()
	got := c.Loyalty.BlockedUsers
	want := []string{"streambot", "nightbot", "moobot"}
	if len(got) != len(want) {
		t.Fatalf("blocked users = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("blocked users = %v, want %v", got, want)
		}
	}
}

// TestFilterPresetsNormalized lowercases, trims, and dedupes, keeping order.
func TestFilterPresetsNormalized(t *testing.T) {
	c := baseValid()
	c.Filters.Presets = []string{"  Profanity ", "ascii_spam", "", "profanity", "LINK_SPAM"}
	c.Normalize()
	got := c.Filters.Presets
	want := []string{"profanity", "ascii_spam", "link_spam"}
	if len(got) != len(want) {
		t.Fatalf("presets = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("presets = %v, want %v", got, want)
		}
	}
}

// TestFilterPresetValidation rejects unknown preset names and accepts known ones.
func TestFilterPresetValidation(t *testing.T) {
	c := baseValid()
	c.Filters.Presets = []string{"profanity", "not_a_preset"}
	if err := c.Validate(); err == nil {
		t.Fatalf("expected error for unknown preset")
	}

	c = baseValid()
	c.Filters.Presets = []string{"profanity", "caps_spam"}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid presets rejected: %v", err)
	}
}

// TestDisabledCommandsNormalized resolves aliases and dedupes, keeping order.
func TestDisabledCommandsNormalized(t *testing.T) {
	c := baseValid()
	c.Commands.Disabled = []string{" Bet ", "", "gamble", "TOP", "leaderboard"}
	c.Normalize()
	got := c.Commands.Disabled
	want := []string{"gamble", "leaderboard"} // "bet"→gamble, "top"→leaderboard, dupes dropped
	if len(got) != len(want) {
		t.Fatalf("disabled = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("disabled = %v, want %v", got, want)
		}
	}
}

// TestDisabledCommandValidation rejects unknown command names.
func TestDisabledCommandValidation(t *testing.T) {
	c := baseValid()
	c.Commands.Disabled = []string{"gamble", "not_a_command"}
	c.Normalize()
	if err := c.Validate(); err == nil {
		t.Fatalf("expected error for unknown disabled command")
	}

	c = baseValid()
	c.Commands.Disabled = []string{"bet", "uptime"}
	c.Normalize()
	if err := c.Validate(); err != nil {
		t.Fatalf("valid disabled commands rejected: %v", err)
	}
}

// TestCommandEnabled checks every trigger, and treats custom commands as
// enabled.
func TestCommandEnabled(t *testing.T) {
	c := baseValid()
	c.Commands.Disabled = []string{"gamble"}
	c.Normalize()
	if c.CommandEnabled("gamble") || c.CommandEnabled("bet") {
		t.Errorf("disabling gamble should silence it and its alias bet")
	}
	if !c.CommandEnabled("ping") {
		t.Errorf("ping should remain enabled")
	}
	if !c.CommandEnabled("mycustomcmd") {
		t.Errorf("non-built-in commands should report enabled")
	}
}

// TestTimeoutSecondsValidation: a duration <= 0 would permanently ban every
// filtered chatter, and Twitch caps timeouts at 14 days.
func TestTimeoutSecondsValidation(t *testing.T) {
	t.Run("zero with timeout action is rejected", func(t *testing.T) {
		c := baseValid()
		c.Filters.Action = "timeout"
		c.Filters.TimeoutSeconds = 0
		if err := c.Validate(); err == nil {
			t.Fatal("expected error: timeout action with timeout_seconds = 0")
		}
	})
	t.Run("over 14-day cap is rejected", func(t *testing.T) {
		c := baseValid()
		c.Filters.Action = "timeout"
		c.Filters.TimeoutSeconds = 1209601
		if err := c.Validate(); err == nil {
			t.Fatal("expected error: timeout_seconds beyond Twitch cap")
		}
	})
	t.Run("positive within cap is accepted", func(t *testing.T) {
		c := baseValid()
		c.Filters.Action = "timeout"
		c.Filters.TimeoutSeconds = 600
		if err := c.Validate(); err != nil {
			t.Fatalf("valid timeout config rejected: %v", err)
		}
	})
	t.Run("zero is fine for non-timeout actions", func(t *testing.T) {
		c := baseValid()
		c.Filters.Action = "delete"
		c.Filters.TimeoutSeconds = 0
		if err := c.Validate(); err != nil {
			t.Fatalf("delete action should not require timeout_seconds: %v", err)
		}
	})
}

// TestEventMessagesNormalize strips control characters but leaves a blank
// message blank, which silences that alert.
func TestEventMessagesNormalize(t *testing.T) {
	c := baseValid()
	c.Events.SubMessage = "thanks {user}\r\nPRIVMSG #victim :pwned"
	c.Events.FollowMessage = "" // intentionally silenced
	c.Normalize()
	if strings.ContainsAny(c.Events.SubMessage, "\r\n") {
		t.Fatalf("sub message retained control chars: %q", c.Events.SubMessage)
	}
	if c.Events.FollowMessage != "" {
		t.Fatalf("blank follow message was backfilled to %q; should stay disabled", c.Events.FollowMessage)
	}
}

// TestTimerValidation requires a positive interval and a non-empty message.
func TestTimerValidation(t *testing.T) {
	c := baseValid()
	for _, interval := range []int{0, -5, MinTimerInterval - 1} {
		c.Timers = []TimerConfig{{Name: "t", IntervalSeconds: interval, Message: "hi"}}
		if err := c.Validate(); err == nil {
			t.Fatalf("interval %d accepted; a timer that fast spams the channel", interval)
		}
	}

	c = baseValid()
	c.Timers = []TimerConfig{{Name: "t", IntervalSeconds: 60, Message: "hi", MinChatLines: -1}}
	if err := c.Validate(); err == nil {
		t.Fatalf("expected error for negative min_chat_lines")
	}

	c = baseValid()
	c.Timers = []TimerConfig{{Name: "t", IntervalSeconds: 60, Message: ""}}
	if err := c.Validate(); err == nil {
		t.Fatalf("expected error for empty message")
	}

	c = baseValid()
	c.Timers = []TimerConfig{{Name: "t", IntervalSeconds: 60, Message: "stay hydrated"}}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid timer rejected: %v", err)
	}
}

// TestBlockedPatternsMustCompile: a pattern typo is a config error, not a
// filter that silently never runs.
func TestBlockedPatternsMustCompile(t *testing.T) {
	c := baseValid()
	c.Filters.BlockedPatterns = []string{`(?i)free\s+followers`}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid pattern rejected: %v", err)
	}
	c.Filters.BlockedPatterns = append(c.Filters.BlockedPatterns, `(unclosed`)
	err := c.Validate()
	if err == nil || !strings.Contains(err.Error(), "(unclosed") {
		t.Fatalf("invalid pattern: err = %v, want it named", err)
	}
}

// TestLoyaltyIntervalValidation: an interval that would never award points is
// a config error while loyalty is on.
func TestLoyaltyIntervalValidation(t *testing.T) {
	c := baseValid()
	c.Loyalty.IntervalSeconds = 0
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "loyalty.interval_seconds") {
		t.Fatalf("err = %v, want loyalty.interval_seconds named", err)
	}
	c.Loyalty.Enabled = false
	if err := c.Validate(); err != nil {
		t.Fatalf("the interval should not matter with loyalty off: %v", err)
	}
}

// TestLoadForEdit: a missing file gives defaults, a broken one is an error.
// TestUnreadSettingsAreReported: a config with keys the bot doesn't read
// still loads, and the log names them, so a typo or a renamed setting doesn't
// fall back to its default unnoticed.
func TestUnreadSettingsAreReported(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	defer zap.ReplaceGlobals(zap.New(core))()

	path := filepath.Join(t.TempDir(), "config.toml")
	body := `[twitch]
channel = "chan"
[auth]
client_id = "cid"
[filters]
profanity_action = "timeout"
timout_seconds = 30
[stimulus]
enabled = true
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatalf("a config with unread settings should still load: %v", err)
	}
	if c.Filters.Action != "delete" || c.Filters.TimeoutSeconds != 600 {
		t.Errorf("unread settings changed the config: %+v", c.Filters)
	}
	if logs.Len() != 1 {
		t.Fatalf("%d warnings logged, want 1", logs.Len())
	}
	named, _ := logs.All()[0].ContextMap()["settings"].(string)
	for _, key := range []string{"filters.profanity_action", "filters.timout_seconds", "stimulus.enabled"} {
		if !strings.Contains(named, key) {
			t.Errorf("the warning names %q, missing %s", named, key)
		}
	}

	// A config with nothing unread says nothing.
	if err := os.WriteFile(path, []byte("[twitch]\nchannel = \"chan\"\n[auth]\nclient_id = \"cid\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil || logs.Len() != 1 {
		t.Errorf("a clean config: err %v, %d warnings in total (want still 1)", err, logs.Len())
	}
}

// TestEconomyValidation covers the points settings that would misbehave
// rather than fail: draining balances, wagers nothing can satisfy.
func TestEconomyValidation(t *testing.T) {
	for name, mutate := range map[string]func(*Config){
		"negative points per interval": func(c *Config) { c.Loyalty.PointsPerInterval = -1 },
		"zero sub multiplier":          func(c *Config) { c.Loyalty.SubMultiplier = 0 },
		"negative follower multiplier": func(c *Config) { c.Loyalty.FollowerMultiplier = -2 },
		"win chance over 1":            func(c *Config) { c.Gamble.WinChance = 1.5 },
		"negative payout":              func(c *Config) { c.Gamble.PayoutMultiplier = -1 },
		"negative gamble cooldown":     func(c *Config) { c.Gamble.CooldownSeconds = -1 },
		"negative gamble min":          func(c *Config) { c.Gamble.MinWager = -1 },
		"gamble max below min":         func(c *Config) { c.Gamble.MinWager, c.Gamble.MaxWager = 100, 50 },
		"negative duel cooldown":       func(c *Config) { c.Duel.CooldownSeconds = -1 },
		"duel max below min":           func(c *Config) { c.Duel.MinWager, c.Duel.MaxWager = 100, 50 },
		"zero accept window":           func(c *Config) { c.Duel.AcceptSeconds = 0 },
	} {
		c := baseValid()
		mutate(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
		// None of it is read with loyalty off.
		c.Loyalty.Enabled = false
		if err := c.Validate(); err != nil {
			t.Errorf("%s with loyalty off: %v", name, err)
		}
	}

	c := baseValid()
	c.Gamble.MinWager, c.Gamble.MaxWager = 100, 0 // 0 means no cap
	if err := c.Validate(); err != nil {
		t.Errorf("a minimum with no cap was rejected: %v", err)
	}
	c.Commands.Custom = []CustomCommand{{Name: "x", Response: "y", CooldownSeconds: -1}}
	if err := c.Validate(); err == nil {
		t.Error("a negative custom-command cooldown was accepted")
	}
}

func TestPermitSecondsValidation(t *testing.T) {
	for _, n := range []int{0, -1, 3601} {
		c := baseValid()
		c.Filters.PermitSeconds = n
		if err := c.Validate(); err == nil {
			t.Errorf("permit_seconds = %d accepted", n)
		}
	}
	c := baseValid()
	if c.Filters.PermitSeconds != 60 {
		t.Errorf("default permit_seconds = %d, want 60", c.Filters.PermitSeconds)
	}
	c.Filters.Enabled, c.Filters.PermitSeconds = false, 0
	if err := c.Validate(); err != nil {
		t.Errorf("permit_seconds is unused with filters off: %v", err)
	}
}

// TestCurrencyNameNormalized: the currency name is chat text like any other,
// and a blank one falls back to "points".
func TestCurrencyNameNormalized(t *testing.T) {
	c := baseValid()
	c.Loyalty.CurrencyName = "  gold\ncoins "
	c.Normalize()
	if c.Loyalty.CurrencyName != "gold coins" {
		t.Errorf("currency = %q, want it cleaned", c.Loyalty.CurrencyName)
	}
	c.Loyalty.CurrencyName = " \t "
	c.Normalize()
	if c.Loyalty.CurrencyName != "points" {
		t.Errorf("blank currency = %q, want the default", c.Loyalty.CurrencyName)
	}
}

// TestBlankPathsGetDefaults: a blank database or token path is the default
// file, not a temporary database that loses every point on restart.
func TestBlankPathsGetDefaults(t *testing.T) {
	c := baseValid()
	c.Database.Path, c.Auth.TokenPath = " ", ""
	c.Normalize()
	if c.Database.Path != "lightspeed.db" || c.Auth.TokenPath != "tokens.json" {
		t.Fatalf("blank paths became %q and %q", c.Database.Path, c.Auth.TokenPath)
	}
	c.Database.Path, c.Auth.TokenPath = " data/bot.db ", "t.json"
	c.Normalize()
	if c.Database.Path != "data/bot.db" || c.Auth.TokenPath != "t.json" {
		t.Fatalf("set paths became %q and %q", c.Database.Path, c.Auth.TokenPath)
	}
}

// TestSharedChatIgnoredByDefault: a config that doesn't mention shared chat
// stays out of it; one that opts in is respected.
func TestSharedChatIgnoredByDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	write := func(extra string) {
		t.Helper()
		body := "[twitch]\nchannel = \"chan\"\n" + extra + "[auth]\nclient_id = \"cid\"\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Twitch.IgnoreSharedChat {
		t.Error("shared chat should be ignored unless the config says otherwise")
	}
	write("ignore_shared_chat = false\n")
	if c, err = Load(path); err != nil || c.Twitch.IgnoreSharedChat {
		t.Errorf("ignore_shared_chat = false was not respected (%v)", err)
	}
}

func TestLoadForEdit(t *testing.T) {
	dir := t.TempDir()
	c, err := LoadForEdit(filepath.Join(dir, "missing.toml"))
	if err != nil || c.Commands.Prefix != "!" {
		t.Fatalf("missing file: %+v, %v", c, err)
	}
	broken := filepath.Join(dir, "broken.toml")
	if err := os.WriteFile(broken, []byte("[twitch]\nchannel = 'unterminated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadForEdit(broken); err == nil {
		t.Fatal("a config that does not parse must be an error")
	}
}

// TestSaveRoundTrip: a saved config loads back, and old keys the bot no longer
// has (twitch.username, auth.scopes) are ignored rather than rejected.
func TestSaveRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	c := baseValid()
	c.Timers = []TimerConfig{{Name: "t", IntervalSeconds: 60, Message: "hi"}}
	if err := Save(path, c); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil || loaded.Twitch.Channel != "chan" || len(loaded.Timers) != 1 {
		t.Fatalf("round trip: %+v, %v", loaded, err)
	}
	old := "[twitch]\nusername = 'bot'\nchannel = 'chan'\n[auth]\nclient_id = 'cid'\nscopes = []\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatalf("a config with removed keys should still load: %v", err)
	}
}

// TestCommandPrefixValidation accepts a typeable prefix and rejects ones
// viewers can't use.
func TestCommandPrefixValidation(t *testing.T) {
	for _, p := range []string{"!", "?", "~~", "  !  "} {
		c := baseValid()
		c.Commands.Prefix = p
		c.Normalize()
		if err := c.Validate(); err != nil {
			t.Errorf("prefix %q rejected: %v", p, err)
		}
	}
	for _, p := range []string{"/", ".", "! x", "!\u200b", "!\x01", "toolong"} {
		c := baseValid()
		c.Commands.Prefix = p
		c.Normalize()
		if err := c.Validate(); err == nil {
			t.Errorf("prefix %q accepted", p)
		}
	}
}

// TestTimerMessagesCleaned strips control characters and rejects a message
// Twitch would run as a command.
func TestTimerMessagesCleaned(t *testing.T) {
	c := baseValid()
	c.Timers = []TimerConfig{{Name: "t", IntervalSeconds: 60, Message: " follow!\r\n/ban x "}}
	c.Normalize()
	if got := c.Timers[0].Message; got != "follow!  /ban x" {
		t.Fatalf("timer message = %q", got)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid timer rejected: %v", err)
	}

	c.Timers = []TimerConfig{{Name: "t", IntervalSeconds: 60, Message: "\u200b/ban x"}}
	c.Normalize()
	if err := c.Validate(); err == nil {
		t.Fatal("timer starting with a hidden '/' accepted")
	}
}

// TestCustomResponseHiddenSigil rejects a '/' behind invisible characters.
func TestCustomResponseHiddenSigil(t *testing.T) {
	c := baseValid()
	c.Commands.Custom = []CustomCommand{{Name: "x", Response: "\u00a0\u200b/ban someone"}}
	c.Normalize()
	if err := c.Validate(); err == nil {
		t.Fatal("custom response with a hidden '/' accepted")
	}
}

// TestExampleConfigIsCurrent: the example config loads as written (bar the
// Client ID it leaves blank), uses no setting this version doesn't read, and
// spells out the defaults.
func TestExampleConfigIsCurrent(t *testing.T) {
	example, err := os.ReadFile(filepath.Join("..", "..", "config.example.toml"))
	if err != nil {
		t.Fatal(err)
	}
	filled := strings.Replace(string(example), `client_id = ""`, `client_id = "abc123"`, 1)
	if filled == string(example) {
		t.Fatal(`the example no longer has client_id = "" to fill in`)
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(filled), 0o600); err != nil {
		t.Fatal(err)
	}

	core, logs := observer.New(zap.WarnLevel)
	defer zap.ReplaceGlobals(zap.New(core))()
	got, err := Load(path)
	if err != nil {
		t.Fatalf("the example config does not load: %v", err)
	}
	for _, entry := range logs.All() {
		t.Errorf("the example config uses a setting that isn't read: %v", entry.ContextMap()["settings"])
	}

	want := baseValid()
	want.Twitch.Channel, want.Auth.ClientID = "mychannel", "abc123"
	want.Normalize()
	// Compared as printed: an empty list in the file and an unset one are the
	// same setting.
	if g, w := fmt.Sprintf("%+v", got), fmt.Sprintf("%+v", want); g != w {
		t.Errorf("the example config differs from the defaults:\n got  %s\n want %s", g, w)
	}
}
