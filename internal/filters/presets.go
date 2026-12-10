package filters

import "regexp"

// presetBuilders wires each preset into an Engine. Keys must match
// config.FilterPresets; presets_test.go checks.
var presetBuilders = map[string]func(*Engine){
	"profanity": func(e *Engine) {
		e.wordSets = append(e.wordSets, wordSet{words: profanityWords, reason: "profanity"})
	},
	"ascii_spam":     func(e *Engine) { e.heuristics = append(e.heuristics, asciiSpam) },
	"caps_spam":      func(e *Engine) { e.heuristics = append(e.heuristics, capsSpam) },
	"repeated_chars": func(e *Engine) { e.heuristics = append(e.heuristics, repeatedChars) },
	"link_spam":      func(e *Engine) { e.heuristics = append(e.heuristics, linkSpam) },
}

// profanityWords is the profanity preset, pre-normalized. Matching is by
// substring, so short or embeddable words are left out to limit false
// positives.
var profanityWords = func() []string {
	raw := []string{
		"fuck", "motherfucker", "shit", "bullshit", "bitch", "bastard",
		"asshole", "dumbass", "jackass", "dickhead", "prick", "douchebag",
		"wanker", "bollocks", "whore", "slut",
	}
	out := make([]string, len(raw))
	for i, w := range raw {
		out[i] = normalize(w)
	}
	return out
}()

func isAlnum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

// asciiSpamMinChars exempts short reactions like ":)".
const asciiSpamMinChars = 8

// asciiSpam blocks messages that are at least 60% ASCII symbols (ASCII art,
// emoticon walls).
func asciiSpam(raw string) (bool, string) {
	var symbols, considered int
	for _, r := range raw {
		if r == ' ' {
			continue
		}
		considered++
		if r >= '!' && r <= '~' && !isAlnum(r) {
			symbols++
		}
	}
	if considered >= asciiSpamMinChars && symbols*10 >= considered*6 {
		return true, "ascii/symbol spam"
	}
	return false, ""
}

// capsSpamMinLetters exempts short exclamations like "LOL".
const capsSpamMinLetters = 10

// capsSpam blocks messages whose letters are at least 70% uppercase.
func capsSpam(raw string) (bool, string) {
	var letters, upper int
	for _, r := range raw {
		switch {
		case r >= 'a' && r <= 'z':
			letters++
		case r >= 'A' && r <= 'Z':
			letters++
			upper++
		}
	}
	if letters >= capsSpamMinLetters && upper*10 >= letters*7 {
		return true, "excessive caps"
	}
	return false, ""
}

// maxCharRun is the run of one character that counts as a flood.
const maxCharRun = 10

// repeatedChars blocks a run of maxCharRun identical characters. It reads the
// raw message, before normalize collapses runs.
func repeatedChars(raw string) (bool, string) {
	var run int
	var prev rune
	for i, r := range raw {
		if i > 0 && r == prev {
			run++
			if run >= maxCharRun {
				return true, "repeated characters"
			}
		} else {
			run = 1
			prev = r
		}
	}
	return false, ""
}

// urlPattern matches http(s)/www URLs and bare hosts with a common TLD. It is
// deliberately broad.
var urlPattern = regexp.MustCompile(`(?i)(https?://|www\.)\S+|\b[a-z0-9.-]+\.(com|net|org|io|gg|tv|co|me|ly|xyz|info|live|stream|dev|app|link)\b`)

func linkSpam(raw string) (bool, string) {
	if urlPattern.MatchString(raw) {
		return true, "links not allowed"
	}
	return false, ""
}
