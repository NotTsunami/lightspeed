package bot

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/NotTsunami/lightspeed/internal/eventsub"
)

// HandleEvent is the entry point for every EventSub notification.
func (b *Bot) HandleEvent(ev eventsub.Event) {
	switch ev.Type {
	case "channel.chat.message":
		b.handleChat(ev)
	case "stream.online":
		b.SetLive(true)
	case "stream.offline":
		b.SetLive(false)
	case "channel.shared_chat.begin":
		b.SetSharedChat(true)
	case "channel.shared_chat.end":
		b.SetSharedChat(false)
	case "channel.chat.notification":
		b.handleNotice(ev)
	case "channel.follow":
		b.markFollowerChecked(ev.UserID)
		log().Infow("new follower", "user", ev.UserLogin)
		// Thanked once: Twitch has no unfollow event, so someone following again
		// (or toggling it to spam the alert) is already recorded as a follower.
		if was := b.store.SetFollower(ev.UserID, ev.UserLogin, true); !was && b.followAlertAllowed(time.Now()) {
			b.announce(b.cfg.Events.FollowMessage, "{user}", eventName(ev))
		}
	case "channel.raid":
		log().Infow("incoming raid", "from", ev.FromBroadcasterLogin, "viewers", ev.Viewers)
		b.announce(b.cfg.Events.RaidMessage,
			"{user}", raidName(ev),
			"{viewers}", strconv.Itoa(ev.Viewers))
		b.raidShoutout(ev)
	case "channel.channel_points_custom_reward_redemption.add":
		b.handleStimulus(ev)
	}
}

// handleNotice handles the subscription notices Twitch posts in chat, which
// the bot's own login can read. Notices from the other channels of a shared
// chat have their own "shared_chat_" types and are ignored.
func (b *Bot) handleNotice(ev eventsub.Event) {
	switch ev.NoticeType {
	case "sub":
		b.store.SetSub(ev.UserID, ev.UserLogin, true)
		log().Infow("new subscriber", "user", ev.UserLogin)
		b.announce(b.cfg.Events.SubMessage, "{user}", eventName(ev))
	case "resub":
		b.store.SetSub(ev.UserID, ev.UserLogin, true)
		log().Infow("resubscription", "user", ev.UserLogin, "months", ev.CumulativeMonths)
		b.announce(b.cfg.Events.ResubMessage,
			"{user}", eventName(ev),
			"{months}", strconv.Itoa(ev.CumulativeMonths))
	case "sub_gift":
		if ev.RecipientID != "" {
			b.store.SetSub(ev.RecipientID, ev.RecipientLogin, true)
		}
		// A gift from a batch is announced once for the batch, by its
		// community_sub_gift notice, not once per recipient.
		if ev.CommunityGiftID == "" {
			b.announceGift(ev, 1)
		}
	case "community_sub_gift":
		b.announceGift(ev, ev.Total)
	case "gift_paid_upgrade", "prime_paid_upgrade":
		// A gifted or Prime sub continued as a paid one.
		b.store.SetSub(ev.UserID, ev.UserLogin, true)
	}
}

func (b *Bot) announceGift(ev eventsub.Event, count int) {
	log().Infow("gifted subs", "user", gifterName(ev), "count", count)
	b.announce(b.cfg.Events.GiftSubMessage,
		"{user}", gifterName(ev),
		"{count}", strconv.Itoa(count))
}

// Follow announcements are rationed, so a wave of follow bots (whose names
// the attacker picks) can't flood chat through the bot.
const (
	followAlertBurst  = 5
	followAlertWindow = time.Minute
)

// followAlertAllowed reports whether another follow may be announced in the
// current window.
func (b *Bot) followAlertAllowed(now time.Time) bool {
	b.followMu.Lock()
	defer b.followMu.Unlock()
	if now.Sub(b.followWindow) >= followAlertWindow {
		b.followWindow, b.followAlerts = now, 0
	}
	b.followAlerts++
	if b.followAlerts == followAlertBurst+1 {
		log().Infow("more follows than usual; follow alerts are paused for the rest of this minute")
	}
	return b.followAlerts <= followAlertBurst
}

// Redemption statuses.
const (
	redemptionFulfilled = "FULFILLED"
	redemptionCanceled  = "CANCELED"
)

// handleStimulus grants the stimulus points to everyone in chat, announces it,
// and marks the redemption fulfilled. If the grant fails, the redemption is
// canceled, which refunds the viewer.
func (b *Bot) handleStimulus(ev eventsub.Event) {
	// The subscription already filters by reward; this is a safeguard.
	if b.stimulusReward == "" || ev.RewardID != b.stimulusReward {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		credited, err := b.grantAll(ctx, b.cfg.Stimulus.Points)
		if err != nil {
			log().Warnw("stimulus grant failed; refunding the redemption", "by", ev.UserLogin, "err", err)
			b.clearRedemption(ctx, ev, redemptionCanceled)
			return
		}

		msg := strings.NewReplacer(
			"{user}", eventName(ev),
			"{points}", strconv.FormatInt(b.cfg.Stimulus.Points, 10),
			"{channel}", b.cfg.Twitch.Channel,
		).Replace(b.cfg.Stimulus.Message)
		b.say(msg)

		log().Infow("stimulus applied", "by", ev.UserLogin, "credited", credited, "points", b.cfg.Stimulus.Points)
		b.clearRedemption(ctx, ev, redemptionFulfilled)
	}()
}

// clearRedemption sets the redemption's status. A failure is logged, not
// retried: the broadcaster can clear it from the dashboard.
func (b *Bot) clearRedemption(ctx context.Context, ev eventsub.Event, status string) {
	if b.redemptions == nil || ev.RedemptionID == "" {
		return
	}
	if err := b.redemptions.UpdateRedemption(ctx, ev.RewardID, ev.RedemptionID, status); err != nil {
		log().Warnw("could not update stimulus redemption status", "status", status, "err", err)
	}
}

// announce posts an event line with the given placeholder pairs plus
// {channel}. A blank template or disabled events posts nothing.
func (b *Bot) announce(tmpl string, pairs ...string) {
	if !b.cfg.Events.Enabled || strings.TrimSpace(tmpl) == "" {
		return
	}
	pairs = append(pairs, "{channel}", b.cfg.Twitch.Channel)
	b.say(strings.NewReplacer(pairs...).Replace(tmpl))
}

// eventName returns the subject's display name, login, or "someone".
func eventName(ev eventsub.Event) string {
	if ev.UserName != "" {
		return ev.UserName
	}
	if ev.UserLogin != "" {
		return ev.UserLogin
	}
	return "someone"
}

// gifterName names the gifter, or says it was anonymous.
func gifterName(ev eventsub.Event) string {
	if ev.Anonymous || (ev.UserName == "" && ev.UserLogin == "") {
		return "an anonymous gifter"
	}
	return eventName(ev)
}

func raidName(ev eventsub.Event) string {
	if ev.FromBroadcasterName != "" {
		return ev.FromBroadcasterName
	}
	if ev.FromBroadcasterLogin != "" {
		return ev.FromBroadcasterLogin
	}
	return "someone"
}

// followCheck is the last follow lookup for a user, used to rate-limit them.
type followCheck struct {
	when    time.Time
	success bool
}

const (
	// followRecheckTTL is how long a successful lookup is trusted.
	followRecheckTTL = 6 * time.Hour
	// followRetryBackoff spaces retries after a failure, so a persistent error
	// doesn't cost a Helix call per message.
	followRetryBackoff = 60 * time.Second
)

// resolveFollowerThrottled reports whether a lookup may run now, and records
// one as in flight if so.
func (b *Bot) resolveFollowerThrottled(userID string) bool {
	now := time.Now()
	b.followMu.Lock()
	defer b.followMu.Unlock()
	if fc, ok := b.followChecked[userID]; ok {
		ttl := followRecheckTTL
		if !fc.success {
			ttl = followRetryBackoff
		}
		if now.Sub(fc.when) < ttl {
			return false
		}
	}
	// Marked failed until the lookup returns, which blocks duplicates.
	b.followChecked[userID] = followCheck{when: now, success: false}
	return true
}

// resolveFollower looks up a chatter's follow status in the background,
// throttled per user.
func (b *Bot) resolveFollower(userID, login string) {
	if b.info == nil || userID == "" {
		return
	}
	if !b.resolveFollowerThrottled(userID) {
		return
	}

	b.apiJobs.Go("follower check", func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, isFollower, err := b.info.FollowAge(ctx, userID)
		if err != nil {
			// The failure marker stays, so retries wait out the backoff.
			log().Debugw("follower check failed", "user", login, "err", err)
			return
		}
		b.followMu.Lock()
		b.followChecked[userID] = followCheck{when: time.Now(), success: true}
		b.followMu.Unlock()
		// Record both outcomes: EventSub has no unfollow event.
		b.store.SetFollower(userID, login, isFollower)
	})
}

func (b *Bot) markFollowerChecked(userID string) {
	if userID == "" {
		return
	}
	b.followMu.Lock()
	b.followChecked[userID] = followCheck{when: time.Now(), success: true}
	b.followMu.Unlock()
}
