package bot

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/NotTsunami/lightspeed/internal/loyalty"
)

func (b *Bot) cmdGamble(m Message, args []string) {
	if len(args) == 0 {
		b.reply(m, "usage: gamble <amount|percent%|all>")
		return
	}

	if wait := b.gambleCD.remaining(m.User.ID, seconds(b.cfg.Gamble.CooldownSeconds), time.Now()); wait > 0 && !isExempt(m.User.Badges) {
		b.reply(m, fmt.Sprintf("slow down. Try again in %ds.", waitSeconds(wait)))
		return
	}

	cur := b.cfg.Loyalty.CurrencyName
	balance := b.store.Get(m.User.ID, m.User.Name).Points
	if balance <= 0 {
		b.reply(m, "you have no "+cur+" to gamble.")
		return
	}

	wager, err := loyalty.ParseWager(args[0], balance)
	if err != nil {
		switch {
		case errors.Is(err, loyalty.ErrNonPositive):
			b.reply(m, "wager must be positive.")
		default:
			b.reply(m, "I couldn't read that amount.")
		}
		return
	}

	if wager < b.cfg.Gamble.MinWager {
		b.reply(m, fmt.Sprintf("minimum wager is %d %s.", b.cfg.Gamble.MinWager, cur))
		return
	}
	if b.cfg.Gamble.MaxWager > 0 && wager > b.cfg.Gamble.MaxWager {
		wager = b.cfg.Gamble.MaxWager
	}

	// Reserve the stake atomically.
	if _, ok := b.store.TryWager(m.User.ID, m.User.Name, wager); !ok {
		b.reply(m, fmt.Sprintf("you only have %d %s.", balance, cur))
		return
	}

	res := loyalty.Play(wager, b.gambleWinChance(), b.cfg.Gamble.PayoutMultiplier)
	newBalance := b.store.SettleWager(m.User.ID, wager, res.Payout, res.Won)
	b.gambleCD.mark(m.User.ID, time.Now())

	if res.Won {
		b.reply(m, gambleMessage(b.cfg.Gamble.WinMessage, m.User.DisplayName, res.Delta, wager, newBalance, cur))
	} else {
		b.reply(m, gambleMessage(b.cfg.Gamble.LoseMessage, m.User.DisplayName, wager, wager, newBalance, cur))
	}
}

func (b *Bot) gambleWinChance() float64 { return math.Float64frombits(b.winChance.Load()) }

// cmdGambleWinRate handles the mod-only `!gamblewinrate [rate]`: with no
// argument it shows the win chance, with one it sets it. The rate is a number
// from 0 to 1 or a percentage. The change lasts until the bot restarts, when
// gamble.win_chance applies again.
func (b *Bot) cmdGambleWinRate(m Message, args []string) {
	current := b.gambleWinChance()
	if len(args) == 0 {
		b.reply(m, "the gamble win rate is "+formatPercent(current)+".")
		return
	}
	// Joined, so "45 %" reads the same as "45%".
	rate, err := loyalty.ParseRate(strings.Join(args, ""))
	if err != nil {
		b.reply(m, "give a rate from 0 to 1, or a percentage: 0.45 or 45%.")
		return
	}
	b.winChance.Store(math.Float64bits(rate))
	log().Infow("gamble win rate changed from chat", "by", m.User.Name, "from", current, "to", rate)
	b.reply(m, fmt.Sprintf("the gamble win rate is now %s, until the bot restarts (it was %s).", formatPercent(rate), formatPercent(current)))
}

// formatPercent renders a rate as a percentage with at most two decimals.
func formatPercent(rate float64) string {
	return strconv.FormatFloat(math.Round(rate*10000)/100, 'f', -1, 64) + "%"
}

// gambleMessage fills in a win or lose template. amount is the points won or
// lost.
func gambleMessage(tmpl, user string, amount, wager, balance int64, currency string) string {
	return strings.NewReplacer(
		"{user}", user,
		"{amount}", strconv.FormatInt(amount, 10),
		"{wager}", strconv.FormatInt(wager, 10),
		"{balance}", strconv.FormatInt(balance, 10),
		"{currency}", currency,
	).Replace(tmpl)
}
