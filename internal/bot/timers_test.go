package bot

import (
	"testing"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
)

// TestTimerWaitsForLiveChat: a timer posts only while live, and only when
// chat has moved since its last post.
func TestTimerWaitsForLiveChat(t *testing.T) {
	b, _, _ := newBot(t, nil)
	tm := &timer{TimerConfig: config.TimerConfig{Name: "socials", IntervalSeconds: 600, Message: "follow the socials"}}
	chat := func(n int) {
		for range n {
			b.HandleEvent(chatEvent("7", "viewer", "hello", nil))
		}
	}

	chat(3)
	b.tick(tm)
	if got := queued(b); len(got) != 0 {
		t.Fatalf("posted while offline: %q", got)
	}

	b.SetLive(true)
	b.tick(tm)
	if got := queued(b); len(got) != 1 || got[0] != "follow the socials" {
		t.Fatalf("live with chat: queued %q, want the timer's message", got)
	}

	// Nobody has spoken since: the timer would be talking to itself.
	b.tick(tm)
	b.tick(tm)
	if got := queued(b); len(got) != 0 {
		t.Fatalf("posted again into a silent chat: %q", got)
	}

	chat(1)
	b.tick(tm)
	if got := queued(b); len(got) != 1 {
		t.Fatalf("after one new line: queued %q, want one post", got)
	}

	// The bot's own lines don't count as chat.
	b.HandleEvent(chatEvent(testBotID, "lightspeedbot", "follow the socials", nil))
	b.tick(tm)
	if got := queued(b); len(got) != 0 {
		t.Fatalf("the bot's own message woke the timer: %q", got)
	}
}

func TestTimerMinChatLines(t *testing.T) {
	b, _, _ := newBot(t, nil)
	b.SetLive(true)
	tm := &timer{TimerConfig: config.TimerConfig{IntervalSeconds: 600, Message: "hi", MinChatLines: 5}}

	for i := range 4 {
		b.HandleEvent(chatEvent("7", "viewer", "hello", nil))
		b.tick(tm)
		if got := queued(b); len(got) != 0 {
			t.Fatalf("posted after %d of 5 lines: %q", i+1, got)
		}
	}
	b.HandleEvent(chatEvent("7", "viewer", "hello", nil))
	b.tick(tm)
	if got := queued(b); len(got) != 1 {
		t.Fatalf("after 5 lines: queued %q, want one post", got)
	}
}

// TestTimersAreStaggered: timers sharing an interval are spread across it.
func TestTimersAreStaggered(t *testing.T) {
	cfg := config.TimerConfig{IntervalSeconds: 600}
	for i, want := range []time.Duration{0, 200 * time.Second, 400 * time.Second} {
		if got := timerOffset(cfg, i, 3); got != want {
			t.Errorf("timer %d of 3 starts after %v, want %v", i, got, want)
		}
	}
}
