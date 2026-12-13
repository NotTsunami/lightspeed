package bot

import (
	"testing"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
)

// sendTimes reserves n sends back to back from start and returns when each
// would go out.
func sendTimes(p *pacer, start time.Time, n int, elevated bool) []time.Time {
	now := start
	times := make([]time.Time, n)
	for i := range times {
		now = now.Add(p.reserve(now, elevated))
		times[i] = now
	}
	return times
}

// TestPacerRegularAccount: an account without standing in the channel sends
// no more than one message a second and no more than 20 in any 30 seconds.
func TestPacerRegularAccount(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	times := sendTimes(&pacer{}, start, 60, false)

	if times[0] != start {
		t.Fatalf("the first message waited %v", times[0].Sub(start))
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < time.Second {
			t.Fatalf("messages %d and %d are %v apart, under Twitch's one per second", i-1, i, gap)
		}
	}
	for i, from := range times {
		in := 0
		for _, at := range times[i:] {
			if at.Sub(from) < sendWindow {
				in++
			}
		}
		if in > 20 {
			t.Fatalf("%d messages within 30 seconds of message %d, over Twitch's 20", in, i)
		}
	}
}

// TestPacerElevatedAccount: a broadcaster, moderator or VIP bursts freely but
// stays under 100 in any 30 seconds.
func TestPacerElevatedAccount(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	times := sendTimes(&pacer{}, start, 300, true)

	if last := times[sendLimitElevated-1]; last != start {
		t.Fatalf("the first %d messages should go out at once; the last waited %v", sendLimitElevated, last.Sub(start))
	}
	for i, from := range times {
		in := 0
		for _, at := range times[i:] {
			if at.Sub(from) < sendWindow {
				in++
			}
		}
		if in > 100 {
			t.Fatalf("%d messages within 30 seconds of message %d, over Twitch's 100", in, i)
		}
	}
}

// TestPacerDemotion: losing standing mid-stream can't spend what is left of
// the larger budget.
func TestPacerDemotion(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	p := &pacer{}
	sendTimes(p, start, 10, true) // well inside the larger budget

	times := sendTimes(p, start, 40, false)
	in := 10 // the ones sent before the demotion count too
	for _, at := range times {
		if at.Sub(start) < sendWindow {
			in++
		}
	}
	if in > 20 {
		t.Fatalf("%d messages in the 30 seconds after a demotion, over Twitch's 20", in)
	}
	for i := 1; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < time.Second {
			t.Fatalf("after a demotion, messages %d and %d are %v apart", i-1, i, gap)
		}
	}
}

// TestPacerIdleRefill: a quiet spell restores the whole budget, and no more.
func TestPacerIdleRefill(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	p := &pacer{}
	sendTimes(p, start, sendLimitElevated, true)

	later := start.Add(time.Hour)
	times := sendTimes(p, later, sendLimitElevated+1, true)
	if times[sendLimitElevated-1] != later {
		t.Fatal("an hour idle should restore the whole budget")
	}
	if times[sendLimitElevated] == later {
		t.Fatal("more than the budget went out at once")
	}
}

// The bot's own messages set its standing, and so its chat rate limit.
func TestSendRateFollowsOwnBadges(t *testing.T) {
	b, _, _ := newBot(t, nil)
	if b.elevated.Load() {
		t.Fatal("before any own message, the bot should assume no standing")
	}
	b.handleChat(chatEvent(testBotID, "bot", "hi", map[string]int{"moderator": 1}))
	if !b.elevated.Load() {
		t.Fatal("a moderator badge on its own message should raise the limit")
	}
	ev := chatEvent(testBotID, "bot", "hi", nil)
	ev.SourceBroadcasterID = "555" // shared chat from another channel: ignored
	b.handleChat(ev)
	if !b.elevated.Load() {
		t.Fatal("a foreign shared-chat line should not change the bot's standing")
	}
	b.handleChat(chatEvent(testBotID, "bot", "hi", nil))
	if b.elevated.Load() {
		t.Fatal("losing the badge should lower the limit")
	}

	owner, _, _ := newBotAs(t, Account{ID: testChannelID, Login: "streamer"}, nil)
	if !owner.elevated.Load() {
		t.Fatal("the channel owner's account always has the higher limit")
	}
}

// TestSenderDeliversQueuedChat: the sender takes lines off the queue and posts
// them in order.
func TestSenderDeliversQueuedChat(t *testing.T) {
	b, _, tw, stop := newStoppableBot(t, Account{ID: testChannelID, Login: "streamer"}, func(c *config.Config) {
		c.Loyalty.Enabled = false
	})
	returned := make(chan struct{})
	go func() {
		b.Run(untilCancelled)
		close(returned)
	}()
	b.say("one")
	b.say("two")
	eventually(t, "both lines to be sent", func() bool { return len(tw.sentLines()) == 2 })
	if got := tw.sentLines(); got[0] != "one" || got[1] != "two" {
		t.Fatalf("sent %q, want one then two", got)
	}
	stop()
	<-returned
}
