// Package bot runs the chat pipeline: filters, the command router, loyalty
// presence, and a rate-limited reply queue.
package bot

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/filters"
	"github.com/NotTsunami/lightspeed/internal/helix"
	"github.com/NotTsunami/lightspeed/internal/loyalty"
	"github.com/NotTsunami/lightspeed/internal/store"
)

func log() *zap.SugaredLogger { return zap.S().Named("bot") }

// Twitch is everything the bot asks of Twitch, as its own account in its
// channel. *helix.Channel implements it.
type Twitch interface {
	SendChatMessage(ctx context.Context, text string) error
	DeleteMessage(ctx context.Context, messageID string) error
	Timeout(ctx context.Context, userID string, seconds int, reason string) error
	StreamStartedAt(ctx context.Context) (started time.Time, live bool, err error)
	SharedChatActive(ctx context.Context) (bool, error)
	FollowedAt(ctx context.Context, userID string) (since time.Time, following bool, err error)
	Chatters(ctx context.Context) ([]helix.User, error)
	GetUserByLogin(ctx context.Context, login string) (helix.User, error)
	GetChannelInfo(ctx context.Context, broadcasterID string) (helix.ChannelInfo, error)
	Shoutout(ctx context.Context, toID string) error
}

// Account is the Twitch account the bot chats as.
type Account struct {
	ID    string
	Login string
}

// Bot is the running chatbot.
type Bot struct {
	// ctx ends when the bot is shutting down; all its background work stops
	// with it.
	ctx context.Context

	cfg     *config.Config
	tw      Twitch
	store   *store.Store
	filters *filters.Engine
	loyalty *loyalty.Manager

	broadcasterID string
	botID         string // the bot's own messages are ignored

	live       atomic.Bool
	sharedChat atomic.Bool
	// chatLines counts the channel's chat messages, which timers wait on.
	chatLines atomic.Int64
	// winChance is the gamble win chance as float64 bits: the config's, until a
	// moderator changes it with !gamblewinrate.
	winChance atomic.Uint64
	// elevated is whether the bot is the broadcaster, a moderator or a VIP,
	// which sets its chat rate limit.
	elevated atomic.Bool

	// custom holds the text commands by name: the config file's, and those
	// moderators added from chat. customMu guards it, since chat can change it.
	customMu sync.RWMutex
	custom   map[string]customCommand

	outbound chan string // drained by runSender

	lastCmd  *cooldowns // per user, any command
	gambleCD *cooldowns // per user
	duelCD   *cooldowns // per challenger
	customCD *cooldowns // per custom command
	warnCD   *cooldowns // per user, filter warnings
	// timedOut is per user: a timeout already sent covers the messages they
	// got in before it landed.
	timedOut *cooldowns
	// permits is per login: when a moderator last ran !permit for them.
	permits *cooldowns

	// ownSent holds the lines the bot sent lately, by text. It is set only when
	// the bot runs on the channel owner's account: chat events from that account
	// are then either the bot's lines coming back or the owner typing, and only
	// the text tells them apart.
	ownSent *cooldowns

	duelMu sync.Mutex
	duels  map[string]*pendingDuel // by target user ID

	followMu      sync.Mutex
	followChecked map[string]followCheck // by user ID
	// Follow announcements in the current followAlertWindow.
	followWindow time.Time
	followAlerts int

	// Bounded background work, so chat spam can't pile it up. Moderation has
	// its own queue: a spam wave must not be starved by commands, nor starve
	// them. jobs counts what is still running, for Run to wait on.
	dbJobs  *limiter
	apiJobs *limiter
	modJobs *limiter
	jobs    sync.WaitGroup

	lbMu   sync.Mutex
	lbLine string
	lbAt   time.Time
}

// New constructs a Bot for broadcasterID's channel, chatting as bot. Cancelling
// ctx shuts it down. Call Run with a source of events for HandleEvent.
func New(ctx context.Context, cfg *config.Config, st *store.Store, tw Twitch, broadcasterID string, bot Account) (*Bot, error) {
	custom, err := loadCustomCommands(cfg, st)
	if err != nil {
		return nil, fmt.Errorf("load the commands added from chat: %w", err)
	}
	b := &Bot{
		ctx:           ctx,
		cfg:           cfg,
		tw:            tw,
		store:         st,
		filters:       filters.New(cfg.Filters),
		loyalty:       loyalty.New(st, cfg.Loyalty, bot.Login), // the bot never earns its own points
		broadcasterID: broadcasterID,
		botID:         bot.ID,
		custom:        custom,
		outbound:      make(chan string, 256),
		lastCmd:       newCooldowns(),
		gambleCD:      newCooldowns(),
		duelCD:        newCooldowns(),
		customCD:      newCooldowns(),
		warnCD:        newCooldowns(),
		timedOut:      newCooldowns(),
		permits:       newCooldowns(),
		duels:         make(map[string]*pendingDuel),
		followChecked: make(map[string]followCheck),
	}
	b.dbJobs = newLimiter("database", 4, 64, &b.jobs)
	b.apiJobs = newLimiter("helix", 8, 128, &b.jobs)
	b.modJobs = newLimiter("moderation", 4, 256, &b.jobs)
	if bot.ID == broadcasterID {
		b.ownSent = newCooldowns()
		b.elevated.Store(true)
	}
	b.loyalty.SetLiveCheck(b.Live)
	b.winChance.Store(math.Float64bits(cfg.Gamble.WinChance))
	return b, nil
}

// Run reads the stream's state, then runs the event source, the periodic work
// (point awards, the chatter poll, timers) and the chat sender until the bot's
// context is cancelled. events is called with that context and should deliver
// to HandleEvent until it ends.
//
// Run returns only once all of it has stopped, in an order that leaves nothing
// writing to the store afterwards: first whatever starts work, then the work
// already started.
func (b *Bot) Run(events func(context.Context) error) {
	b.syncStreamState()

	var loops sync.WaitGroup
	loops.Go(func() {
		if err := events(b.ctx); err != nil && b.ctx.Err() == nil {
			log().Errorw("event source stopped", "err", err)
		}
	})
	loops.Go(b.watchStreamState)
	loops.Go(func() { b.loyalty.Run(b.ctx) })
	if b.cfg.Loyalty.Enabled {
		loops.Go(b.pollChatters)
	}
	for i, t := range b.cfg.Timers {
		loops.Go(func() { b.runTimer(t, timerOffset(t, i, len(b.cfg.Timers))) })
	}
	loops.Go(b.runJanitor)
	b.runSender()

	loops.Wait()
	b.jobs.Wait()
}

// apiTimeout bounds one background job's Helix calls.
const apiTimeout = 15 * time.Second

// api runs fn off the chat pipeline, with a deadline and within the Helix
// queue's bounds.
func (b *Bot) api(what string, fn func(ctx context.Context)) {
	b.apiJobs.Go(what, func() {
		ctx, cancel := context.WithTimeout(b.ctx, apiTimeout)
		defer cancel()
		fn(ctx)
	})
}

// ownEchoWindow is how long a sent line is expected to take to come back as a
// chat event.
const ownEchoWindow = 30 * time.Second

// ownKey reduces a line to what survives Twitch's whitespace trimming.
func ownKey(text string) string { return strings.Join(strings.Fields(text), " ") }

// isOwnMessage reports whether a chat event from the bot's account is a line
// the bot sent. On a separate bot account that is all of them.
func (b *Bot) isOwnMessage(text string) bool {
	return b.ownSent == nil || b.ownSent.remaining(ownKey(text), ownEchoWindow, time.Now()) > 0
}

// truncate shortens s to n runes, for logs.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// safeOnMessage contains panics so one bad message can't drop the connection.
func (b *Bot) safeOnMessage(m Message) {
	defer func() {
		if r := recover(); r != nil {
			log().Errorw("message handler panicked", "user", m.User.Name, "panic", r)
			log().Debugw("panic stack", "stack", string(debug.Stack()))
		}
	}()
	b.onMessage(m)
}

// onMessage is the hot path for every chat message.
func (b *Bot) onMessage(m Message) {
	// With ignore_shared_chat, a shared-chat session only feeds loyalty, and
	// viewers from the other channels (a different source room) earn nothing.
	shared := b.cfg.Twitch.IgnoreSharedChat && (b.sharedChat.Load() || m.SourceRoomID != "")
	foreign := shared && m.SourceRoomID != "" && m.SourceRoomID != m.RoomID

	isSub := hasAnyBadge(m.User.Badges, "subscriber", "founder")

	if !foreign {
		b.chatLines.Add(1)
		b.loyalty.MarkActive(m.User.ID, m.User.Name)
		b.store.MarkSeen(m.User.ID, m.User.Name, isSub)
		b.resolveFollower(m.User.ID, m.User.Name)
	}
	if shared {
		return
	}

	exempt := isExempt(m.User.Badges)
	if !exempt {
		if res := b.filters.Check(filters.Message{
			Text:           m.Message,
			Prose:          m.Prose,
			LinksPermitted: b.permits.remaining(m.User.Name, seconds(b.cfg.Filters.PermitSeconds), time.Now()) > 0,
		}); res.Blocked {
			b.applyModeration(m, res)
			return
		}
	}

	prefix := b.cfg.Commands.Prefix
	if !strings.HasPrefix(m.Message, prefix) {
		return
	}
	fields := strings.Fields(strings.TrimPrefix(m.Message, prefix))
	if len(fields) == 0 {
		return
	}
	cmd := strings.ToLower(fields[0])
	args := fields[1:]

	// Over-rate commands are dropped silently, adding no chat.
	if !exempt && !b.lastCmd.try(m.User.ID, minCommandInterval, time.Now()) {
		return
	}
	b.dispatch(m, cmd, args)
}

// minCommandInterval spaces any two commands from one user.
const minCommandInterval = time.Second

// warnInterval spaces filter warnings to one user. Filtering runs before the
// command throttle, so without it one spammer could use up the send budget.
const warnInterval = 30 * time.Second

// timeoutInterval is how long one timeout stands in for the next: a chatter's
// messages keep arriving for a moment after they are timed out, and each
// would otherwise cost another Helix call.
const timeoutInterval = 10 * time.Second

func (b *Bot) applyModeration(m Message, res filters.Result) {
	log().Infow("filter blocked message", "user", m.User.Name, "reason", res.Reason, "detail", res.Detail, "action", res.Action)
	switch res.Action {
	case filters.ActionWarn:
		if b.warnCD.try(m.User.ID, warnInterval, time.Now()) {
			b.reply(m, res.Warning)
		}
	// Helix calls run async: messages are handled one at a time.
	case filters.ActionTimeout:
		if !b.timedOut.try(m.User.ID, timeoutInterval, time.Now()) {
			return
		}
		b.moderate("timeout", m.User.Name, func(ctx context.Context) error {
			return b.tw.Timeout(ctx, m.User.ID, res.TimeoutSeconds, res.Reason)
		})
	case filters.ActionDelete:
		b.moderate("delete", m.User.Name, func(ctx context.Context) error {
			return b.tw.DeleteMessage(ctx, m.ID)
		})
	}
}

// moderate runs a moderation call in the background, within the moderation
// queue's bounds, and logs a failure, usually a 403 because the bot isn't a
// moderator.
func (b *Bot) moderate(action, user string, call func(context.Context) error) {
	b.modJobs.Go(action, func() {
		ctx, cancel := context.WithTimeout(b.ctx, apiTimeout)
		defer cancel()
		if err := call(ctx); err != nil && b.ctx.Err() == nil {
			log().Warnw("moderation action failed (is the bot a moderator in the channel?)", "action", action, "user", user, "err", err)
		}
	})
}

func (b *Bot) cmdPoints(m Message) {
	u := b.store.Get(m.User.ID, m.User.Name)
	b.reply(m, fmt.Sprintf("you have %d %s.", u.Points, b.cfg.Loyalty.CurrencyName))
}

func (b *Bot) cmdLeaderboard(m Message) {
	b.dbJobs.Go("leaderboard", func() {
		line, ok := b.leaderboardLine()
		if !ok {
			b.reply(m, "no leaderboard yet.")
			return
		}
		if line != "" {
			b.say(line)
		}
	})
}

// leaderboardTTL reuses one query, and posts the line once, when many viewers
// ask at once.
const leaderboardTTL = 5 * time.Second

// leaderboardLine returns the line to post: "" with ok true when it was posted
// within leaderboardTTL, ok false when there is no leaderboard.
func (b *Bot) leaderboardLine() (line string, ok bool) {
	b.lbMu.Lock()
	defer b.lbMu.Unlock()
	now := time.Now()
	if b.lbLine != "" && now.Sub(b.lbAt) < leaderboardTTL {
		return "", true
	}
	entries, err := b.store.Leaderboard(5)
	if err != nil {
		log().Warnw("leaderboard query failed", "err", err)
		return "", false
	}
	if len(entries) == 0 {
		return "", false
	}
	parts := make([]string, 0, len(entries))
	for i, e := range entries {
		parts = append(parts, fmt.Sprintf("%d. %s (%d)", i+1, deping(e.Login), e.Points))
	}
	b.lbLine, b.lbAt = "🏆 "+strings.Join(parts, " | "), now
	return b.lbLine, true
}

// maskEdge runes stay visible at each end of a masked login, when it is long
// enough.
const maskEdge = 2

// maxMaskRunes caps the mask; one masked character already breaks the ping.
const maxMaskRunes = 3

// deping rewrites a login so printing it doesn't ping the user, while keeping
// it recognizable: a centered run of about a third of its interior (at most
// maxMaskRunes characters) becomes asterisks. With real characters gone,
// nothing (Twitch or a client like 7TV) can rebuild the name.
func deping(login string) string {
	r := []rune(login)
	n := len(r)
	if n < 2 {
		return login
	}
	maskLen := min(max((n-2*maskEdge)/3, 1), maxMaskRunes)
	start := (n - maskLen) / 2
	for i := start; i < start+maskLen; i++ {
		r[i] = '*'
	}
	return string(r)
}

// reply sends a chat message addressed to the command's author.
func (b *Bot) reply(m Message, text string) {
	b.say("@" + mentionName(m.User) + " " + text)
}

// mentionName prefers the display name, but uses the login when the display
// name is localized (it wouldn't ping).
func mentionName(u User) string {
	if u.DisplayName != "" && strings.EqualFold(u.DisplayName, u.Name) {
		return u.DisplayName
	}
	return u.Name
}

// maxChatRunes is Twitch's per-message length limit.
const maxChatRunes = 500

// say queues text for the sender, split to fit Twitch's length limit. When the
// queue is full the line is dropped rather than blocking the pipeline.
func (b *Bot) say(text string) {
	// Each part is checked on its own: a split can leave a '/' or '.' at the
	// start of a later part. The limit leaves room for the space that adds.
	for _, part := range splitMessage(config.StripControl(text), maxChatRunes-1) {
		part = sanitizeOutbound(part)
		select {
		case b.outbound <- part:
		default:
			log().Warnw("outbound queue full; dropping message", "text", truncate(part, 80))
			return
		}
	}
}

// splitMessage splits text into chunks of at most limit runes, at spaces where
// it can.
func splitMessage(text string, limit int) []string {
	r := []rune(text)
	if len(r) <= limit {
		return []string{text}
	}
	var out []string
	for len(r) > limit {
		cut := limit
		for i := limit; i > limit/2; i-- {
			if r[i] == ' ' {
				cut = i
				break
			}
		}
		out = append(out, strings.TrimRight(string(r[:cut]), " "))
		r = []rune(strings.TrimLeft(string(r[cut:]), " "))
	}
	if last := strings.TrimRight(string(r), " "); last != "" {
		out = append(out, last)
	}
	return out
}

// sanitizeOutbound is the last check on every line the bot sends: it strips
// control characters and prefixes a space to a leading '/' or '.' (even one
// behind whitespace or zero-width characters), so text can't run as a chat
// command.
func sanitizeOutbound(text string) string {
	text = config.StripControl(text)
	if config.StartsWithCommandSigil(text) {
		text = " " + config.TrimInvisibleLeft(text)
	}
	return text
}

func (b *Bot) cmdUptime(m Message) {
	b.api("uptime", func(ctx context.Context) {
		started, live, err := b.tw.StreamStartedAt(ctx)
		if err != nil {
			log().Debugw("uptime lookup failed", "err", err)
			return
		}
		if !live {
			b.say(b.cfg.Twitch.Channel + " is offline.")
			return
		}
		b.reply(m, "the stream has been live for "+formatDuration(time.Since(started))+".")
	})
}

// cmdFollowage handles `!followage [@user]`. The target is looked up through
// Helix, so it works for anyone, not only chatters the bot has seen.
func (b *Bot) cmdFollowage(m Message, args []string) {
	target, ok := otherLogin(m, args)
	if !ok {
		b.reply(m, notAUsername)
		return
	}
	b.api("followage", func(ctx context.Context) {
		userID := m.User.ID
		if target != "" {
			u, err := b.tw.GetUserByLogin(ctx, target)
			if errors.Is(err, helix.ErrUserNotFound) {
				b.reply(m, "I couldn't find a user called "+target+".")
				return
			}
			if err != nil {
				log().Debugw("followage user lookup failed", "login", target, "err", err)
				return
			}
			userID = u.ID
		}
		since, following, err := b.tw.FollowedAt(ctx, userID)
		if err != nil {
			log().Debugw("followage lookup failed", "user", m.User.Name, "target", target, "err", err)
			return
		}
		dur := time.Since(since)
		switch {
		case target == "" && !following:
			b.reply(m, "you're not following the channel yet.")
		case target == "":
			b.reply(m, "you've been following for "+formatDuration(dur)+".")
		case !following:
			b.reply(m, deping(target)+" isn't following the channel.")
		default:
			b.reply(m, deping(target)+" has been following for "+formatDuration(dur)+".")
		}
	})
}

// formatDuration renders d like "1 year, 3 days" or "2 hours, 5 minutes".
func formatDuration(d time.Duration) string {
	totalMin := int64(d / time.Minute)
	if totalMin < 1 {
		return "less than a minute"
	}
	const minsPerDay = 60 * 24
	years := totalMin / (minsPerDay * 365)
	days := (totalMin / minsPerDay) % 365
	hours := (totalMin / 60) % 24
	mins := totalMin % 60

	var parts []string
	if years > 0 {
		parts = append(parts, plural(years, "year"))
	}
	if days > 0 {
		parts = append(parts, plural(days, "day"))
	}
	if hours > 0 && years == 0 {
		parts = append(parts, plural(hours, "hour"))
	}
	if mins > 0 && years == 0 && days == 0 {
		parts = append(parts, plural(mins, "minute"))
	}
	return strings.Join(parts, ", ")
}

func plural(n int64, unit string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", unit)
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// runJanitor bounds the per-user maps, which would otherwise grow by one entry
// per chatter for the life of the process.
func (b *Bot) runJanitor() {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-t.C:
			b.sweep(time.Now())
		}
	}
}

// sweep drops cooldowns past their window, expired duel challenges, and old
// follow checks (which then re-resolve).
func (b *Bot) sweep(now time.Time) {
	if b.ownSent != nil {
		b.ownSent.sweep(now, fixedWindow(ownEchoWindow))
	}
	b.lastCmd.sweep(now, fixedWindow(minCommandInterval))
	b.warnCD.sweep(now, fixedWindow(warnInterval))
	b.timedOut.sweep(now, fixedWindow(timeoutInterval))
	b.permits.sweep(now, fixedWindow(seconds(b.cfg.Filters.PermitSeconds)))
	b.gambleCD.sweep(now, fixedWindow(seconds(b.cfg.Gamble.CooldownSeconds)))
	b.duelCD.sweep(now, fixedWindow(seconds(b.cfg.Duel.CooldownSeconds)))
	b.customCD.sweep(now, func(name string) time.Duration {
		if cc, ok := b.customCommand(name); ok {
			return seconds(cc.CooldownSeconds)
		}
		return -1 // the command is gone
	})

	b.duelMu.Lock()
	for id, d := range b.duels {
		if now.After(d.expires) {
			delete(b.duels, id)
		}
	}
	b.duelMu.Unlock()

	b.followMu.Lock()
	for id, fc := range b.followChecked {
		if now.Sub(fc.when) > followRecheckTTL {
			delete(b.followChecked, id)
		}
	}
	b.followMu.Unlock()
}

func hasAnyBadge(badges map[string]int, names ...string) bool {
	for _, n := range names {
		if _, ok := badges[n]; ok {
			return true
		}
	}
	return false
}

// isPrivileged reports whether the chatter moderates the channel, and so may
// use the mod-only commands. A lead moderator's badge replaces the moderator
// badge rather than joining it.
func isPrivileged(badges map[string]int) bool {
	return hasAnyBadge(badges, "broadcaster", "moderator", "lead_moderator")
}

// isExempt reports whether the chat filters and the command cooldowns pass
// the chatter by: those who moderate the channel, and its VIPs.
func isExempt(badges map[string]int) bool {
	return isPrivileged(badges) || hasAnyBadge(badges, "vip")
}
