package bot

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/NotTsunami/lightspeed/internal/loyalty"
)

// pendingDuel is an open challenge, keyed by the target's user ID.
type pendingDuel struct {
	challengerID    string
	challengerLogin string
	challengerName  string // display name
	amount          int64
	expires         time.Time
}

// cmdDuel handles `!duel <@user> <amount>`. Nothing moves until the target
// runs !accept.
func (b *Bot) cmdDuel(m Message, args []string) {
	cur := b.cfg.Loyalty.CurrencyName
	if len(args) < 2 {
		b.reply(m, "usage: duel <@user> <amount|percent%|all>")
		return
	}

	targetLogin := loginArg(args[0])
	if targetLogin == "" {
		b.reply(m, "who do you want to duel?")
		return
	}
	if targetLogin == m.User.Name {
		b.reply(m, "you can't duel yourself.")
		return
	}

	if wait := b.duelCD.remaining(m.User.ID, seconds(b.cfg.Duel.CooldownSeconds), time.Now()); wait > 0 {
		b.reply(m, fmt.Sprintf("slow down. Try again in %ds.", waitSeconds(wait)))
		return
	}

	// GetByLogin hits SQLite, so this runs off the chat pipeline.
	b.dbJobs.Go("duel", func() {
		balance := b.store.Get(m.User.ID, m.User.Name).Points
		if balance <= 0 {
			b.reply(m, "you have no "+cur+" to duel with.")
			return
		}
		amount, err := loyalty.ParseWager(args[1], balance)
		if err != nil || amount <= 0 {
			b.reply(m, "I couldn't read that amount.")
			return
		}
		if amount < b.cfg.Duel.MinWager {
			b.reply(m, fmt.Sprintf("minimum duel wager is %d %s.", b.cfg.Duel.MinWager, cur))
			return
		}
		if b.cfg.Duel.MaxWager > 0 && amount > b.cfg.Duel.MaxWager {
			amount = b.cfg.Duel.MaxWager
		}
		if balance < amount {
			b.reply(m, fmt.Sprintf("you only have %d %s.", balance, cur))
			return
		}

		target, ok := b.store.GetByLogin(targetLogin)
		if !ok {
			b.reply(m, "I don't know @"+targetLogin+" yet. They need to chat first.")
			return
		}
		if target.Points < amount {
			b.reply(m, fmt.Sprintf("@%s can't cover %d %s.", target.Login, amount, cur))
			return
		}

		accept := time.Duration(b.cfg.Duel.AcceptSeconds) * time.Second
		if accept <= 0 {
			accept = 60 * time.Second
		}
		b.duelMu.Lock()
		// Someone else's open challenge stands until the target answers it or it
		// expires; replacing it would let a third chatter cancel a duel.
		if open, ok := b.duels[target.ID]; ok && open.challengerID != m.User.ID && time.Now().Before(open.expires) {
			b.duelMu.Unlock()
			b.reply(m, fmt.Sprintf("@%s already has a duel to answer. Try again in a moment.", target.Login))
			return
		}
		b.duels[target.ID] = &pendingDuel{
			challengerID:    m.User.ID,
			challengerLogin: m.User.Name,
			challengerName:  m.User.DisplayName,
			amount:          amount,
			expires:         time.Now().Add(accept),
		}
		b.duelMu.Unlock()
		b.duelCD.mark(m.User.ID, time.Now())

		b.say(fmt.Sprintf("⚔️ @%s. @%s challenges you to a duel for %d %s! Type %saccept within %ds.",
			target.Login, m.User.DisplayName, amount, cur, b.cfg.Commands.Prefix, int(accept.Seconds())))
	})
}

// cmdAccept settles the caller's pending duel with a coin flip.
func (b *Bot) cmdAccept(m Message) {
	b.duelMu.Lock()
	d, ok := b.duels[m.User.ID]
	if ok {
		delete(b.duels, m.User.ID)
	}
	b.duelMu.Unlock()
	if !ok {
		return // silent, so !accept spam adds no chat
	}
	if time.Now().After(d.expires) {
		b.reply(m, "that duel challenge has expired.")
		return
	}

	cur := b.cfg.Loyalty.CurrencyName
	// Re-check both balances: either could lose, and they may have changed.
	if b.store.Get(d.challengerID, d.challengerLogin).Points < d.amount ||
		b.store.Get(m.User.ID, m.User.Name).Points < d.amount {
		b.say(fmt.Sprintf("duel off. Someone can no longer cover %d %s.", d.amount, cur))
		return
	}

	winID, winLogin, winName := d.challengerID, d.challengerLogin, d.challengerName
	loseID, loseLogin, loseName := m.User.ID, m.User.Name, m.User.DisplayName
	if !loyalty.Flip() {
		winID, winLogin, winName, loseID, loseLogin, loseName =
			loseID, loseLogin, loseName, winID, winLogin, winName
	}

	if _, ok := b.store.Transfer(loseID, loseLogin, winID, winLogin, d.amount); !ok {
		b.say("duel couldn't be settled. Try again.")
		return
	}
	b.say(duelMessage(b.cfg.Duel.WinMessage, winName, loseName, d.amount, cur))
}

// duelMessage fills in a duel win template.
func duelMessage(tmpl, winner, loser string, amount int64, currency string) string {
	return strings.NewReplacer(
		"{winner}", winner,
		"{loser}", loser,
		"{amount}", strconv.FormatInt(amount, 10),
		"{currency}", currency,
	).Replace(tmpl)
}

// cmdDecline drops the caller's pending challenge.
func (b *Bot) cmdDecline(m Message) {
	b.duelMu.Lock()
	_, ok := b.duels[m.User.ID]
	if ok {
		delete(b.duels, m.User.ID)
	}
	b.duelMu.Unlock()
	if ok {
		b.say(fmt.Sprintf("@%s declined the duel.", m.User.DisplayName))
	}
}
