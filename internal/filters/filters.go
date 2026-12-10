// Package filters is the chat moderation pipeline: blocked words, regex
// patterns, and presets, with normalization that defeats leetspeak, zero-width
// characters, and stretched letters.
package filters

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/NotTsunami/lightspeed/internal/config"
)

// Action is the moderation response for a matched message.
type Action string

const (
	ActionNone    Action = "none"
	ActionWarn    Action = "warn"
	ActionDelete  Action = "delete"
	ActionTimeout Action = "timeout"
)

// Result is the verdict on a message.
type Result struct {
	Blocked        bool
	Action         Action
	Reason         string
	TimeoutSeconds int
}

// wordSet is a group of normalized words sharing one reason.
type wordSet struct {
	words   []string // matched within each word of the message
	phrases []string // matched against the whole message
	reason  string
}

// heuristic judges the raw message; it backs the non-word presets.
type heuristic func(raw string) (blocked bool, reason string)

// Engine evaluates messages against the configured rules.
type Engine struct {
	enabled        bool
	action         Action
	timeoutSeconds int
	wordSets       []wordSet
	patterns       []*regexp.Regexp
	heuristics     []heuristic
}

// New builds an Engine from config.
func New(cfg config.FiltersConfig) *Engine {
	e := &Engine{
		enabled:        cfg.Enabled,
		action:         Action(cfg.ProfanityAction),
		timeoutSeconds: cfg.TimeoutSeconds,
	}
	var user wordSet
	for _, w := range cfg.BlockedWords {
		w = strings.TrimSpace(strings.ToLower(w))
		n := normalize(w)
		switch {
		case n == "":
		case strings.ContainsAny(w, " 	"):
			user.phrases = append(user.phrases, n)
		default:
			user.words = append(user.words, n)
		}
	}
	if len(user.words)+len(user.phrases) > 0 {
		user.reason = "blocked word"
		e.wordSets = append(e.wordSets, user)
	}
	// Validation rejects bad patterns; skipping only matters in tests.
	for _, p := range cfg.BlockedPatterns {
		if re, err := regexp.Compile(p); err == nil {
			e.patterns = append(e.patterns, re)
		}
	}
	for _, name := range cfg.Presets {
		if apply := presetBuilders[name]; apply != nil {
			apply(e)
		}
	}
	return e
}

// Check evaluates a chat message.
func (e *Engine) Check(message string) Result {
	// Nothing configured: skip normalizing.
	if !e.enabled || (len(e.wordSets) == 0 && len(e.patterns) == 0 && len(e.heuristics) == 0) {
		return Result{}
	}

	// Patterns see the raw message; use (?i) for case-insensitivity.
	for _, re := range e.patterns {
		if re.MatchString(message) {
			return e.block("matched pattern " + re.String())
		}
	}

	for _, h := range e.heuristics {
		if blocked, reason := h(message); blocked {
			return e.block(reason)
		}
	}

	if len(e.wordSets) > 0 {
		targets := matchTargets(message)
		var whole string // normalized message, computed only for phrases
		for _, ws := range e.wordSets {
			for _, w := range ws.words {
				for _, t := range targets {
					if strings.Contains(t, w) {
						return e.block(ws.reason)
					}
				}
			}
			if len(ws.phrases) > 0 && whole == "" {
				whole = normalize(message)
			}
			for _, p := range ws.phrases {
				if strings.Contains(whole, p) {
					return e.block(ws.reason)
				}
			}
		}
	}
	return Result{}
}

// matchTargets splits a message into normalized words, matched one at a time
// so neighbors aren't glued into false hits ("this hit"). Runs of single letters
// are joined, catching "f u c k".
func matchTargets(message string) []string {
	fields := strings.Fields(message)
	out := make([]string, 0, len(fields))
	var run strings.Builder
	flush := func() {
		if run.Len() > 0 {
			out = append(out, normalize(run.String()))
			run.Reset()
		}
	}
	for _, f := range fields {
		n := normalize(f)
		switch utf8.RuneCountInString(n) {
		case 0:
			// Punctuation is transparent, so "f . u . c . k" still joins.
		case 1:
			run.WriteString(n)
		default:
			flush()
			out = append(out, n)
		}
	}
	flush()
	return out
}

func (e *Engine) block(reason string) Result {
	return Result{
		Blocked:        true,
		Action:         e.action,
		Reason:         reason,
		TimeoutSeconds: e.timeoutSeconds,
	}
}

// leet maps common substitutions back to letters.
func leet(r rune) rune {
	switch r {
	case '0':
		return 'o'
	case '1', '!':
		return 'i'
	case '3':
		return 'e'
	case '4', '@':
		return 'a'
	case '5', '$':
		return 's'
	case '7':
		return 't'
	case '8':
		return 'b'
	}
	return r
}

// isZeroWidth reports invisible characters used to split words.
func isZeroWidth(r rune) bool {
	switch r {
	case '\u200B', '\u200C', '\u200D', '\u2060', '\uFEFF':
		return true
	}
	return false
}

// normalize lowercases, drops zero-width characters, undoes leetspeak,
// collapses repeats ("baaad" -> "bad"), and keeps only ASCII letters and digits
// ("b.a.d" -> "bad"), in one pass.
func normalize(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prev := rune(-1)
	for _, r := range s {
		if isZeroWidth(r) {
			continue
		}
		r = leet(unicode.ToLower(r))
		if r == prev {
			continue
		}
		prev = r
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
