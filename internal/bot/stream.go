package bot

import (
	"context"
	"time"
)

// syncStreamState reads the live and shared-chat state from Helix. If the live
// check fails, the stream is assumed live so viewers keep earning.
func (b *Bot) syncStreamState() {
	ctx, cancel := context.WithTimeout(b.ctx, apiTimeout)
	defer cancel()
	_, live, err := b.tw.StreamStartedAt(ctx)
	if err != nil {
		log().Warnw("could not check whether the stream is live; assuming it is", "err", err)
		live = true
	}
	b.SetLive(live)
	if !live {
		log().Infow("stream is offline; timers and point awards wait for it to go live")
	}
	if b.cfg.Twitch.IgnoreSharedChat {
		if active, err := b.tw.SharedChatActive(ctx); err == nil {
			b.SetSharedChat(active)
		} else {
			log().Debugw("could not check shared chat state", "err", err)
		}
	}
}

// streamCheckInterval is how often the live state is re-read.
const streamCheckInterval = 3 * time.Minute

// watchStreamState re-checks the live state, catching stream.online/offline
// events missed while EventSub was down.
func (b *Bot) watchStreamState() {
	t := time.NewTicker(streamCheckInterval)
	defer t.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(b.ctx, apiTimeout)
			_, live, err := b.tw.StreamStartedAt(ctx)
			cancel()
			if err == nil {
				b.SetLive(live)
			}
		}
	}
}

// pollChatters marks everyone in chat active, so lurkers earn too. It polls at
// the loyalty interval, at most a minute apart, starting immediately.
func (b *Bot) pollChatters() {
	failing := false
	b.markChatters(&failing)
	t := time.NewTicker(min(seconds(b.cfg.Loyalty.IntervalSeconds), time.Minute))
	defer t.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-t.C:
			b.markChatters(&failing)
		}
	}
}

// markChatters does one chatter poll. failing carries whether the last poll
// failed, so an outage is logged once rather than every poll.
func (b *Bot) markChatters(failing *bool) {
	if !b.loyalty.Earning() {
		return // nobody earns while offline
	}
	ctx, cancel := context.WithTimeout(b.ctx, apiTimeout)
	defer cancel()
	chatters, err := b.tw.Chatters(ctx)
	if err != nil {
		if b.ctx.Err() == nil && !*failing {
			log().Warnw("could not list chatters; lurkers won't earn points until this recovers (the bot must be a moderator)", "err", err)
			*failing = true
		}
		return
	}
	if *failing {
		log().Infow("chatter list available again")
		*failing = false
	}
	for _, u := range chatters {
		b.loyalty.MarkActive(u.ID, u.Login)
	}
	log().Debugw("marked chatters active", "count", len(chatters))
}
