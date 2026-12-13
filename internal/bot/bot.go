// Package bot runs the chat pipeline: filters, the command router, loyalty
// presence, and a rate-limited reply queue.
package bot

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/filters"
	"github.com/NotTsunami/lightspeed/internal/loyalty"
	"github.com/NotTsunami/lightspeed/internal/store"
)

func log() *zap.SugaredLogger { return zap.S().Named("bot") }

// Moderator deletes messages and times users out. Optional.
type Moderator interface {
	Delete(ctx context.Context, messageID string) error
	Timeout(ctx context.Context, userID string, seconds int, reason string) error
}

// ChannelInfo answers !uptime and !followage and feeds the follower bonus.
// Optional; without it those commands stay silent.
type ChannelInfo interface {
	Uptime(ctx context.Context) (dur time.Duration, live bool, err error)
	FollowAge(ctx context.Context, userID string) (dur time.Duration, following bool, err error)
	UserID(ctx context.Context, login string) (id string, found bool, err error)
}

// ChatterLister lists everyone in chat, lurkers included. Optional.
type ChatterLister interface {
	Chatters(ctx context.Context) ([]Chatter, error)
}

// Chatter is a viewer present in chat.
type Chatter struct {
	ID    string
	Login string
}

// RedemptionManager marks channel-point redemptions fulfilled or canceled.
// Only the app that created a reward may do so.
type RedemptionManager interface {
	UpdateRedemption(ctx context.Context, rewardID, redemptionID, status string) error
}

// Bot is the running chatbot.
type Bot struct {
	cfg       *config.Config
	chat      ChatSender
	store     *store.Store
	filters   *filters.Engine
	loyalty   *loyalty.Manager
	mod       Moderator
	info      ChannelInfo
	chatters  ChatterLister
	shoutouts Shoutouts

	broadcasterID string
	botID         string // the bot's own messages are ignored

	live       atomic.Bool
	sharedChat atomic.Bool
	// elevated is whether the bot is the broadcaster, a moderator or a VIP,
	// which sets its chat rate limit.
	elevated atomic.Bool

	// Set by SetStimulus; an empty stimulusReward ignores redemptions.
	redemptions    RedemptionManager
	stimulusReward string

	custom map[string]config.CustomCommand // by name

	outbound chan string // drained by runSender

	lastCmd  *cooldowns // per user, any command
	gambleCD *cooldowns // per user
	duelCD   *cooldowns // per challenger
	customCD *cooldowns // per custom command
	warnCD   *cooldowns // per user, filter warnings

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

	// Bounded background work, so chat spam can't pile it up.
	dbJobs  *limiter
	apiJobs *limiter

	lbMu   sync.Mutex
	lbLine string
	lbAt   time.Time
}

// Deps are the Bot's collaborators. Only Chat is required.
type Deps struct {
	Chat      ChatSender
	Moderator Moderator
	Info      ChannelInfo
	Chatters  ChatterLister
	Shoutouts Shoutouts

	BroadcasterID string
	BotID         string
}

// New constructs a Bot. Call Run, then feed events to HandleEvent.
func New(cfg *config.Config, st *store.Store, fe *filters.Engine, lm *loyalty.Manager, d Deps) *Bot {
	b := &Bot{
		cfg:           cfg,
		chat:          d.Chat,
		store:         st,
		filters:       fe,
		loyalty:       lm,
		mod:           d.Moderator,
		info:          d.Info,
		chatters:      d.Chatters,
		shoutouts:     d.Shoutouts,
		broadcasterID: d.BroadcasterID,
		botID:         d.BotID,
		custom:        customByName(cfg.Commands.Custom),
		outbound:      make(chan string, 256),
		lastCmd:       newCooldowns(),
		gambleCD:      newCooldowns(),
		duelCD:        newCooldowns(),
		customCD:      newCooldowns(),
		warnCD:        newCooldowns(),
		duels:         make(map[string]*pendingDuel),
		followChecked: make(map[string]followCheck),
		dbJobs:        newLimiter("database", 4, 64),
		apiJobs:       newLimiter("helix", 8, 128),
	}
	if d.BotID != "" && d.BotID == d.BroadcasterID {
		b.ownSent = newCooldowns()
		b.elevated.Store(true)
	}
	if lm != nil {
		lm.SetLiveCheck(b.Live)
	}
	return b
}

func customByName(cmds []config.CustomCommand) map[string]config.CustomCommand {
	m := make(map[string]config.CustomCommand, len(cmds))
	for _, cc := range cmds {
		m[cc.Name] = cc
	}
	return m
}

// SetStimulus enables the stimulus redeem for rewardID. Call it once at startup,
// before EventSub delivers events.
func (b *Bot) SetStimulus(rewardID string, rm RedemptionManager) {
	b.stimulusReward = rewardID
	b.redemptions = rm
}

// Run sends queued chat and runs the janitor until ctx is cancelled.
func (b *Bot) Run(ctx context.Context) error {
	go b.runJanitor(ctx)
	b.runSender(ctx)
	return nil
}

// Twitch allows 100 messages per 30 seconds from an account that is the
// broadcaster, a moderator or a VIP in the channel, and 20 from any other;
// going over risks an account-wide send block. The buckets stay under those.
const (
	sendBurstElevated = 90
	sendBurstRegular  = 18
	sendWindow        = 30 * time.Second
)

// sendBurst is the bucket size for the bot's current standing in the channel.
// Until the bot's own messages show a moderator or VIP badge, it assumes none.
func (b *Bot) sendBurst() int {
	if b.elevated.Load() {
		return sendBurstElevated
	}
	return sendBurstRegular
}

// noteOwnBadges records the bot's standing from the badges on one of its own
// chat messages, so a demotion (or a missing /mod) slows the sender down.
func (b *Bot) noteOwnBadges(badges map[string]int) {
	elevated := b.botID == b.broadcasterID ||
		hasAnyBadge(badges, "broadcaster", "moderator", "lead_moderator", "vip")
	if b.elevated.Swap(elevated) != elevated {
		if elevated {
			log().Infow("bot is a moderator or VIP; sending at up to 100 messages per 30 seconds")
		} else {
			log().Warnw("bot is not a moderator or VIP in the channel; sending at up to 20 messages per 30 seconds")
		}
	}
}

// runSender paces outbound chat through a token bucket. It is the only sender,
// so the bucket needs no lock.
func (b *Bot) runSender(ctx context.Context) {
	burst := b.sendBurst()
	perToken := sendWindow / time.Duration(burst)
	tokens := float64(burst)
	last := time.Now()

	refill := func() {
		now := time.Now()
		if nb := b.sendBurst(); nb != burst {
			// Rescale what is left so a demotion can't spend the larger budget.
			tokens = tokens * float64(nb) / float64(burst)
			burst, perToken = nb, sendWindow/time.Duration(nb)
		}
		tokens += now.Sub(last).Seconds() / perToken.Seconds()
		if tokens > float64(burst) {
			tokens = float64(burst)
		}
		last = now
	}

	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-b.outbound:
			refill()
			if tokens < 1 {
				wait := time.Duration((1 - tokens) * float64(perToken))
				timer := time.NewTimer(wait)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				refill()
			}
			tokens--
			b.send(ctx, msg)
		}
	}
}

func (b *Bot) send(ctx context.Context, text string) {
	if b.chat == nil {
		return
	}
	if b.ownSent != nil {
		// Before sending: the event can arrive ahead of the API's reply.
		b.ownSent.mark(ownKey(text), time.Now())
	}
	sendCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := b.chat.SendChatMessage(sendCtx, text); err != nil && ctx.Err() == nil {
		log().Warnw("could not send chat message", "err", err, "text", truncate(text, 80))
	}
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
		b.loyalty.MarkActive(m.User.ID, m.User.Name)
		b.store.MarkSeen(m.User.ID, m.User.Name, isSub)
		b.resolveFollower(m.User.ID, m.User.Name)
	}
	if shared {
		return
	}

	if !isPrivileged(m.User.Badges) {
		if res := b.filters.Check(m.Message); res.Blocked {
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
	if !isPrivileged(m.User.Badges) && !b.lastCmd.try(m.User.ID, minCommandInterval, time.Now()) {
		return
	}
	b.dispatch(m, cmd, args)
}

// minCommandInterval spaces any two commands from one user.
const minCommandInterval = time.Second

// warnInterval spaces filter warnings to one user. Filtering runs before the
// command throttle, so without it one spammer could use up the send budget.
const warnInterval = 30 * time.Second

func (b *Bot) applyModeration(m Message, res filters.Result) {
	log().Infow("filter blocked message", "user", m.User.Name, "reason", res.Reason, "action", res.Action)
	switch res.Action {
	case filters.ActionWarn:
		if b.warnCD.try(m.User.ID, warnInterval, time.Now()) {
			b.reply(m, "watch your language.")
		}
	// Helix calls run async: messages are handled one at a time.
	case filters.ActionTimeout:
		go b.moderate("timeout", m.User.Name, func(ctx context.Context) error {
			return b.mod.Timeout(ctx, m.User.ID, res.TimeoutSeconds, res.Reason)
		})
	case filters.ActionDelete:
		go b.moderate("delete", m.User.Name, func(ctx context.Context) error {
			return b.mod.Delete(ctx, m.ID)
		})
	}
}

// moderate runs a moderation call and logs a failure, usually a 403 because
// the bot isn't a moderator.
func (b *Bot) moderate(action, user string, call func(context.Context) error) {
	if b.mod == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := call(ctx); err != nil {
		log().Warnw("moderation action failed (is the bot a moderator in the channel?)", "action", action, "user", user, "err", err)
	}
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
	if b.info == nil {
		return
	}
	b.apiJobs.Go("uptime", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		dur, live, err := b.info.Uptime(ctx)
		if err != nil {
			log().Debugw("uptime lookup failed", "err", err)
			return
		}
		if !live {
			b.say(b.cfg.Twitch.Channel + " is offline.")
			return
		}
		b.reply(m, "the stream has been live for "+formatDuration(dur)+".")
	})
}

// cmdFollowage handles `!followage [@user]`. The target is looked up through
// Helix, so it works for anyone, not only chatters the bot has seen.
func (b *Bot) cmdFollowage(m Message, args []string) {
	if b.info == nil {
		return
	}
	target, ok := otherLogin(m, args)
	if !ok {
		b.reply(m, notAUsername)
		return
	}
	b.apiJobs.Go("followage", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		userID := m.User.ID
		if target != "" {
			id, found, err := b.info.UserID(ctx, target)
			if err != nil {
				log().Debugw("followage user lookup failed", "login", target, "err", err)
				return
			}
			if !found {
				b.reply(m, "I couldn't find a user called "+target+".")
				return
			}
			userID = id
		}
		dur, following, err := b.info.FollowAge(ctx, userID)
		if err != nil {
			log().Debugw("followage lookup failed", "user", m.User.Name, "target", target, "err", err)
			return
		}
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
func (b *Bot) runJanitor(ctx context.Context) {
	t := time.NewTicker(5 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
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
	b.gambleCD.sweep(now, fixedWindow(seconds(b.cfg.Gamble.CooldownSeconds)))
	b.duelCD.sweep(now, fixedWindow(seconds(b.cfg.Duel.CooldownSeconds)))
	b.customCD.sweep(now, func(name string) time.Duration {
		if cc, ok := b.custom[name]; ok {
			return seconds(cc.CooldownSeconds)
		}
		return -1 // no longer configured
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

// isPrivileged reports whether the chatter moderates the channel. A lead
// moderator's badge replaces the moderator badge rather than joining it.
func isPrivileged(badges map[string]int) bool {
	return hasAnyBadge(badges, "broadcaster", "moderator", "lead_moderator")
}
