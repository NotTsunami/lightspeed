// Wager parsing and resolution, shared by the games and point commands.

package loyalty

import (
	"errors"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
)

// Errors returned by ParseWager.
var (
	ErrEmpty       = errors.New("no amount given")
	ErrInvalid     = errors.New("invalid amount")
	ErrNonPositive = errors.New("amount must be positive")
)

// ParseWager reads an amount against a balance: "500", "50%", "all", or a
// k/m suffix with optional decimals ("4.5m", "2.22k").
func ParseWager(input string, balance int64) (int64, error) {
	s := strings.TrimSpace(strings.ToLower(input))
	if s == "" {
		return 0, ErrEmpty
	}

	switch s {
	case "all", "allin", "all-in", "max":
		return balance, nil
	}

	if rest, ok := strings.CutSuffix(s, "%"); ok {
		pct, err := strconv.ParseFloat(rest, 64)
		if err != nil {
			return 0, ErrInvalid
		}
		if pct <= 0 {
			return 0, ErrNonPositive
		}
		if pct > 100 {
			pct = 100
		}
		amount := int64(float64(balance) * pct / 100.0)
		return amount, nil
	}

	amount, err := parseScaled(s)
	if err != nil {
		return 0, err
	}
	if amount <= 0 {
		return 0, ErrNonPositive
	}
	return amount, nil
}

// ParseAmount reads a signed, non-zero adjustment for !addpoints: numbers and
// k/m suffixes as in ParseWager, but no "all" or percentages.
func ParseAmount(input string) (int64, error) {
	s := strings.TrimSpace(strings.ToLower(input))
	if s == "" {
		return 0, ErrEmpty
	}
	amount, err := parseScaled(s)
	if err != nil {
		return 0, err
	}
	if amount == 0 {
		return 0, ErrNonPositive
	}
	return amount, nil
}

// ErrRate is returned by ParseRate.
var ErrRate = errors.New("a rate is a number from 0 to 1, or a percentage from 0% to 100%")

// ParseRate reads a probability: a decimal from 0 to 1 ("0.45", "1.0"), or a
// percentage from 0% to 100% ("45%", "12.5 %"). A bare number above 1 is
// refused rather than guessed to be a percentage, and only plain decimals are
// read: no signs, exponents, "nan" or "inf".
func ParseRate(input string) (float64, error) {
	s, percent := strings.CutSuffix(strings.TrimSpace(input), "%")
	s = strings.TrimSpace(s)
	digits, dots := 0, 0
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r == '.':
			dots++
		default:
			return 0, ErrRate
		}
	}
	if digits == 0 || dots > 1 {
		return 0, ErrRate
	}
	rate, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, ErrRate
	}
	if percent {
		rate /= 100
	}
	if rate > 1 {
		return 0, ErrRate
	}
	return rate, nil
}

// parseScaled parses a signed decimal with an optional k or m suffix,
// truncated to whole points.
func parseScaled(s string) (int64, error) {
	mult := 1.0
	switch {
	case strings.HasSuffix(s, "k"):
		mult, s = 1_000, strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mult, s = 1_000_000, strings.TrimSuffix(s, "m")
	}

	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, ErrInvalid
	}
	v := n * mult
	// Out-of-range float-to-int conversion is undefined ("1e30" turns hugely
	// negative), so reject it. NaN and Inf fail too.
	if !(math.Abs(v) < maxAmount) {
		return 0, ErrInvalid
	}
	return int64(v), nil
}

// maxAmount keeps parsed amounts safely inside int64.
const maxAmount = 1e18

// Result describes a settled wager.
type Result struct {
	Won    bool
	Wager  int64
	Payout int64 // credited on a win
	Delta  int64 // net change
}

// Play resolves a wager. A win pays wager * payoutMultiplier.
func Play(wager int64, winChance, payoutMultiplier float64) Result {
	won := rand.Float64() < winChance
	r := Result{Won: won, Wager: wager}
	if won {
		r.Payout = int64(min(float64(wager)*payoutMultiplier, maxAmount))
		r.Delta = r.Payout - wager
	} else {
		r.Delta = -wager
	}
	return r
}

// Flip is a fair coin toss for duels: true when the challenger wins.
func Flip() bool {
	return rand.IntN(2) == 0
}
