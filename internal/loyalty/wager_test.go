package loyalty

import (
	"math"
	"testing"
)

func TestParseWager(t *testing.T) {
	const balance = 1000
	tests := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"500", 500, false},
		{"all", 1000, false},
		{"max", 1000, false},
		{"50%", 500, false},
		{"100%", 1000, false},
		{"150%", 1000, false}, // clamped to balance
		{"1k", 1000, false},
		{"2k", 2000, false}, // affordability is enforced elsewhere
		{"10k", 10000, false},
		{"4.5m", 4_500_000, false},
		{"2.22k", 2220, false},
		{"0.5k", 500, false},
		{"1.5m", 1_500_000, false},
		{"0.0001k", 0, true}, // truncates to 0 → non-positive
		{"0", 0, true},
		{"-5", 0, true},
		{"abc", 0, true},
		{"", 0, true},
	}
	for _, tc := range tests {
		got, err := ParseWager(tc.in, balance)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseWager(%q): expected error, got %d", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseWager(%q): unexpected error %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseWager(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestParseAmount(t *testing.T) {
	tests := []struct {
		in      string
		want    int64
		wantErr bool
	}{
		{"500", 500, false},
		{"6.7m", 6_700_000, false}, // the !addpoints all 6.7m case
		{"10k", 10_000, false},
		{"2.22k", 2220, false},
		{"-5", -5, false}, // deductions allowed
		{"-2.5k", -2500, false},
		{"all", 0, true}, // no balance reference for mod grants
		{"50%", 0, true}, // percentages need a balance
		{"0", 0, true},
		{"abc", 0, true},
		{"", 0, true},
	}
	for _, tc := range tests {
		got, err := ParseAmount(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseAmount(%q): expected error, got %d", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseAmount(%q): unexpected error %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseAmount(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestPlayDeterministicBounds(t *testing.T) {
	// Always-win and always-lose chances exercise both branches.
	win := Play(100, 1.0, 2.0)
	if !win.Won || win.Payout != 200 || win.Delta != 100 {
		t.Errorf("forced win wrong: %+v", win)
	}
	loss := Play(100, 0.0, 2.0)
	if loss.Won || loss.Delta != -100 {
		t.Errorf("forced loss wrong: %+v", loss)
	}
}

func TestParseRejectsOutOfRange(t *testing.T) {
	for _, in := range []string{"1e30", "-1e30", "9999999999999999999", "1e16m", "nan", "inf", "-inf"} {
		if _, err := ParseAmount(in); err == nil {
			t.Errorf("ParseAmount(%q) accepted an out-of-range value", in)
		}
		if _, err := ParseWager(in, 100); err == nil {
			t.Errorf("ParseWager(%q) accepted an out-of-range value", in)
		}
	}
	if v, err := ParseAmount("-2.5k"); err != nil || v != -2500 {
		t.Fatalf("ParseAmount(-2.5k) = %d, %v", v, err)
	}
}

// TestFlipIsFairCoin checks that Flip produces both outcomes and stays roughly
// balanced over many tosses. It is a loose bound, not a statistical test.
func TestFlipIsFairCoin(t *testing.T) {
	const n = 100_000
	heads := 0
	for range n {
		if Flip() {
			heads++
		}
	}
	if heads == 0 || heads == n {
		t.Fatalf("Flip never varied: heads=%d of %d", heads, n)
	}
	// Expect ~50%. Allow a generous ±5% margin to keep the test non-flaky.
	if heads < n*45/100 || heads > n*55/100 {
		t.Fatalf("Flip looks biased: heads=%d of %d (%.1f%%)", heads, n, 100*float64(heads)/n)
	}
}

func TestParseRate(t *testing.T) {
	for in, want := range map[string]float64{
		"0":      0,
		"0.0":    0,
		"0.45":   0.45,
		".5":     0.5,
		"1":      1,
		"1.0":    1,
		"1.":     1,
		"0%":     0,
		"45%":    0.45,
		"12.5%":  0.125,
		"100%":   1,
		"100.0%": 1,
		"0.5%":   0.005,
		" 45 % ": 0.45,
		"45 %":   0.45,
		"050%":   0.5,
		"0.333":  0.333,
		"33.33%": 0.3333,
	} {
		got, err := ParseRate(in)
		if err != nil || math.Abs(got-want) > 1e-12 {
			t.Errorf("ParseRate(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", " ", "%", ".", ".%", "abc",
		"1.01", "2", "45", "100", // above 1 without a percent sign: not guessed
		"100.1%", "150%", "1000%",
		"-0.5", "-5%", "+0.5", "+5%",
		"0,5", "45,5%", "1e-1", "5e1%", "0x1p-1", "1_0%",
		"nan", "NaN", "inf", "Inf%", "infinity",
		"45%%", "%45", "4 5%", "0.4.5", "50percent", "half",
		"\u0664\u0665%", // digits of another script
	} {
		if got, err := ParseRate(in); err == nil {
			t.Errorf("ParseRate(%q) = %v, want an error", in, got)
		}
	}
}
