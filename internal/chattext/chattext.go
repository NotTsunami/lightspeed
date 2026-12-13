// Package chattext cleans text on its way into Twitch chat, whether it comes
// from the config file, from a moderator's command, or from Twitch itself (a
// display name, a stream title).
package chattext

import (
	"strings"
	"unicode"
)

// StripControl turns line breaks (including Unicode's NEL and line and
// paragraph separators) and tabs into spaces, and drops other control
// characters and bidi overrides, which could reorder how a line reads.
func StripControl(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r == '\u0085' || r == '\u2028' || r == '\u2029':
			return ' '
		case unicode.IsControl(r), IsBidiControl(r):
			return -1
		default:
			return r
		}
	}, s)
}

// IsBidiControl reports whether r is a bidi embedding, override or isolate.
// The plain direction marks (U+200E, U+200F) are left alone.
func IsBidiControl(r rune) bool {
	return r >= '\u202a' && r <= '\u202e' || r >= '\u2066' && r <= '\u2069'
}

// TrimInvisibleLeft drops leading whitespace and invisible format characters
// (zero-width spaces, BOMs), which can hide what a line starts with.
func TrimInvisibleLeft(s string) string {
	return strings.TrimLeftFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
	})
}

// StartsWithCommandSigil reports whether Twitch would run s as a chat command
// ("/ban", ".timeout").
func StartsWithCommandSigil(s string) bool {
	s = TrimInvisibleLeft(s)
	return strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".")
}

// Defuse is the last check on a line the bot is about to send: a line Twitch
// would run as a chat command gets a leading space, which makes it plain text.
func Defuse(line string) string {
	if StartsWithCommandSigil(line) {
		return " " + TrimInvisibleLeft(line)
	}
	return line
}
