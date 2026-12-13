package bot

import (
	"context"
	"time"
)

// Twitch's chat limits for one account in one channel. An account that is the
// broadcaster, a moderator or a VIP there may send 100 messages per 30
// seconds. Any other may send 20, and no more than one per second. Going over
// gets the account's messages ignored for an hour, so the bot stays a little
// inside each limit.
const (
	sendLimitElevated = 90
	sendLimitRegular  = 18
	sendWindow        = 30 * time.Second
	sendGapRegular    = 1200 * time.Millisecond
)

// noteOwnBadges records the bot's standing from the badges on one of its own
// chat messages, so a demotion (or a missing /mod) slows the sender down.
func (b *Bot) noteOwnBadges(badges map[string]int) {
	elevated := b.botID == b.broadcasterID ||
		hasAnyBadge(badges, "broadcaster", "moderator", "lead_moderator", "vip")
	if b.elevated.Swap(elevated) != elevated {
		if elevated {
			log().Infow("bot is a moderator or VIP; sending at up to 100 messages per 30 seconds")
		} else {
			log().Warnw("bot is not a moderator or VIP in the channel; sending at up to 20 messages per 30 seconds, one per second")
		}
	}
}

// pacer spaces outbound chat. It remembers when the recent messages went out,
// so the count in any 30 seconds is exact; a token bucket would allow a full
// bucket plus its refill, twice the limit. It is not safe for concurrent use.
type pacer struct {
	sent []time.Time // sends within the last sendWindow, oldest first
}

// reserve claims the next send and returns how long to wait before making it.
func (p *pacer) reserve(now time.Time, elevated bool) time.Duration {
	limit := sendLimitRegular
	if elevated {
		limit = sendLimitElevated
	}
	at := now
	// With limit sends on record, the oldest of the last limit must be out of
	// the window first. After a demotion that also waits out the larger budget.
	if n := len(p.sent); n >= limit {
		if free := p.sent[n-limit].Add(sendWindow); free.After(at) {
			at = free
		}
	}
	if n := len(p.sent); n > 0 && !elevated {
		if free := p.sent[n-1].Add(sendGapRegular); free.After(at) {
			at = free
		}
	}
	old := 0
	for old < len(p.sent) && at.Sub(p.sent[old]) >= sendWindow {
		old++
	}
	p.sent = append(p.sent[old:], at)
	return at.Sub(now)
}

// runSender sends queued chat, paced to Twitch's limits. It is the only sender.
func (b *Bot) runSender() {
	var p pacer
	for {
		select {
		case <-b.ctx.Done():
			return
		case msg := <-b.outbound:
			if wait := p.reserve(time.Now(), b.elevated.Load()); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-b.ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			b.send(msg)
		}
	}
}

func (b *Bot) send(text string) {
	if b.ownSent != nil {
		// Before sending: the event can arrive ahead of the API's reply.
		b.ownSent.mark(ownKey(text), time.Now())
	}
	ctx, cancel := context.WithTimeout(b.ctx, 10*time.Second)
	defer cancel()
	if err := b.tw.SendChatMessage(ctx, text); err != nil && b.ctx.Err() == nil {
		log().Warnw("could not send chat message", "err", err, "text", truncate(text, 80))
	}
}
