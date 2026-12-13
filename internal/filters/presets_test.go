package filters

import (
	"strings"
	"testing"

	"github.com/NotTsunami/lightspeed/internal/config"
)

func presetEngine(names ...string) *Engine {
	return New(config.FiltersConfig{
		Enabled:        true,
		Action:         "delete",
		TimeoutSeconds: 600,
		Presets:        names,
	})
}

// TestPresetsCoverConfig guards the two declarations from drifting: every preset
// advertised in config must have an implementation here, and vice versa.
func TestPresetsCoverConfig(t *testing.T) {
	for _, p := range config.FilterPresets {
		if presetBuilders[p.Name] == nil {
			t.Errorf("config preset %q has no builder in filters package", p.Name)
		}
	}
	if len(presetBuilders) != len(config.FilterPresets) {
		t.Errorf("builder count %d != config preset count %d", len(presetBuilders), len(config.FilterPresets))
	}
}

func TestProfanityPreset(t *testing.T) {
	e := presetEngine("profanity")
	blocked := []string{"what the fuck", "f u c k you", "sh1t", "you BITCH", "fucking hell", "bullshit!", "motherfucker", "pricks", "assholes"}
	for _, m := range blocked {
		if !e.check(m).Blocked {
			t.Errorf("expected %q to be blocked", m)
		}
	}
	for _, m := range []string{"hello there", "good game everyone", "nice play", "shiitake mushrooms", "a Shiite scholar", "prickly pear"} {
		if e.check(m).Blocked {
			t.Errorf("expected %q to be allowed", m)
		}
	}
	if got := e.check("fuck").Reason; got != "profanity" {
		t.Errorf("reason = %q, want %q", got, "profanity")
	}
}

// TestVerdictSaysWhatButNotHow: the chatter is told which rule they broke, in
// words that fit it, and never the word or pattern that matched.
func TestVerdictSaysWhatButNotHow(t *testing.T) {
	e := New(config.FiltersConfig{
		Enabled: true, Action: "timeout", TimeoutSeconds: 600,
		BlockedWords:    []string{"secretword"},
		BlockedPatterns: []string{`(?i)buy\s+followers`},
		Presets:         []string{"profanity", "ascii_spam", "caps_spam", "repeated_chars", "link_spam"},
	})
	for msg, want := range map[string]rule{
		"secretword":                    ruleWord,
		"Buy  Followers today":          rulePattern,
		"what the fuck":                 ruleProfanity,
		"<><><><><><><>":                ruleSymbols,
		"STOP SHOUTING AT EVERYONE":     ruleCaps,
		"zzzzzzzzzzzzzzzzzzzzzzzzzzzzz": ruleRepeats,
		"go to example.com now":         ruleLinks,
	} {
		res := e.check(msg)
		if !res.Blocked || res.Reason != want.reason || res.Warning != want.warning {
			t.Errorf("%q: blocked %v, reason %q, warning %q; want %+v", msg, res.Blocked, res.Reason, res.Warning, want)
		}
		for _, shown := range []string{res.Reason, res.Warning} {
			if strings.Contains(shown, "secretword") || strings.Contains(shown, "followers") {
				t.Errorf("%q: the chatter is shown what matched: %q", msg, shown)
			}
		}
	}
	// The log still gets the pattern.
	if d := e.check("buy followers").Detail; !strings.Contains(d, "followers") {
		t.Errorf("detail = %q, want the pattern for the log", d)
	}
}

func TestAsciiSpamPreset(t *testing.T) {
	e := presetEngine("ascii_spam")
	if !e.check("¯\\_(ツ)_/¯ !!!@@@###$$$").Blocked {
		t.Error("expected symbol wall to be blocked")
	}
	if !e.check("<><><><><><><>").Blocked {
		t.Error("expected ascii art to be blocked")
	}
	// Art drawn with non-ASCII characters, and with no run long enough for
	// repeated_chars.
	art := []string{
		"▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▀▌ ───▄▄ █▌█──▄▄▄───────────── ███████▌█─█░░░▀▄─────────── ███████▌█─▀▄░░░▄▀▀▄────────",
		"███▌█─█░░░▀▄─── ███▌█─▀▄░░░▄▀▀▄",
		"⣿⣿⡇⠀⢸⣿⡇ ⣿⣿⡇⠀⢸⣿⡇ ⠉⠉⠁⠀⠈⠉⠁",
		"╔═══╗ ║ ■ ║ ╚═══╝",
	}
	for _, m := range art {
		if !e.check(m).Blocked {
			t.Errorf("expected %q to be blocked", m)
		}
	}
	allowed := []string{
		":)", "hello, world!", "gg wp everyone (nice)",
		"look at this thing ▀▄▀▄",
		"🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉",
		"это просто сообщение",
	}
	for _, m := range allowed {
		if e.check(m).Blocked {
			t.Errorf("expected %q to be allowed", m)
		}
	}
}

func TestCapsSpamPreset(t *testing.T) {
	e := presetEngine("caps_spam")
	if !e.check("STOP YELLING AT ME").Blocked {
		t.Error("expected all-caps to be blocked")
	}
	for _, m := range []string{"GG", "LOL that was great", "Hello There Friend", "LUL LUL LUL LUL", "KEKW KEKW KEKW", "OMEGALUL OMEGALUL OMEGALUL"} {
		if e.check(m).Blocked {
			t.Errorf("expected %q to be allowed", m)
		}
	}
}

// TestEmotesAreNotShouting: Twitch's emotes, cheermotes and mentions are left
// out of what the caps and symbol filters judge, so a line of capital-letter
// emotes or a wall of emoticon emotes passes while real shouting doesn't.
func TestEmotesAreNotShouting(t *testing.T) {
	e := presetEngine("caps_spam", "ascii_spam")
	for _, m := range []Message{
		{Text: "LUL NotLikeThis SMOrc BOP TPFufun", Prose: "    "},
		{Text: "gg @XX_KILLER_XX Cheer100 LUL", Prose: "gg   "},
		{Text: ":) :( :D ;) :P :O", Prose: "     "}, // emoticons are emotes too
	} {
		if res := e.Check(m); res.Blocked {
			t.Errorf("%q blocked for %s", m.Text, res.Reason)
		}
	}
	shouting := Message{Text: "LUL WHY IS EVERYONE SO QUIET TODAY", Prose: " WHY IS EVERYONE SO QUIET TODAY"}
	if !e.Check(shouting).Blocked {
		t.Errorf("%q should still be blocked: the prose is all caps", shouting.Text)
	}
	// The other filters read the whole message, emotes included.
	link := New(config.FiltersConfig{Enabled: true, Action: "delete", Presets: []string{"link_spam"}, BlockedWords: []string{"kappa"}})
	if !link.Check(Message{Text: "Kappa", Prose: ""}).Blocked {
		t.Error("a blocked word that is also an emote should still be blocked")
	}
}

func TestRepeatedCharsPreset(t *testing.T) {
	e := presetEngine("repeated_chars")
	if !e.check("n" + strings.Repeat("o", maxCharRun) + " way").Blocked {
		t.Error("expected long letter run to be blocked")
	}
	if !e.check(strings.Repeat("!", maxCharRun)).Blocked {
		t.Error("expected long symbol run to be blocked")
	}
	if !e.check(strings.Repeat("▀", maxCharRun)).Blocked {
		t.Error("expected long non-ASCII run to be blocked")
	}
	for _, m := range []string{"noooo way", "hello", "aaa", "n" + strings.Repeat("o", maxCharRun-1) + " way"} {
		if e.check(m).Blocked {
			t.Errorf("expected %q to be allowed", m)
		}
	}
}

func TestLinkSpamPreset(t *testing.T) {
	e := presetEngine("link_spam")
	blocked := []string{"check https://evil.example/x", "visit www.scam.tv now", "go to free-robux.xyz", "x.com", "sub.domain.co", "discord.gg/abc", "Twitch.TV/someone",
		// Endings past the old fixed list, and country codes under a second level.
		"cheap-viewers.ru", "free.skins.shop", "get-followers.top", "WIN.CLICK", "bit.example.cc/x", "promo.co.uk", "gift.de?ref=1"}
	for _, m := range blocked {
		if !e.check(m).Blocked {
			t.Errorf("expected %q to be blocked", m)
		}
	}
	for _, m := range []string{"hello world", "i went to the store", "ggwp", "lol...gg", "wait..me too", "that was close...live and learn", "v2.0.dev build", "...gg",
		// Not a top-level domain, or not a host at all.
		"open config.toml", "lightspeed.exe crashed", "e.g. this", "i.e. that", "3.14", "U.S.A", "example.notatld", "bye.x"} {
		if e.check(m).Blocked {
			t.Errorf("expected %q to be allowed", m)
		}
	}
}

// Presets must do nothing when the engine as a whole is disabled.
func TestPresetsDisabledEngine(t *testing.T) {
	e := New(config.FiltersConfig{Enabled: false, Action: "delete", Presets: []string{"profanity", "link_spam"}})
	if e.check("fuck this https://x.com").Blocked {
		t.Error("disabled engine must not block")
	}
}

func TestProfanityNoCrossWordFalsePositives(t *testing.T) {
	e := New(config.FiltersConfig{Enabled: true, Action: "delete", Presets: []string{"profanity"}})
	for _, m := range []string{"this hit hard", "I was hit by lag", "bash it", "class hole", "up rick", "this lutefisk"} {
		if e.check(m).Blocked {
			t.Errorf("false positive on %q", m)
		}
	}
	for _, m := range []string{"f.u.c.k", "f . u . c . k", "s h i i i t", "FUUUCK"} {
		if !e.check(m).Blocked {
			t.Errorf("evasion %q not caught", m)
		}
	}
}

func TestBlockedPhraseSpansWords(t *testing.T) {
	e := New(config.FiltersConfig{Enabled: true, Action: "delete", BlockedWords: []string{"free robux"}})
	if !e.check("get FREE   robux now").Blocked {
		t.Error("multi-word blocked phrase not matched")
	}
	if e.check("robux are not free").Blocked {
		t.Error("phrase matched out of order")
	}
}

func BenchmarkCheckProfanity(b *testing.B) {
	e := New(config.FiltersConfig{Enabled: true, Action: "delete", Presets: []string{"profanity", "caps_spam", "link_spam"}})
	for b.Loop() {
		e.check("that was a really good play, gg everyone! see you next stream")
	}
}
