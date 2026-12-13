package bot

import (
	"fmt"
	"testing"

	"github.com/NotTsunami/lightspeed/internal/config"
)

func filtersWith(action string) func(*config.Config) {
	return func(c *config.Config) {
		c.Filters = config.FiltersConfig{Enabled: true, ProfanityAction: action, TimeoutSeconds: 600, BlockedWords: []string{"badword"}}
	}
}

// spam sends n distinct blocked messages from one chatter.
func spam(b *Bot, userID, login string, n int) {
	for i := range n {
		ev := chatEvent(userID, login, "badword", nil)
		ev.MessageID = fmt.Sprint(login, "-", i)
		b.HandleEvent(ev)
	}
}

func TestDeleteActionRemovesEachMessage(t *testing.T) {
	b, _, tw := newBot(t, filtersWith("delete"))
	spam(b, "7", "spammer", 3)
	eventually(t, "three deletions", func() bool { return len(tw.deletedIDs()) == 3 })
	if len(tw.timeoutCalls()) != 0 {
		t.Fatal("the delete action also timed the chatter out")
	}
	if got := queued(b); len(got) != 0 {
		t.Fatalf("the delete action spoke in chat: %q", got)
	}
}

// TestTimeoutSentOncePerChatter: the messages a chatter gets in before a
// timeout lands don't each cost another one.
func TestTimeoutSentOncePerChatter(t *testing.T) {
	b, _, tw := newBot(t, filtersWith("timeout"))
	spam(b, "7", "spammer", 5)
	spam(b, "8", "another", 2)
	eventually(t, "both chatters to be timed out", func() bool { return len(tw.timeoutCalls()) == 2 })
	b.jobs.Wait()
	calls := tw.timeoutCalls()
	if len(calls) != 2 {
		t.Fatalf("%d timeouts for two chatters: %+v", len(calls), calls)
	}
	for _, c := range calls {
		if c.seconds != 600 || c.reason == "" {
			t.Errorf("timeout %+v, want 600 seconds and a reason", c)
		}
	}
}

// TestModerationIsBounded: a spam wave queues a bounded number of Helix calls
// and drops the rest, instead of starting one goroutine per message.
func TestModerationIsBounded(t *testing.T) {
	b, _, tw := newBot(t, filtersWith("delete"))
	tw.hold = make(chan struct{})
	spam(b, "7", "spammer", 1000)
	if n := b.modJobs.admitted.Load(); n != b.modJobs.max {
		t.Fatalf("%d moderation calls queued for 1000 messages, want the cap of %d", n, b.modJobs.max)
	}
	close(tw.hold)
	b.jobs.Wait()
	if n := len(tw.deletedIDs()); n != int(b.modJobs.max) {
		t.Fatalf("%d deletions, want %d", n, b.modJobs.max)
	}
}
