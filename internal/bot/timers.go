package bot

import (
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
)

// timer is a recurring message and the chat-line count when it last posted.
type timer struct {
	config.TimerConfig
	postedAt int64
}

// tick posts the timer's message if the stream is live, no shared-chat
// session is being ignored, and enough chat has arrived since its last post.
// At least one line always must: a timer that answers only itself is spam.
func (b *Bot) tick(t *timer) {
	lines := b.chatLines.Load()
	if !b.Live() || b.quiet() || lines-t.postedAt < int64(max(t.MinChatLines, 1)) {
		return
	}
	t.postedAt = lines
	b.say(t.Message)
}

// timerOffset delays timer i of n by that fraction of its interval, so timers
// sharing an interval post spread across it instead of all at once.
func timerOffset(t config.TimerConfig, i, n int) time.Duration {
	return seconds(t.IntervalSeconds) * time.Duration(i) / time.Duration(n)
}

// runTimer ticks one timer on its interval, starting after offset.
func (b *Bot) runTimer(cfg config.TimerConfig, offset time.Duration) {
	select {
	case <-b.ctx.Done():
		return
	case <-time.After(offset):
	}
	t := &timer{TimerConfig: cfg}
	ticker := time.NewTicker(seconds(cfg.IntervalSeconds))
	defer ticker.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-ticker.C:
			b.tick(t)
		}
	}
}
