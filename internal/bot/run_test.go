package bot

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/helix"
)

// untilCancelled is an event source that delivers nothing.
func untilCancelled(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestRunStopsWorkBeforeReturning: Run returns only after the event source has
// stopped and the jobs already started have finished, so nothing writes to the
// store once the caller goes on to close it.
func TestRunStopsWorkBeforeReturning(t *testing.T) {
	b, _, _, stop := newStoppableBot(t, Account{ID: testBotID, Login: "lightspeedbot"}, nil)

	var eventsStopped, jobFinished atomic.Bool
	jobStarted, release := make(chan struct{}), make(chan struct{})
	events := func(ctx context.Context) error {
		b.dbJobs.Go("slow", func() {
			close(jobStarted)
			<-release
			jobFinished.Store(true)
		})
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond) // a source that takes a moment to stop
		eventsStopped.Store(true)
		return ctx.Err()
	}
	returned := make(chan struct{})
	go func() {
		b.Run(events)
		close(returned)
	}()

	<-jobStarted
	stop()
	select {
	case <-returned:
		t.Fatal("Run returned while a job was still running")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its work finished")
	}
	if !eventsStopped.Load() || !jobFinished.Load() {
		t.Fatalf("Run returned early: events stopped %v, job finished %v", eventsStopped.Load(), jobFinished.Load())
	}
}

// TestRunAwardsLurkers runs the whole loop: the stream is read as live, the
// chatter poll marks a lurker present, and the award loop pays them.
func TestRunAwardsLurkers(t *testing.T) {
	b, st, tw, stop := newStoppableBot(t, Account{ID: testBotID, Login: "lightspeedbot"}, func(c *config.Config) {
		c.Loyalty = config.LoyaltyConfig{Enabled: true, IntervalSeconds: 1, PointsPerInterval: 10, SubMultiplier: 2, FollowerMultiplier: 1.5, CurrencyName: "points"}
		c.Timers = []config.TimerConfig{{Name: "t", IntervalSeconds: 3600, Message: "hi"}}
	})
	tw.live = true
	tw.chatters = []helix.User{{ID: "50", Login: "lurker"}, {ID: "51", Login: "nightbot"}}

	returned := make(chan struct{})
	go func() {
		b.Run(untilCancelled)
		close(returned)
	}()
	eventually(t, "the lurker to be paid", func() bool { return st.Get("50", "").Points >= 10 })
	if !b.Live() {
		t.Error("the stream was not read as live")
	}
	if u := st.Get("50", ""); u.WatchSeconds == 0 {
		t.Errorf("no watch time was credited: %+v", u)
	}
	if p := st.Get("51", "").Points; p != 0 {
		t.Errorf("an excluded bot earned %d points", p)
	}
	stop()
	<-returned
}

func TestSyncStreamState(t *testing.T) {
	b, _, tw := newBot(t, func(c *config.Config) { c.Twitch.IgnoreSharedChat = true })

	tw.set(func(f *fakeTwitch) { f.live, f.shared = true, true })
	b.syncStreamState()
	if !b.Live() || !b.sharedChat.Load() {
		t.Fatalf("live %v, shared chat %v; want both read from Twitch", b.Live(), b.sharedChat.Load())
	}

	tw.set(func(f *fakeTwitch) { f.live, f.shared = false, false })
	b.syncStreamState()
	if b.Live() || b.sharedChat.Load() {
		t.Fatalf("live %v, shared chat %v; want both off", b.Live(), b.sharedChat.Load())
	}

	// A failed check assumes live, so viewers keep earning.
	tw.set(func(f *fakeTwitch) { f.streamErr = errors.New("helix is down") })
	b.syncStreamState()
	if !b.Live() {
		t.Fatal("a failed live check should assume the stream is live")
	}
}

// TestChatterPollReportsOutageOnce: a failing chatter list is noted once, and
// its recovery clears the note.
func TestChatterPollReportsOutageOnce(t *testing.T) {
	b, _, tw := newBot(t, nil)
	b.SetLive(true)
	failing := false

	tw.set(func(f *fakeTwitch) { f.chattersErr = errors.New("not a moderator") })
	b.markChatters(&failing)
	if !failing {
		t.Fatal("a failed poll was not recorded")
	}
	tw.set(func(f *fakeTwitch) { f.chattersErr = nil })
	b.markChatters(&failing)
	if failing {
		t.Fatal("a successful poll did not clear the failure")
	}

	// Offline, nobody earns, so the list isn't even read.
	b.SetLive(false)
	tw.set(func(f *fakeTwitch) { f.chattersErr = errors.New("unused") })
	b.markChatters(&failing)
	if failing {
		t.Fatal("the chatter list was read while nobody could earn")
	}
}
