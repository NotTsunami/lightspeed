package bot

import (
	"sync"
	"time"
)

// cooldowns records when each key (a user ID, login or command name) last
// acted, for the per-key waits: command spacing, game cooldowns, warnings,
// permits.
type cooldowns struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func newCooldowns() *cooldowns {
	return &cooldowns{last: make(map[string]time.Time)}
}

// remaining reports how long key must still wait; 0 means it may act.
func (c *cooldowns) remaining(key string, window time.Duration, now time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remainingLocked(key, window, now)
}

func (c *cooldowns) remainingLocked(key string, window time.Duration, now time.Time) time.Duration {
	if last, ok := c.last[key]; ok && window > 0 {
		return max(window-now.Sub(last), 0)
	}
	return 0
}

// mark records that key acted at now.
func (c *cooldowns) mark(key string, now time.Time) {
	c.mu.Lock()
	c.last[key] = now
	c.mu.Unlock()
}

// try marks key as acting now if it is off cooldown, and reports whether it
// was.
func (c *cooldowns) try(key string, window time.Duration, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.remainingLocked(key, window, now) > 0 {
		return false
	}
	c.last[key] = now
	return true
}

// sweep drops entries past their window, which can no longer gate anything. A
// negative window drops the key outright.
func (c *cooldowns) sweep(now time.Time, window func(key string) time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, t := range c.last {
		if w := window(k); w < 0 || now.Sub(t) > w {
			delete(c.last, k)
		}
	}
}

// fixedWindow gives every key the same window.
func fixedWindow(w time.Duration) func(string) time.Duration {
	return func(string) time.Duration { return w }
}

func seconds[N int | int64](n N) time.Duration { return time.Duration(n) * time.Second }

// waitSeconds rounds a remaining cooldown up to whole seconds.
func waitSeconds(d time.Duration) int {
	return int((d + time.Second - 1) / time.Second)
}
