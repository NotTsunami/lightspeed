package filters

import (
	"testing"

	"github.com/NotTsunami/lightspeed/internal/config"
)

func newTestEngine(words []string, patterns []string) *Engine {
	return New(config.FiltersConfig{
		Enabled:         true,
		ProfanityAction: "delete",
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
		"b4dw0rd",    // leetspeak
		"baaaadword", // repeats
		"b​adword",   // zero-width space
	}
	for _, msg := range blocked {
		if !e.Check(msg).Blocked {
			t.Errorf("expected %q to be blocked", msg)
		}
	}

	allowed := []string{"hello world", "that was bad", "a word"}
	for _, msg := range allowed {
		if e.Check(msg).Blocked {
			t.Errorf("expected %q to be allowed", msg)
		}
	}
}

func TestEnginePattern(t *testing.T) {
	e := newTestEngine(nil, []string{`(?i)\bscam\b`})
	if !e.Check("this is a SCAM link").Blocked {
		t.Error("expected pattern to block")
	}
	if e.Check("scamper around").Blocked {
		t.Error("word-boundary pattern should not match 'scamper'")
	}
}

func TestDisabledEngine(t *testing.T) {
	e := New(config.FiltersConfig{Enabled: false, ProfanityAction: "delete", BlockedWords: []string{"x"}})
	if e.Check("x").Blocked {
		t.Error("disabled engine must not block")
	}
}
