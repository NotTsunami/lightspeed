package bot

import "sync/atomic"

// limiter bounds background work started from chat: at most `running` jobs at
// once and `max` admitted, so a raid can't pile up queries and API calls.
type limiter struct {
	name     string
	slots    chan struct{}
	admitted atomic.Int32
	max      int32
}

func newLimiter(name string, running, max int) *limiter {
	return &limiter{name: name, slots: make(chan struct{}, running), max: int32(max)}
}

// Go runs fn in the background, or returns false when full. A nil limiter
// runs fn unbounded.
func (l *limiter) Go(what string, fn func()) bool {
	if l == nil {
		go fn()
		return true
	}
	if l.admitted.Add(1) > l.max {
		l.admitted.Add(-1)
		log().Debugw("busy; dropped background work", "queue", l.name, "what", what)
		return false
	}
	go func() {
		defer l.admitted.Add(-1)
		l.slots <- struct{}{}
		defer func() { <-l.slots }()
		fn()
	}()
	return true
}
