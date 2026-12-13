package bot

import (
	"errors"
	"fmt"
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

	res := loyalty.Play(wager, b.cfg.Gamble.WinChance, b.cfg.Gamble.PayoutMultiplier)
	newBalance := b.store.SettleWager(m.User.ID, wager, res.Payout, res.Won)
	b.gambleCD.mark(m.User.ID, time.Now())

	if res.Won {
		b.reply(m, gambleMessage(b.cfg.Gamble.WinMessage, m.User.DisplayName, res.Delta, wager, newBalance, cur))
	} else {
		b.reply(m, gambleMessage(b.cfg.Gamble.LoseMessage, m.User.DisplayName, wager, wager, newBalance, cur))
	}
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
