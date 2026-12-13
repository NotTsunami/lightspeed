package filters

import (
	"testing"

	"github.com/NotTsunami/lightspeed/internal/config"
)

// check runs a message with no emotes through the engine.
func (e *Engine) check(text string) Result {
	return e.Check(Message{Text: text, Prose: text})
}

func newTestEngine(words []string, patterns []string) *Engine {
	return New(config.FiltersConfig{
		Enabled:         true,
		Action:          "delete",
		TimeoutSeconds:  600,
		BlockedWords:    words,
		BlockedPatterns: patterns,
	})
}

func TestEngineEvasion(t *testing.T) {
	e := newTestEngine([]string{"badword"}, nil)

	blocked := []string{
		"badword",
		"BadWord",
		"b a d w o r d",
		"b.a.d.w.o.r.d",
		"b4dw0rd",       // leetspeak
		"baaaadword",    // repeats
		"b\u200badword", // zero-width space
	}
	for _, msg := range blocked {
		if !e.check(msg).Blocked {
			t.Errorf("expected %q to be blocked", msg)
		}
	}

	allowed := []string{"hello world", "that was bad", "a word"}
	for _, msg := range allowed {
		if e.check(msg).Blocked {
			t.Errorf("expected %q to be allowed", msg)
		}
	}
}

func TestEnginePattern(t *testing.T) {
	e := newTestEngine(nil, []string{`(?i)\bscam\b`})
	if !e.check("this is a SCAM link").Blocked {
		t.Error("expected pattern to block")
	}
	if e.check("scamper around").Blocked {
		t.Error("word-boundary pattern should not match 'scamper'")
	}
}

func TestDisabledEngine(t *testing.T) {
	e := New(config.FiltersConfig{Enabled: false, Action: "delete", BlockedWords: []string{"x"}})
	if e.check("x").Blocked {
		t.Error("disabled engine must not block")
	}
}

// TestBlockedWordsMatchWholeWords: a blocked word must not fire on longer or
// shorter innocent words, the bug that made "ass" block "class" and "was".
func TestBlockedWordsMatchWholeWords(t *testing.T) {
	e := newTestEngine([]string{"ass", "butt", "hell", "god", "1488"}, nil)
	for _, m := range []string{
		"I was in class", "nice pass", "but why", "hello friends, help me",
		"that was good", "that seems reliable", "as if", "I have 455 points", "he'll be back",
	} {
		if e.check(m).Blocked {
			t.Errorf("false positive on %q", m)
		}
	}
	for _, m := range []string{
		"ass", "you ASS!", "a$$", "@$$", "4ss", "a s s", "asssss", "kick his ass, now",
		"butt", "go to hell.", "h3ll", "1488", "oh goood",
	} {
		if !e.check(m).Blocked {
			t.Errorf("expected %q to be blocked", m)
		}
	}
}

// TestBlockedWordWildcards: * opens an end of the word.
func TestBlockedWordWildcards(t *testing.T) {
	e := newTestEngine([]string{"scam*", "*coin", "*spam*", "free *bux"}, nil)
	for _, m := range []string{"scam", "scammer", "SCAMMING!", "dogecoin", "antispammer", "get free robux", "free bux"} {
		if !e.check(m).Blocked {
			t.Errorf("expected %q to be blocked", m)
		}
	}
	for _, m := range []string{"a scan", "coins", "coinage", "the spa", "bux for free", "freedom robux"} {
		if e.check(m).Blocked {
			t.Errorf("false positive on %q", m)
		}
	}
}

// TestUnmatchableEntriesAreDropped: an entry of only punctuation or wildcards
// must not match everything.
func TestUnmatchableEntriesAreDropped(t *testing.T) {
	e := newTestEngine([]string{"*", "***", "!!!", "  ", "ok ***"}, nil)
	for _, m := range []string{"hello", "ok then", "!!!", ""} {
		if e.check(m).Blocked {
			t.Errorf("unmatchable entry blocked %q", m)
		}
	}
}
