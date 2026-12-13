package filters

import (
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// presetBuilders wires each preset into an Engine. Keys must match
// config.FilterPresets; presets_test.go checks.
var presetBuilders = map[string]func(*Engine){
	"profanity": func(e *Engine) {
		e.wordSets = append(e.wordSets, newWordSet(ruleProfanity, profanityWords))
	},
	"ascii_spam": func(e *Engine) {
		e.heuristics = append(e.heuristics, heuristic{rule: ruleSymbols, blocks: asciiSpam, prose: true})
	},
	"caps_spam": func(e *Engine) {
		e.heuristics = append(e.heuristics, heuristic{rule: ruleCaps, blocks: capsSpam, prose: true})
	},
	"repeated_chars": func(e *Engine) {
		e.heuristics = append(e.heuristics, heuristic{rule: ruleRepeats, blocks: repeatedChars})
	},
	"link_spam": func(e *Engine) {
		e.heuristics = append(e.heuristics, heuristic{rule: ruleLinks, blocks: linkSpam})
	},
}

// profanityWords is the profanity preset. Most entries are open at both ends
// to catch "fucking" and "bullshit"; a word that sits inside innocent ones
// ("prickly") is listed whole instead.
var profanityWords = []string{
	"*fuck*", "*shit*", "*bitch*", "*bastard*", "*asshole*", "*dumbass*",
	"*jackass*", "*dickhead*", "prick", "pricks", "*douchebag*", "*wanker*",
	"*bollocks*", "*whore*", "*slut*",
}

func isAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// asciiSpamMinChars exempts short reactions like ":)".
const asciiSpamMinChars = 8

// isArtSymbol reports whether r is a character text art is drawn with: ASCII
// punctuation, box drawing, block elements, geometric shapes (U+2500-25FF) or
// Braille (U+2800-28FF). Emoji and letters of other scripts are not.
func isArtSymbol(r rune) bool {
	switch {
	case r >= '!' && r <= '~':
		return !isAlnum(r)
	case r >= 0x2500 && r <= 0x25FF, r >= 0x2800 && r <= 0x28FF:
		return true
	}
	return false
}

// asciiSpam blocks messages that are at least 60% art symbols (ASCII art,
// block and Braille art, emoticon walls).
func asciiSpam(raw string) bool {
	var symbols, considered int
	for _, r := range raw {
		if r == ' ' {
			continue
		}
		considered++
		if isArtSymbol(r) {
			symbols++
		}
	}
	return considered >= asciiSpamMinChars && symbols*10 >= considered*6
}

// capsSpamMinLetters exempts short exclamations like "LOL".
const capsSpamMinLetters = 10

// capsSpam blocks messages whose letters are at least 70% uppercase. It reads
// the prose, which leaves out Twitch's own emotes. Third-party emotes (7TV,
// BTTV, FFZ) are plain text to Twitch, so a repeated word counts once: a row
// of one of them ("KEKW KEKW KEKW KEKW") is not shouting.
func capsSpam(raw string) bool {
	var letters, upper int
	words := strings.Fields(raw)
	for i, w := range words {
		if slices.Contains(words[:i], w) {
			continue
		}
		for _, r := range w {
			switch {
			case r >= 'a' && r <= 'z':
				letters++
			case r >= 'A' && r <= 'Z':
				letters++
				upper++
			}
		}
	}
	return letters >= capsSpamMinLetters && upper*10 >= letters*7
}

// maxCharRun is the run of one character that counts as a flood.
const maxCharRun = 20

// repeatedChars blocks a run of maxCharRun identical characters.
func repeatedChars(raw string) bool {
	var run int
	var prev rune
	for i, r := range raw {
		if i > 0 && r == prev {
			run++
			if run >= maxCharRun {
				return true
			}
		} else {
			run = 1
			prev = r
		}
	}
	return false
}

// schemeURL matches links written with http(s):// or www.
var schemeURL = regexp.MustCompile(`(?i)(?:https?://|www\.)\S`)

// bareHost matches what could be a bare host name: a label holding a letter,
// directly before a dot and a final label of letters (group 1). Whether that
// final label is a real top-level domain is checked separately. Requiring the
// letter right before the dot keeps "lol...gg" and "v2.0.dev" from matching.
var bareHost = regexp.MustCompile(`(?i)\b(?:[a-z0-9-]+\.)*[a-z0-9-]*[a-z][a-z0-9-]*\.([a-z]{2,63})\b`)

// linkSpam blocks messages with a link: one written with a scheme or www, or
// a bare host whose top-level domain is on the Public Suffix List's ICANN
// section, so "example.ru" counts as well as "example.com", and "file.txt"
// does not.
func linkSpam(raw string) bool {
	// Every link has a dot; most messages don't, and skip the regexps.
	if !strings.Contains(raw, ".") && !strings.Contains(raw, "://") {
		return false
	}
	if schemeURL.MatchString(raw) {
		return true
	}
	for _, m := range bareHost.FindAllStringSubmatch(raw, -1) {
		if isTLD(strings.ToLower(m[1])) {
			return true
		}
	}
	return false
}

// isTLD reports whether label is a top-level domain ICANN has delegated. A
// label the list doesn't know falls to its default rule, which isn't ICANN's.
func isTLD(label string) bool {
	_, icann := publicsuffix.PublicSuffix("x." + label)
	return icann
}
