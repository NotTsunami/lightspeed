package bot

import (
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestLimiterBoundsWork(t *testing.T) {
	var jobs sync.WaitGroup
	l := newLimiter("test", 2, 5, &jobs)
	release := make(chan struct{})
	var running, peak atomic.Int32

	accepted := 0
	for range 20 {
		if l.Go("job", func() {
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			<-release
			running.Add(-1)
		}) {
			accepted++
		}
	}
	if accepted != 5 {
		t.Fatalf("accepted %d jobs, want 5 (the admission cap)", accepted)
	}
	close(release)
	jobs.Wait()
	if p := peak.Load(); p > 2 {
		t.Fatalf("%d jobs ran at once, want at most 2", p)
	}
	// Capacity frees up once the work finishes.
	if !l.Go("after", func() {}) {
		t.Fatal("limiter still saturated after jobs finished")
	}
	jobs.Wait()
}

func TestLeaderboardSpamPostsOnce(t *testing.T) {
	b, st, _ := newBot(t, nil)
	st.AddPoints("1", "alice", 500)
	st.AddPoints("2", "bob", 300)

	for i := range 50 { // a raid all asking at once
		b.HandleEvent(chatEvent(string(rune('a'+i%26))+"x", "raider", "!leaderboard", nil))
		b.lastCmd = newCooldowns() // bypass the per-user throttle for the test
	}
	first := nextLine(t, b)
	if !strings.HasPrefix(first, "🏆") {
		t.Fatalf("leaderboard line = %q", first)
	}
	noLine(t, b) // the identical line is not repeated within the TTL
}
