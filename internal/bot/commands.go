package bot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
		"commands":    {run: (*Bot).cmdCommands},
		"8ball":       {run: (*Bot).cmdEightBall, feature: func(c *config.Config) bool { return c.Fun.Enabled }, listed: true},
		"so":          {run: (*Bot).cmdShoutout, feature: func(c *config.Config) bool { return c.Shoutout.Enabled }, modOnly: true},
		"permit":      {run: (*Bot).cmdPermit, feature: func(c *config.Config) bool { return c.Filters.Enabled }, modOnly: true},
		"command":     {run: (*Bot).cmdCommand, modOnly: true},
		// The loyalty module is the whole points economy, win rate included.
		"gamblewinrate": {run: (*Bot).cmdGambleWinRate, feature: loyaltyOn, modOnly: true},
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
//
// Giving to an excluded login (loyalty.blocked_users, the common bots) is
// allowed on purpose. Exclusion keeps an account from earning points and from
// being granted them by !addpoints; it doesn't stop a viewer from spending
// their own points on it.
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
			b.replyUnknown(m, targetLogin)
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
			b.replyUnknown(m, target)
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

// commandsCooldown spaces repeats of one !commands answer, channel-wide, so a
// raid asking at once gets one reply. The broadcaster, mods and VIPs skip it.
const commandsCooldown = 30 * time.Second

// commandsPageRunes bounds the names on one !commands page. With the mention,
// the header and the footer the reply stays one chat message.
const commandsPageRunes = 380

// cmdCommands handles `!commands [custom] [page]`. Without "custom" it lists
// the built-ins the caller can run; with it, the text commands. Either answer
// is one message, with a footer naming the next page when there is one.
// Mod-only commands are listed only to those who can run them.
func (b *Bot) cmdCommands(m Message, args []string) {
	p := b.cfg.Commands.Prefix
	mod := isPrivileged(m.User.Badges)
	custom := len(args) > 0 && strings.EqualFold(args[0], "custom")
	if custom {
		args = args[1:]
	}
	page := 1
	if len(args) > 0 {
		n, err := strconv.Atoi(args[0])
		if err != nil || n < 1 || len(args) > 1 {
			b.reply(m, "usage: commands [custom] [page]")
			return
		}
		page = n
	}

	header, more := "commands:", p+"commands"
	names := b.builtinNames(mod)
	if custom {
		header, more = "text commands:", p+"commands custom"
		names = b.textCommandNames(mod)
	}
	pages := paginate(names, commandsPageRunes)
	switch {
	case len(pages) == 0 && custom:
		b.reply(m, "there are no text commands.")
		return
	case len(pages) == 0:
		b.reply(m, "no commands are available.")
		return
	case page > len(pages):
		b.reply(m, fmt.Sprintf("there %s only %s.", map[bool]string{true: "is", false: "are"}[len(pages) == 1], plural(int64(len(pages)), "page")))
		return
	}
	if !isExempt(m.User.Badges) && !b.listCD.try(fmt.Sprintf("%t:%d", custom, page), commandsCooldown, time.Now()) {
		return
	}

	line := header + " " + strings.Join(pages[page-1], " ")
	switch {
	case page < len(pages):
		line += fmt.Sprintf(" (%d/%d, next: %s %d)", page, len(pages), more, page+1)
	case len(pages) > 1:
		line += fmt.Sprintf(" (%d/%d)", page, len(pages))
	}
	if !custom && page == len(pages) && len(b.textCommandNames(mod)) > 0 {
		line += " · text commands: " + p + "commands custom"
	}
	b.reply(m, line)
}

// builtinNames lists, with the prefix, the built-ins the caller can run: the
// listed ones, plus the mod-only ones for a moderator.
func (b *Bot) builtinNames(mod bool) []string {
	var names []string
	for name, bc := range builtins {
		if b.available(name, bc) && (bc.listed || mod && bc.modOnly) {
			names = append(names, b.cfg.Commands.Prefix+name)
		}
	}
	slices.Sort(names)
	return names
}

// textCommandNames lists, with the prefix, the text commands the caller can
// run.
func (b *Bot) textCommandNames(mod bool) []string {
	b.customMu.RLock()
	defer b.customMu.RUnlock()
	var names []string
	for name, cc := range b.custom {
		if mod || !cc.ModOnly {
			names = append(names, b.cfg.Commands.Prefix+name)
		}
	}
	slices.Sort(names)
	return names
}

// paginate packs names, in order, into pages of at most budget runes when
// joined with spaces. A name longer than budget gets a page of its own.
func paginate(names []string, budget int) [][]string {
	var pages [][]string
	var cur []string
	used := 0
	for _, name := range names {
		n := utf8.RuneCountInString(name)
		if len(cur) > 0 && used+1+n > budget {
			pages, cur, used = append(pages, cur), nil, 0
		}
		if len(cur) > 0 {
			used++
		}
		cur, used = append(cur, name), used+n
	}
	if len(cur) > 0 {
		pages = append(pages, cur)
	}
	return pages
}
