package bot

import (
	"sync"
	"sync/atomic"
	"time"
)

// limiter bounds background work started from chat: at most `running` jobs at
// once and `max` admitted, so a raid can't pile up queries and API calls. Its
// jobs are counted in wg until they finish.
type limiter struct {
	name     string
	slots    chan struct{}
	admitted atomic.Int32
	max      int32
	wg       *sync.WaitGroup
	// lastDropLog is when dropped work was last logged, in Unix nanoseconds.
	lastDropLog atomic.Int64
}

// dropLogInterval spaces the warnings about dropped work, so a flood of chat
// doesn't become a flood of log lines.
const dropLogInterval = 30 * time.Second

func newLimiter(name string, running, max int, wg *sync.WaitGroup) *limiter {
	return &limiter{name: name, slots: make(chan struct{}, running), max: int32(max), wg: wg}
}

// Go runs fn in the background, or returns false when full.
func (l *limiter) Go(what string, fn func()) bool {
	if l.admitted.Add(1) > l.max {
		l.admitted.Add(-1)
		now := time.Now().UnixNano()
		if last := l.lastDropLog.Load(); now-last >= int64(dropLogInterval) && l.lastDropLog.CompareAndSwap(last, now) {
			log().Warnw("too much background work queued; dropping the excess", "queue", l.name, "what", what)
		}
		return false
	}
	l.wg.Go(func() {
		defer l.admitted.Add(-1)
		l.slots <- struct{}{}
		defer func() { <-l.slots }()
		fn()
	})
	return true
}
