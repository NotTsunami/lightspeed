// Package loyalty awards watch-time points on an interval, with subscriber and
// follower multipliers, and parses and settles wagers for the games.
package loyalty

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/store"
)

// DefaultBlockedBots never earn or receive points.
var DefaultBlockedBots = []string{"sery_bot", "streamelements", "nightbot", "streamlabs"}

// presence is an active viewer between awards.
type presence struct {
	login    string
	lastSeen time.Time
}

// Manager tracks active viewers and periodically awards points.
type Manager struct {
	cfg     config.LoyaltyConfig
	store   *store.Store
	blocked map[string]struct{} // logins

	mu     sync.Mutex
	active map[string]*presence // by user ID

	live func() bool // nil means always live
}

// SetLiveCheck sets the live check that pauses awards. Call it before Run.
func (m *Manager) SetLiveCheck(live func() bool) { m.live = live }

// Earning reports whether points are being awarded now.
func (m *Manager) Earning() bool {
	return m.cfg.EarnWhileOffline || m.live == nil || m.live()
}

// New constructs a Manager. exclude adds logins that never earn or receive
// points, such as the bot's own account.
func New(st *store.Store, cfg config.LoyaltyConfig, exclude ...string) *Manager {
	blocked := make(map[string]struct{}, len(cfg.BlockedUsers)+len(DefaultBlockedBots)+len(exclude))
	for _, login := range DefaultBlockedBots {
		blocked[login] = struct{}{}
	}
	for _, login := range slices.Concat(cfg.BlockedUsers, exclude) {
		if login = strings.ToLower(strings.TrimSpace(login)); login != "" {
			blocked[login] = struct{}{}
		}
	}
	return &Manager{
		cfg:     cfg,
		store:   st,
		blocked: blocked,
		active:  make(map[string]*presence),
	}
}

// Blocked reports whether a login may not earn or receive points. Matching
// ignores case and a leading @.
func (m *Manager) Blocked(login string) bool {
	login = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(login), "@")))
	_, ok := m.blocked[login]
	return ok
}

// MarkActive records that a viewer is present.
func (m *Manager) MarkActive(id, login string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.active[id]
	if !ok {
		p = &presence{}
		m.active[id] = p
	}
	p.login = login
	p.lastSeen = time.Now()
}

func (m *Manager) multiplier(u store.User) float64 {
	mult := 1.0
	if u.IsSub && m.cfg.SubMultiplier > 0 {
		mult *= m.cfg.SubMultiplier
	}
	if u.IsFollower && m.cfg.FollowerMultiplier > 0 {
		mult *= m.cfg.FollowerMultiplier
	}
	return mult
}

// Run awards points every interval until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	if !m.cfg.Enabled || m.cfg.IntervalSeconds <= 0 {
		<-ctx.Done()
		return
	}
	interval := time.Duration(m.cfg.IntervalSeconds) * time.Second
	t := time.NewTicker(interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.award(interval)
		}
	}
}

// award credits everyone seen in the last interval and forgets viewers quiet
// for two.
func (m *Manager) award(interval time.Duration) {
	now := time.Now()
	staleCutoff := now.Add(-2 * interval)
	activeCutoff := now.Add(-interval)

	m.mu.Lock()
	type active struct{ id, login string }
	due := make([]active, 0, len(m.active))
	for id, p := range m.active {
		if p.lastSeen.Before(staleCutoff) {
			delete(m.active, id)
			continue
		}
		if p.lastSeen.Before(activeCutoff) {
			continue
		}
		due = append(due, active{id: id, login: p.login})
	}
	m.mu.Unlock()

	if !m.Earning() {
		return
	}
	// Watch time counts only while live, even with earn_while_offline.
	var watched time.Duration
	if m.live == nil || m.live() {
		watched = interval
	}
	points := func(u store.User) int64 {
		return int64(float64(m.cfg.PointsPerInterval) * m.multiplier(u))
	}
	for _, a := range due {
		if m.Blocked(a.login) {
			continue
		}
		m.store.Award(a.id, a.login, watched, points)
	}
}
