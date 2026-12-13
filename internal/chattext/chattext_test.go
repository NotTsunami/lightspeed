package chattext

import "testing"

// TestOutboundLine: what the bot sends has no control or bidi characters, and
// a leading '/' or '.', even behind whitespace or zero-width characters, is
// defused.
func TestOutboundLine(t *testing.T) {
	cases := []struct{ in, want string }{
		{"hello", "hello"},
		{"/ban someone", " /ban someone"},
		{"  .timeout x", " .timeout x"},
		{"\u3000/ban x", " /ban x"},
		{"\u200b/ban x", " /ban x"},
		{"\ufeff.mod x", " .mod x"},
		{"a\u2028b\u0085c", "a b c"},
		{"x\u202egnp.exe", "xgnp.exe"},
		{"bell\x07\u009b", "bell"},
		{"ok 1/2 or .5", "ok 1/2 or .5"},
	}
	for _, c := range cases {
		if got := Defuse(StripControl(c.in)); got != c.want {
			t.Errorf("Defuse(StripControl(%q)) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestStartsWithCommandSigil(t *testing.T) {
	for in, want := range map[string]bool{
		"/ban x":           true,
		".timeout x":       true,
		"  /me waves":      true,
		"\u200b\ufeff/ban": true,
		"\u00a0.mod x":     true,
		"hello /ban":       false,
		"1.5 points":       false,
		"":                 false,
		"!ping":            false,
	} {
		if got := StartsWithCommandSigil(in); got != want {
			t.Errorf("StartsWithCommandSigil(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestIsBidiControl(t *testing.T) {
	for r, want := range map[rune]bool{
		'\u202a': true, '\u202e': true, '\u2066': true, '\u2069': true,
		'\u200e': false, '\u200f': false, 'a': false, ' ': false,
	} {
		if got := IsBidiControl(r); got != want {
			t.Errorf("IsBidiControl(%U) = %v, want %v", r, got, want)
		}
	}
}
