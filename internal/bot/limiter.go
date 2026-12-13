package bot

import (
	"sync"
	"sync/atomic"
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
}

func newLimiter(name string, running, max int, wg *sync.WaitGroup) *limiter {
	return &limiter{name: name, slots: make(chan struct{}, running), max: int32(max), wg: wg}
}

// Go runs fn in the background, or returns false when full.
func (l *limiter) Go(what string, fn func()) bool {
	if l.admitted.Add(1) > l.max {
		l.admitted.Add(-1)
		log().Debugw("busy; dropped background work", "queue", l.name, "what", what)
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
