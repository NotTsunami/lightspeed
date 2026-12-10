package bot

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/NotTsunami/lightspeed/internal/eventsub"
	"github.com/NotTsunami/lightspeed/internal/store"
)

// Message is one chat message.
type Message struct {
	ID      string
	RoomID  string // the channel's user ID
	Message string
	User    User
	// SourceRoomID is set for messages from another shared-chat channel.
	SourceRoomID string
}

// User is a message's author.
type User struct {
	ID          string
	Name        string // login
	DisplayName string
	Badges      map[string]int // set -> version
}

// ChatSender posts a message to the channel's chat.
type ChatSender interface {
	SendChatMessage(ctx context.Context, text string) error
}

// handleChat runs a channel.chat.message event through the pipeline.
func (b *Bot) handleChat(ev eventsub.Event) {
	// EventSub also delivers the bot's own messages, whose badges show its
	// standing in the channel (and so its rate limit). A shared-chat message
	// sent from another channel is skipped.
	if ev.UserID != "" && ev.UserID == b.botID &&
		(ev.SourceBroadcasterID == "" || ev.SourceBroadcasterID == b.broadcasterID) {
		b.noteOwnBadges(ev.Badges)
	}
	if ev.UserID == "" || (ev.UserID == b.botID && b.isOwnMessage(ev.Message)) {
		return
	}
	room := ev.BroadcasterID
	if room == "" {
		room = b.broadcasterID
	}
	b.safeOnMessage(Message{
		ID:      ev.MessageID,
		RoomID:  room,
		Message: ev.Message,
		User: User{
			ID:          ev.UserID,
			Name:        ev.UserLogin,
			DisplayName: ev.UserName,
			Badges:      ev.Badges,
		},
		SourceRoomID: ev.SourceBroadcasterID,
	})
}

// SetLive records whether the stream is live, which pauses timers and awards.
func (b *Bot) SetLive(live bool) {
	if b.live.Swap(live) == live {
		return
	}
	if live {
		log().Infow("stream is live; timers and point awards are running")
	} else if b.cfg.Loyalty.EarnWhileOffline {
		log().Infow("stream is offline; timers paused")
	} else {
		log().Infow("stream is offline; timers and point awards paused")
	}
}

// Live reports whether the stream is live.
func (b *Bot) Live() bool { return b.live.Load() }

// SetSharedChat records whether a shared-chat session is active.
func (b *Bot) SetSharedChat(active bool) {
	if b.sharedChat.Swap(active) != active {
		log().Infow("shared chat session changed", "active", active)
	}
}

// ShoutoutTarget describes the channel being shouted out.
type ShoutoutTarget struct {
	ID, Login, Name string
	Game, Title     string // current or last
}

// Shoutouts looks up channels and fires Twitch's native shoutout.
type Shoutouts interface {
	Lookup(ctx context.Context, login string) (ShoutoutTarget, error)
	Shoutout(ctx context.Context, toID string) error
}

// cmdShoutout handles `!so <@user>`.
func (b *Bot) cmdShoutout(m Message, args []string) {
	if b.shoutouts == nil {
		return
	}
	if len(args) == 0 {
		b.reply(m, "usage: so <@user>")
		return
	}
	login := loginArg(args[0])
	if login == "" {
		b.reply(m, notAUsername)
		return
	}
	b.apiJobs.Go("shoutout", func() { b.shoutout(login, func(text string) { b.reply(m, text) }) })
}

// shoutout posts the shoutout line and, when enabled and live, fires Twitch's
// card. onFail, if set, reports a failed lookup.
func (b *Bot) shoutout(login string, onFail func(string)) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t, err := b.shoutouts.Lookup(ctx, login)
	if err != nil {
		log().Warnw("shoutout lookup failed", "login", login, "err", err)
		if onFail != nil {
			onFail("I couldn't find a channel called " + login + ".")
		}
		return
	}
	game := t.Game
	if game == "" {
		game = "something great"
	}
	name := t.Name
	if name == "" {
		name = t.Login
	}
	b.say(strings.NewReplacer(
		"{user}", name,
		"{login}", t.Login,
		"{game}", game,
		"{title}", t.Title,
		"{channel}", b.cfg.Twitch.Channel,
	).Replace(b.cfg.Shoutout.Message))

	if !b.cfg.Shoutout.Native {
		return
	}
	if !b.Live() {
		log().Debugw("native shoutout skipped: stream is offline", "login", t.Login)
		return
	}
	if err := b.shoutouts.Shoutout(ctx, t.ID); err != nil {
		// Usually Twitch's shoutout cooldown.
		log().Infow("native shoutout not sent (Twitch cooldown, or the bot isn't a moderator)", "login", t.Login, "err", err)
		return
	}
	log().Infow("shoutout sent", "to", t.Login)
}

// raidShoutout shouts out a raider when configured.
func (b *Bot) raidShoutout(ev eventsub.Event) {
	sc := b.cfg.Shoutout
	if !sc.Enabled || !sc.AutoOnRaid || b.shoutouts == nil || ev.FromBroadcasterLogin == "" {
		return
	}
	if ev.Viewers < sc.MinRaidViewers {
		return
	}
	b.apiJobs.Go("raid shoutout", func() { b.shoutout(ev.FromBroadcasterLogin, nil) })
}

// cmdStats handles `!stats [@user]`.
func (b *Bot) cmdStats(m Message, args []string) {
	target, ok := otherLogin(m, args)
	if !ok {
		b.reply(m, notAUsername)
		return
	}
	cur := b.cfg.Loyalty.CurrencyName
	if target == "" {
		// MarkSeen just loaded the caller, so this is a cache hit.
		st := b.store.Get(m.User.ID, m.User.Name).Gamble
		if st.Bets == 0 {
			b.reply(m, "you haven't gambled yet.")
			return
		}
		b.reply(m, "your gamble record: "+formatGambleStats(st, cur))
		return
	}
	// GetByLogin hits SQLite, so this runs off the chat pipeline.
	b.dbJobs.Go("stats", func() {
		u, ok := b.store.GetByLogin(target)
		if !ok {
			b.reply(m, "I don't know @"+target+" yet. They need to chat first.")
			return
		}
		if u.Gamble.Bets == 0 {
			b.reply(m, deping(u.Login)+" hasn't gambled yet.")
			return
		}
		b.reply(m, deping(u.Login)+"'s gamble record: "+formatGambleStats(u.Gamble, cur))
	})
}

// otherLogin returns the login an optional "[@user]" names, or "" when it is
// absent or the caller. ok is false when the argument can't be a login.
func otherLogin(m Message, args []string) (login string, ok bool) {
	if len(args) == 0 {
		return "", true
	}
	login = loginArg(args[0])
	if login == m.User.Name {
		return "", true
	}
	return login, login != ""
}

// cmdWatchtime handles `!watchtime [@user]`.
func (b *Bot) cmdWatchtime(m Message, args []string) {
	target, ok := otherLogin(m, args)
	if !ok {
		b.reply(m, notAUsername)
		return
	}
	if target == "" {
		// MarkSeen just loaded the caller, so this is a cache hit.
		secs := b.store.Get(m.User.ID, m.User.Name).WatchSeconds
		if secs <= 0 {
			b.reply(m, "you haven't been credited any watch time yet.")
			return
		}
		b.reply(m, "you've watched for "+formatDuration(seconds64(secs))+".")
		return
	}
	// GetByLogin hits SQLite, so this runs off the chat pipeline.
	b.dbJobs.Go("watchtime", func() {
		u, ok := b.store.GetByLogin(target)
		if !ok {
			b.reply(m, "I don't know @"+target+" yet. They need to chat first.")
			return
		}
		if u.WatchSeconds <= 0 {
			b.reply(m, deping(u.Login)+" hasn't been credited any watch time yet.")
			return
		}
		b.reply(m, deping(u.Login)+" has watched for "+formatDuration(seconds64(u.WatchSeconds))+".")
	})
}

func seconds64(n int64) time.Duration { return time.Duration(n) * time.Second }

// formatGambleStats renders a gamble record with at least one bet as one chat
// line.
func formatGambleStats(st store.GambleStats, currency string) string {
	parts := []string{
		fmt.Sprintf("🎲 %s %s", commafy(st.Bets), pluralWord(st.Bets, "bet")),
		fmt.Sprintf("%sW–%sL (%d%%)", commafy(st.Wins), commafy(st.Bets-st.Wins), st.Wins*100/st.Bets),
		fmt.Sprintf("net %s %s", signed(st.Net), currency),
	}
	if st.BiggestWin > 0 {
		parts = append(parts, "best win +"+commafy(st.BiggestWin))
	}
	if st.BiggestLoss > 0 {
		parts = append(parts, "worst loss -"+commafy(st.BiggestLoss))
	}
	switch {
	case st.Streak >= 2:
		parts = append(parts, fmt.Sprintf("🔥 %d-win streak", st.Streak))
	case st.Streak <= -2:
		parts = append(parts, fmt.Sprintf("🥶 %d-loss streak", -st.Streak))
	}
	return strings.Join(parts, " · ")
}

func pluralWord(n int64, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// signed formats n with an explicit sign and thousands separators.
func signed(n int64) string {
	if n >= 0 {
		return "+" + commafy(n)
	}
	return "-" + commafy(-n)
}

// commafy adds thousands separators to a non-negative integer.
func commafy(n int64) string {
	s := strconv.FormatInt(n, 10)
	if n < 0 || len(s) <= 3 {
		return s
	}
	var b strings.Builder
	head := len(s) % 3
	if head > 0 {
		b.WriteString(s[:head])
	}
	for i := head; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}
