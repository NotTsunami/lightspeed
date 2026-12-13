// Package filters is the chat moderation pipeline: blocked words, regex
// patterns, and presets. Words are matched whole, after undoing leetspeak,
// zero-width characters, punctuation, spaced-out letters and stretched letters.
package filters

import (
	"bytes"
	"regexp"
	"strings"
	"unicode"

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
	Blocked bool
	Action  Action
	// Reason and Warning are shown to the chatter: Reason on a timeout, Warning
	// in chat when the action is a warning. Neither says which word or pattern
	// matched, which would teach how to get around it.
	Reason  string
	Warning string
	// Detail is for the log only.
	Detail         string
	TimeoutSeconds int
}

// rule is one kind of blocked message, as the chatter is told about it.
type rule struct {
	reason  string // a timeout's reason
	warning string // what a warning says in chat
}

var (
	ruleWord      = rule{"blocked word", "watch your language."}
	rulePattern   = rule{"blocked phrase", "watch your language."}
	ruleProfanity = rule{"profanity", "watch your language."}
	ruleSymbols   = rule{"symbol spam", "please ease up on the symbols."}
	ruleCaps      = rule{"excessive caps", "please ease up on the caps."}
	ruleRepeats   = rule{"repeated characters", "please don't flood the chat."}
	ruleLinks     = rule{"links are not allowed", "links aren't allowed here."}
)

// wordSet is a group of blocked entries under one rule.
type wordSet struct {
	entries []entry
	rule    rule
}

// entry is one blocked word, or a phrase of consecutive words.
type entry []pattern

// newWordSet parses blocked-word entries. A word matches whole words only;
// a leading or trailing * lets it sit inside a longer word ("bad*" also
// matches "badly", "*bad*" matches "forbade"). Entries with nothing left to
// match are dropped.
func newWordSet(r rule, words []string) wordSet {
	ws := wordSet{rule: r}
	for _, w := range words {
		var e entry
		for _, f := range strings.Fields(w) {
			p, ok := newPattern(f)
			if !ok {
				e = nil
				break
			}
			e = append(e, p)
		}
		if len(e) > 0 {
			ws.entries = append(ws.entries, e)
		}
	}
	return ws
}

// matches reports whether any entry appears in the message's words.
func (ws wordSet) matches(toks []token) bool {
	for _, e := range ws.entries {
		for i := 0; i+len(e) <= len(toks); i++ {
			hit := true
			for k, p := range e {
				if !p.matches(toks[i+k]) {
					hit = false
					break
				}
			}
			if hit {
				return true
			}
		}
	}
	return false
}

// Message is a chat message as the filters see it.
type Message struct {
	Text string
	// Prose is Text without its emotes, cheermotes and mentions. The filters
	// that judge how a message is written (caps, symbols) read it, so a row of
	// emotes isn't shouting.
	Prose string
	// LinksPermitted lets this message past the link filter (!permit). Every
	// other rule still applies.
	LinksPermitted bool
}

// heuristic judges a message by its shape; it backs the non-word presets.
type heuristic struct {
	rule   rule
	blocks func(string) bool
	// prose makes it read Message.Prose instead of the whole text.
	prose bool
}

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
		action:         Action(cfg.Action),
		timeoutSeconds: cfg.TimeoutSeconds,
	}
	if user := newWordSet(ruleWord, cfg.BlockedWords); len(user.entries) > 0 {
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
func (e *Engine) Check(m Message) Result {
	// Nothing configured: skip normalizing.
	if !e.enabled || (len(e.wordSets) == 0 && len(e.patterns) == 0 && len(e.heuristics) == 0) {
		return Result{}
	}

	// Patterns see the raw message; use (?i) for case-insensitivity.
	for _, re := range e.patterns {
		if re.MatchString(m.Text) {
			return e.block(rulePattern, "pattern "+re.String())
		}
	}

	for _, h := range e.heuristics {
		if m.LinksPermitted && h.rule == ruleLinks {
			continue
		}
		text := m.Text
		if h.prose {
			text = m.Prose
		}
		if h.blocks(text) {
			return e.block(h.rule, "")
		}
	}

	if len(e.wordSets) > 0 {
		toks := tokenize(m.Text)
		for _, ws := range e.wordSets {
			if ws.matches(toks) {
				return e.block(ws.rule, "")
			}
		}
	}
	return Result{}
}

func (e *Engine) block(r rule, detail string) Result {
	return Result{
		Blocked:        true,
		Action:         e.action,
		Reason:         r.reason,
		Warning:        r.warning,
		Detail:         detail,
		TimeoutSeconds: e.timeoutSeconds,
	}
}

// token is one word of a message, reduced for matching: lowercase ASCII
// letters and digits with repeats collapsed, and how long each repeat was.
// "Baaad!" is chars "bad", counts 1,3,1.
type token struct {
	chars  []byte
	counts []uint8
}

// stretchRun is how many times a letter must repeat to count as deliberate
// stretching. Three, because doubled letters are ordinary spelling: matching
// them loosely would make "god" block "good".
const stretchRun = 3

// pattern is one blocked word in token form. open marks a * at that end.
type pattern struct {
	token
	openStart, openEnd bool
}

func newPattern(word string) (pattern, bool) {
	var p pattern
	word = strings.ToLower(word)
	p.openStart = strings.HasPrefix(word, "*")
	p.openEnd = strings.HasSuffix(word, "*")
	toks := tokenize(strings.Trim(word, "*"))
	if len(toks) != 1 {
		return pattern{}, false
	}
	p.token = toks[0]
	return p, true
}

// matches reports whether the pattern is the word t, or with an open end, is
// inside it.
func (p pattern) matches(t token) bool {
	n := len(p.chars)
	for from := 0; from+n <= len(t.chars); from++ {
		i := bytes.Index(t.chars[from:], p.chars)
		if i < 0 {
			return false
		}
		from += i
		if (p.openStart || from == 0) && (p.openEnd || from+n == len(t.chars)) && p.repeatsFit(t, from) {
			return true
		}
		if !p.openStart {
			return false
		}
	}
	return false
}

// repeatsFit compares letter repeats where the pattern sits at t.chars[at:].
// A letter must repeat as often as in the pattern, or be stretched past it
// ("fuuuck" for "fuck"). At an open end the neighbor may be the same letter,
// so any longer repeat fits there.
func (p pattern) repeatsFit(t token, at int) bool {
	last := len(p.counts) - 1
	for i, want := range p.counts {
		have := t.counts[at+i]
		edge := (i == 0 && p.openStart) || (i == last && p.openEnd)
		if have != want && !(have > want && (have >= stretchRun || edge)) {
			return false
		}
	}
	return true
}

// tokenize splits a message into words for matching. Runs of single letters
// are joined, catching "f u c k"; a word of nothing but punctuation is
// transparent, so "f . u . c . k" still joins.
func tokenize(message string) []token {
	fields := strings.Fields(message)
	toks := make([]token, 0, len(fields))
	// Every output byte comes from at least one input byte, so these never grow
	// and the tokens can share them.
	chars := make([]byte, 0, len(message))
	counts := make([]uint8, 0, len(message))
	var word, folded []byte

	emit := func() {
		if len(word) == 0 {
			return
		}
		start := len(chars)
		// A plain number is not leetspeak: "455" is not "ass".
		leet := !allDigits(word)
		for _, c := range word {
			if leet {
				c = unleet(c)
			}
			if n := len(chars); n > start && chars[n-1] == c {
				if counts[n-1] < 255 {
					counts[n-1]++
				}
				continue
			}
			chars = append(chars, c)
			counts = append(counts, 1)
		}
		toks = append(toks, token{chars: chars[start:len(chars):len(chars)], counts: counts[start:len(counts):len(counts)]})
		word = word[:0]
	}

	for _, f := range fields {
		folded = fold(folded[:0], f)
		switch len(folded) {
		case 0:
		case 1:
			word = append(word, folded[0]) // extends a run of single letters
		default:
			emit()
			word = append(word, folded...)
			emit()
		}
	}
	emit()
	return toks
}

// fold appends f to dst as lowercase ASCII letters, digits and the leetspeak
// symbols, dropping everything else. An apostrophe inside a word is kept, so
// "he'll" is not "hell". A leading @ of a mention, and exclamation marks and
// quotes at either end, are punctuation rather than leetspeak, and go too.
func fold(dst []byte, f string) []byte {
	start := len(dst)
	for _, r := range f {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '!', r == '@', r == '$', r == '\'':
			dst = append(dst, byte(r))
		case r >= 'A' && r <= 'Z':
			dst = append(dst, byte(r)+('a'-'A'))
		case r == '\u2019': // typographic apostrophe
			dst = append(dst, '\'')
		case r >= 0x80:
			// Non-ASCII letters that lowercase into ASCII ("K", the Kelvin sign).
			if l := unicode.ToLower(r); l >= 'a' && l <= 'z' {
				dst = append(dst, byte(l))
			}
		}
	}
	w := bytes.Trim(dst[start:], "!'")
	if len(w) > 1 && w[0] == '@' && w[1] != '@' && w[1] != '$' {
		w = w[1:]
	}
	return append(dst[:start], w...)
}

func allDigits(w []byte) bool {
	for _, c := range w {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// unleet maps common substitutions back to letters.
func unleet(c byte) byte {
	switch c {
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
	return c
}
