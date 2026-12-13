package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/loyalty"
)

// builtin is a built-in command's behavior. Names and aliases live in
// config.BuiltinCommands; a test keeps the two in step.
type builtin struct {
	run func(b *Bot, m Message, args []string)
	// modOnly limits the command to mods and the broadcaster; others are
	// ignored silently.
	modOnly bool
	// feature reports whether the command's module is on; nil means always.
	feature func(*config.Config) bool
	listed  bool
}

// builtins is filled in init because !commands refers back to it.
var builtins map[string]builtin

func init() {
	// The loyalty module is the whole points economy.
	loyaltyOn := func(c *config.Config) bool { return c.Loyalty.Enabled }
	noArgs := func(f func(*Bot, Message)) func(*Bot, Message, []string) {
		return func(b *Bot, m Message, _ []string) { f(b, m) }
	}
	builtins = map[string]builtin{
		"ping":        {run: noArgs(func(b *Bot, m Message) { b.reply(m, "pong! ⚡") })},
		"points":      {run: noArgs((*Bot).cmdPoints), feature: loyaltyOn, listed: true},
		"gamble":      {run: (*Bot).cmdGamble, feature: loyaltyOn, listed: true},
		"stats":       {run: (*Bot).cmdStats, feature: loyaltyOn, listed: true},
		"duel":        {run: (*Bot).cmdDuel, feature: loyaltyOn, listed: true},
		"accept":      {run: noArgs((*Bot).cmdAccept), feature: loyaltyOn},
		"decline":     {run: noArgs((*Bot).cmdDecline), feature: loyaltyOn},
		"leaderboard": {run: noArgs((*Bot).cmdLeaderboard), feature: loyaltyOn, listed: true},
		"give":        {run: (*Bot).cmdGive, feature: loyaltyOn, listed: true},
		"addpoints":   {run: (*Bot).cmdAddPoints, feature: loyaltyOn, modOnly: true},
		"uptime":      {run: noArgs((*Bot).cmdUptime), listed: true},
		"followage":   {run: (*Bot).cmdFollowage, listed: true},
		"watchtime":   {run: (*Bot).cmdWatchtime, feature: loyaltyOn, listed: true},
		"commands":    {run: noArgs((*Bot).cmdCommands)},
		"8ball":       {run: (*Bot).cmdEightBall, feature: func(c *config.Config) bool { return c.Fun.Enabled }, listed: true},
		"so":          {run: (*Bot).cmdShoutout, feature: func(c *config.Config) bool { return c.Shoutout.Enabled }, modOnly: true},
		"permit":      {run: (*Bot).cmdPermit, feature: func(c *config.Config) bool { return c.Filters.Enabled }, modOnly: true},
	}
}

// available reports whether a built-in is enabled and its module is on.
func (b *Bot) available(name string, bc builtin) bool {
	return b.cfg.CommandEnabled(name) && (bc.feature == nil || bc.feature(b.cfg))
}

// dispatch runs a built-in (by name or alias) or a custom command. An
// unavailable built-in does nothing; custom commands can't reuse its name.
func (b *Bot) dispatch(m Message, cmd string, args []string) {
	name, ok := config.CanonicalCommand(cmd)
	if !ok {
		b.cmdCustom(m, cmd)
		return
	}
	bc, ok := builtins[name]
	if !ok || !b.available(name, bc) {
		return
	}
	if bc.modOnly && !isPrivileged(m.User.Badges) {
		return
	}
	bc.run(b, m, args)
}

// loginArg reads a login from an argument like "@Name". Anything that could
// not be a Twitch login gives "", so the bot never repeats or looks up
// arbitrary text a viewer typed.
func loginArg(arg string) string {
	login := strings.ToLower(strings.TrimPrefix(arg, "@"))
	if len(login) == 0 || len(login) > 25 {
		return ""
	}
	for i := 0; i < len(login); i++ {
		c := login[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return ""
		}
	}
	return login
}

// notAUsername answers an argument loginArg rejected.
const notAUsername = "that doesn't look like a username."

// cmdPermit handles the mod-only `!permit <@user>`: for filters.permit_seconds
// the viewer's messages skip the link filter, and only that filter.
func (b *Bot) cmdPermit(m Message, args []string) {
	if len(args) == 0 {
		b.reply(m, "usage: permit <@user>")
		return
	}
	login := loginArg(args[0])
	if login == "" {
		b.reply(m, notAUsername)
		return
	}
	b.permits.mark(login, time.Now())
	b.say(fmt.Sprintf("@%s you can post links for the next %s.", login, formatSeconds(b.cfg.Filters.PermitSeconds)))
}

// formatSeconds renders a short span such as "60 seconds" or "5 minutes".
func formatSeconds(n int) string {
	if n >= 120 && n%60 == 0 {
		return plural(int64(n/60), "minute")
	}
	return plural(int64(n), "second")
}

// cmdGive handles `!give <@user> <amount|N%|all>`. The recipient must have
// chatted before, so a typo can't send points into the void.
func (b *Bot) cmdGive(m Message, args []string) {
	cur := b.cfg.Loyalty.CurrencyName
	if len(args) < 2 {
		b.reply(m, "usage: give <@user> <amount|percent%|all>")
		return
	}

	targetLogin := loginArg(args[0])
	if targetLogin == "" {
		b.reply(m, "who do you want to give to?")
		return
	}
	if targetLogin == m.User.Name {
		b.reply(m, "you can't give to yourself.")
		return
	}

	// GetByLogin hits SQLite, so this runs off the chat pipeline.
	b.dbJobs.Go("give", func() {
		balance := b.store.Get(m.User.ID, m.User.Name).Points
		if balance <= 0 {
			b.reply(m, "you have no "+cur+" to give.")
			return
		}
		amount, err := loyalty.ParseWager(args[1], balance)
		if err != nil || amount <= 0 {
			b.reply(m, "I couldn't read that amount.")
			return
		}

		target, ok := b.store.GetByLogin(targetLogin)
		if !ok {
			b.reply(m, "I don't know @"+targetLogin+" yet. They need to chat first.")
			return
		}

		newBal, ok := b.store.Transfer(m.User.ID, m.User.Name, target.ID, target.Login, amount)
		if !ok {
			b.reply(m, fmt.Sprintf("you only have %d %s.", newBal, cur))
			return
		}
		b.reply(m, fmt.Sprintf("you gave %d %s to @%s. balance: %d.", amount, cur, target.Login, newBal))
	})
}

// cmdAddPoints handles the mod-only `!addpoints <@user|all> <amount>`. "all"
// means everyone in chat, lurkers included. A negative amount deducts;
// balances never go below zero.
func (b *Bot) cmdAddPoints(m Message, args []string) {
	cur := b.cfg.Loyalty.CurrencyName
	if len(args) < 2 {
		b.reply(m, "usage: addpoints <@user|all> <amount>")
		return
	}
	amount, err := loyalty.ParseAmount(args[1])
	if err != nil {
		b.reply(m, "I couldn't read that amount.")
		return
	}

	target := loginArg(args[0])
	if target == "" {
		b.reply(m, notAUsername)
		return
	}
	if target == "all" {
		b.addPointsAll(m, amount, cur)
		return
	}

	// Excluded logins (bots, alts) can't hold a balance.
	if b.loyalty.Blocked(target) {
		b.reply(m, "@"+target+" is excluded from "+cur+".")
		return
	}

	// GetByLogin hits SQLite, so this runs off the chat pipeline.
	b.dbJobs.Go("addpoints", func() {
		u, ok := b.store.GetByLogin(target)
		if !ok {
			b.reply(m, "I don't know @"+target+" yet. They need to chat first.")
			return
		}
		newBal, ok := b.store.AddPoints(u.ID, u.Login, amount)
		if !ok {
			b.reply(m, "I couldn't update that balance. Try again.")
			return
		}
		verb, prep, shown := pointsVerb(amount)
		b.reply(m, fmt.Sprintf("%s %d %s %s @%s. balance: %d.", verb, shown, cur, prep, u.Login, newBal))
	})
}

// addPointsAll adjusts everyone in chat. Listing chatters is a Helix call, so
// it runs in the Helix queue.
func (b *Bot) addPointsAll(m Message, amount int64, cur string) {
	b.api("addpoints all", func(ctx context.Context) {
		credited, err := b.grantAll(ctx, amount)
		if err != nil {
			b.reply(m, "I couldn't read the chatter list.")
			return
		}
		verb, prep, shown := pointsVerb(amount)
		b.reply(m, fmt.Sprintf("%s %d %s %s %s.", verb, shown, cur, prep, plural(credited, "chatter")))
	})
}

// grantAll credits amount to everyone in chat except excluded logins, and
// returns how many it credited. An empty or unavailable chatter list is an
// error, so the caller can report it instead of crediting nobody.
func (b *Bot) grantAll(ctx context.Context, amount int64) (credited int64, err error) {
	users, err := b.tw.Chatters(ctx)
	if err != nil {
		return 0, err
	}
	if len(users) == 0 {
		return 0, errors.New("empty chatter list")
	}
	for _, u := range users {
		if b.loyalty.Blocked(u.Login) {
			continue
		}
		if _, ok := b.store.AddPoints(u.ID, u.Login, amount); ok {
			credited++
		}
	}
	return credited, nil
}

// pointsVerb renders a signed adjustment as verb, preposition, and magnitude.
func pointsVerb(amount int64) (verb, prep string, shown int64) {
	if amount < 0 {
		return "removed", "from", -amount
	}
	return "added", "to", amount
}

// cmdCommands lists the custom commands and the listed built-ins that can run.
func (b *Bot) cmdCommands(m Message) {
	p := b.cfg.Commands.Prefix
	names := make([]string, 0, len(builtins)+len(b.custom))
	for name, bc := range builtins {
		if bc.listed && b.available(name, bc) {
			names = append(names, p+name)
		}
	}
	for name := range b.custom {
		names = append(names, p+name)
	}
	slices.Sort(names)
	b.reply(m, "commands: "+strings.Join(names, " "))
}

// cmdCustom runs a custom command, honoring its mod-only gate and cooldown.
func (b *Bot) cmdCustom(m Message, cmd string) {
	cc, ok := b.custom[cmd]
	if !ok {
		return
	}
	if cc.ModOnly && !isPrivileged(m.User.Badges) {
		return
	}
	// An exempt chatter's use neither waits for the cooldown nor restarts it.
	if !isExempt(m.User.Badges) && !b.customCD.try(cmd, seconds(cc.CooldownSeconds), time.Now()) {
		return
	}
	b.say(b.expand(cc, m))
}

// expand fills in a custom response. The {count} counter only increments when
// the response uses it.
func (b *Bot) expand(cc config.CustomCommand, m Message) string {
	out := cc.Response
	out = strings.ReplaceAll(out, "{user}", m.User.DisplayName)
	out = strings.ReplaceAll(out, "{channel}", b.cfg.Twitch.Channel)
	if strings.Contains(out, "{count}") {
		count, err := b.store.IncrCounter("cmd:" + cc.Name)
		if err == nil {
			out = strings.ReplaceAll(out, "{count}", fmt.Sprint(count))
		}
	}
	return out
}
