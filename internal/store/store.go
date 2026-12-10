// Package store keeps viewer state in memory and persists it to SQLite (WAL
// mode) in batches.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"
	_ "modernc.org/sqlite"
)

func log() *zap.SugaredLogger { return zap.S().Named("store") }

// User is one viewer's persisted state.
type User struct {
	ID           string
	Login        string
	Points       int64
	WatchSeconds int64
	IsSub        bool
	IsFollower   bool
	LastSeen     int64 // unix seconds
}

// Store is the concurrency-safe data layer.
type Store struct {
	db *sql.DB

	mu        sync.Mutex
	cache     map[string]*cached  // keyed by user ID
	dirty     map[string]struct{} // user IDs pending flush
	gambleLog []gambleEntry       // gamble outcomes pending flush

	// flushMu serializes flushes, so two can't commit out of order and leave an
	// older balance on disk.
	flushMu sync.Mutex
}

// cached is a user in memory, with its last use for trimming.
type cached struct {
	User
	touched time.Time
}

// gambleEntry is one row bound for gamble_log.
type gambleEntry struct {
	userID       string
	wager, delta int64
	won          bool
	ts           int64
}

const schema = `
CREATE TABLE IF NOT EXISTS users (
    id            TEXT PRIMARY KEY,
    login         TEXT NOT NULL,
    points        INTEGER NOT NULL DEFAULT 0,
    watch_seconds INTEGER NOT NULL DEFAULT 0,
    is_sub        INTEGER NOT NULL DEFAULT 0,
    is_follower   INTEGER NOT NULL DEFAULT 0,
    last_seen     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_users_points ON users(points DESC);
CREATE INDEX IF NOT EXISTS idx_users_login ON users(login);

CREATE TABLE IF NOT EXISTS gamble_log (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id TEXT NOT NULL,
    wager   INTEGER NOT NULL,
    won     INTEGER NOT NULL,
    delta   INTEGER NOT NULL,
    ts      INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_gamble_user ON gamble_log(user_id, id);

CREATE TABLE IF NOT EXISTS counters (
    name  TEXT PRIMARY KEY,
    value INTEGER NOT NULL DEFAULT 0
);
`

// Open initializes the database (WAL mode) and prepares the schema.
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// SQLite has one writer; one connection avoids lock contention.
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}

	return &Store{
		db:    db,
		cache: make(map[string]*cached),
		dirty: make(map[string]struct{}),
	}, nil
}

// Close flushes pending writes and closes the database.
func (s *Store) Close() error {
	if err := s.Flush(); err != nil {
		return err
	}
	return s.db.Close()
}

// getOrLoadLocked returns the cached user, loading or creating it. Caller must
// hold s.mu.
func (s *Store) getOrLoadLocked(id, login string) *User {
	if c, ok := s.cache[id]; ok {
		return s.touchLocked(c, login)
	}

	// Read without s.mu so other store calls aren't blocked, then re-check the
	// cache in case another caller loaded the same id meanwhile.
	s.mu.Unlock()
	loaded, found, err := s.loadFromDB(id)
	s.mu.Lock()

	if c, ok := s.cache[id]; ok {
		return s.touchLocked(c, login)
	}

	u := &loaded
	u.ID = id
	if login != "" {
		u.Login = login
	}
	if err != nil {
		// Caching a blank stand-in would later overwrite the real balance, so
		// return an uncached row; changes to it are dropped and the next access
		// retries the read.
		log().Errorw("could not load user; this change will not be saved", "user", login, "user_id", id, "err", err)
		return u
	}
	if !found {
		s.dirty[id] = struct{}{} // brand-new user: persist it
	}
	c := &cached{User: *u, touched: time.Now()}
	s.cache[id] = c
	return &c.User
}

// touchLocked marks a cached user as used and updates its login.
func (s *Store) touchLocked(c *cached, login string) *User {
	c.touched = time.Now()
	if login != "" && c.Login != login {
		c.Login = login
		s.dirty[c.ID] = struct{}{}
	}
	return &c.User
}

// Cache bounds. Idle users leave memory (they stay on disk and reload on use),
// and the cache never exceeds cacheMaxEntries.
const (
	cacheIdleTTL    = 2 * time.Hour
	cacheMaxEntries = 5000
)

// Trim drops users idle longer than idle, then the least recently used beyond
// maxEntries, and returns how many it dropped. Users with unsaved changes stay.
// It holds flushMu: a user evicted mid-flush could reload stale data.
func (s *Store) Trim(now time.Time, idle time.Duration, maxEntries int) int {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	evicted := 0
	type candidate struct {
		id      string
		touched time.Time
	}
	var keep []candidate
	for id, c := range s.cache {
		if _, dirty := s.dirty[id]; dirty {
			continue
		}
		if now.Sub(c.touched) > idle {
			delete(s.cache, id)
			evicted++
			continue
		}
		keep = append(keep, candidate{id, c.touched})
	}
	if maxEntries > 0 && len(s.cache) > maxEntries {
		slices.SortFunc(keep, func(a, b candidate) int { return a.touched.Compare(b.touched) })
		for _, c := range keep {
			if len(s.cache) <= maxEntries {
				break
			}
			delete(s.cache, c.id)
			evicted++
		}
	}
	return evicted
}

// CacheSize reports how many users are held in memory.
func (s *Store) CacheSize() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.cache)
}

// loadFromDB reads a user row. found is false for a missing row; err is set
// only for a read failure.
func (s *Store) loadFromDB(id string) (u User, found bool, err error) {
	var isSub, isFollower int
	row := s.db.QueryRow(`SELECT login, points, watch_seconds, is_sub, is_follower, last_seen FROM users WHERE id = ?`, id)
	if err := row.Scan(&u.Login, &u.Points, &u.WatchSeconds, &isSub, &isFollower, &u.LastSeen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return User{}, false, nil
		}
		return User{}, false, err
	}
	u.IsSub = isSub != 0
	u.IsFollower = isFollower != 0
	return u, true, nil
}

// Get returns a copy of a user's state, creating it if absent.
func (s *Store) Get(id, login string) User {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.getOrLoadLocked(id, login)
}

// GetByLogin finds a user by login, flushing first so recent chatters are
// found. ok is false for someone never seen.
func (s *Store) GetByLogin(login string) (User, bool) {
	if err := s.Flush(); err != nil {
		log().Warnw("flush before login lookup failed", "err", err)
	}
	var u User
	var isSub, isFollower int
	row := s.db.QueryRow(`SELECT id, login, points, watch_seconds, is_sub, is_follower, last_seen FROM users WHERE login = ? ORDER BY last_seen DESC LIMIT 1`, login)
	if err := row.Scan(&u.ID, &u.Login, &u.Points, &u.WatchSeconds, &isSub, &isFollower, &u.LastSeen); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log().Errorw("login lookup failed", "login", login, "err", err)
		}
		return User{}, false
	}
	u.IsSub = isSub != 0
	u.IsFollower = isFollower != 0
	// The cached row may be newer than the flush.
	s.mu.Lock()
	if c, ok := s.cache[u.ID]; ok {
		u = c.User
	}
	s.mu.Unlock()
	return u, true
}

// addSat returns a + b, saturating instead of overflowing.
func addSat(a, b int64) int64 {
	sum := a + b
	if a > 0 && b > 0 && sum < 0 {
		return math.MaxInt64
	}
	if a < 0 && b < 0 && sum > 0 {
		return math.MinInt64
	}
	return sum
}

// AddPoints adjusts a user's balance and returns the new balance.
func (s *Store) AddPoints(id, login string, delta int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.getOrLoadLocked(id, login)
	u.Points = max(addSat(u.Points, delta), 0)
	s.dirty[id] = struct{}{}
	return u.Points
}

// Award adds watched to the user's watch time and points(u) to their balance
// in one locked step, and returns the new balance. points sees the user's
// current sub and follower status.
func (s *Store) Award(id, login string, watched time.Duration, points func(User) int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.getOrLoadLocked(id, login)
	u.WatchSeconds = addSat(u.WatchSeconds, int64(watched/time.Second))
	u.Points = max(addSat(u.Points, points(*u)), 0)
	s.dirty[id] = struct{}{}
	return u.Points
}

// TryWager deducts a wager if the user can afford it, returning the new
// balance and whether it did.
func (s *Store) TryWager(id, login string, wager int64) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.getOrLoadLocked(id, login)
	if wager <= 0 || u.Points < wager {
		return u.Points, false
	}
	u.Points -= wager
	s.dirty[id] = struct{}{}
	return u.Points, true
}

// SettleWager credits winnings (0 on a loss) and logs the outcome.
func (s *Store) SettleWager(id string, wager, payout int64, won bool) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.getOrLoadLocked(id, "")
	if won {
		u.Points = addSat(u.Points, payout)
	}
	s.dirty[id] = struct{}{}

	delta := -wager
	if won {
		delta = payout - wager
	}
	// Queued for the next flush: this runs on the chat pipeline.
	s.gambleLog = append(s.gambleLog, gambleEntry{userID: id, wager: wager, delta: delta, won: won, ts: time.Now().Unix()})
	return u.Points
}

// Transfer moves points between users atomically, returning the sender's new
// balance and whether it happened. It refuses non-positive amounts, self
// transfers, overdrafts, and recipient overflow.
func (s *Store) Transfer(fromID, fromLogin, toID, toLogin string, amount int64) (int64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if amount <= 0 || fromID == toID {
		from := s.getOrLoadLocked(fromID, fromLogin)
		return from.Points, false
	}
	// Load both first: getOrLoadLocked may release s.mu on a miss, and the check
	// and update below must run under one hold.
	to := s.getOrLoadLocked(toID, toLogin)
	from := s.getOrLoadLocked(fromID, fromLogin)
	if from.Points < amount {
		return from.Points, false
	}
	// Reject rather than saturate, which would destroy points.
	if to.Points > math.MaxInt64-amount {
		return from.Points, false
	}
	from.Points -= amount
	to.Points += amount
	s.dirty[fromID] = struct{}{}
	s.dirty[toID] = struct{}{}
	return from.Points, true
}

// IncrCounter increments a named counter (the {count} placeholder) on disk and
// returns the new value.
func (s *Store) IncrCounter(name string) (int64, error) {
	var v int64
	err := s.db.QueryRow(`
        INSERT INTO counters(name, value) VALUES(?, 1)
        ON CONFLICT(name) DO UPDATE SET value = value + 1
        RETURNING value`, name).Scan(&v)
	return v, err
}

// SetSub sets a user's subscriber status.
func (s *Store) SetSub(id, login string, isSub bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.getOrLoadLocked(id, login)
	u.IsSub = isSub
	s.dirty[id] = struct{}{}
}

// SetFollower sets a user's follower status.
func (s *Store) SetFollower(id, login string, isFollower bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.getOrLoadLocked(id, login)
	u.IsFollower = isFollower
	s.dirty[id] = struct{}{}
}

// MarkSeen records a chat sighting. It only upgrades sub/follower status: a
// badge missing from one message doesn't prove anything. Downgrades come from
// SetSub and SetFollower.
func (s *Store) MarkSeen(id, login string, isSub, isFollower bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.getOrLoadLocked(id, login)
	u.LastSeen = time.Now().Unix()
	if isSub {
		u.IsSub = true
	}
	if isFollower {
		u.IsFollower = true
	}
	s.dirty[id] = struct{}{}
}

// LeaderEntry is one leaderboard row.
type LeaderEntry struct {
	Login  string
	Points int64
}

// Leaderboard returns the top n users by points, flushing first.
func (s *Store) Leaderboard(n int) ([]LeaderEntry, error) {
	if err := s.Flush(); err != nil {
		return nil, err
	}
	rows, err := s.db.Query(`SELECT login, points FROM users ORDER BY points DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LeaderEntry
	for rows.Next() {
		var e LeaderEntry
		if err := rows.Scan(&e.Login, &e.Points); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Flush writes changed users and queued gamble rows in one transaction. On
// failure the work is re-queued for the next flush.
func (s *Store) Flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	if len(s.dirty) == 0 && len(s.gambleLog) == 0 {
		s.mu.Unlock()
		return nil
	}
	// Snapshot under the lock, write outside it.
	pending := make([]User, 0, len(s.dirty))
	for id := range s.dirty {
		if c, ok := s.cache[id]; ok {
			pending = append(pending, c.User)
		}
	}
	gambles := s.gambleLog
	s.dirty = make(map[string]struct{})
	s.gambleLog = nil
	s.mu.Unlock()

	if err := s.write(pending, gambles); err != nil {
		s.mu.Lock()
		for _, u := range pending {
			s.dirty[u.ID] = struct{}{}
		}
		s.gambleLog = append(gambles, s.gambleLog...)
		s.mu.Unlock()
		return err
	}
	return nil
}

func (s *Store) write(users []User, gambles []gambleEntry) (err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	if len(users) > 0 {
		stmt, err := tx.Prepare(`
        INSERT INTO users(id, login, points, watch_seconds, is_sub, is_follower, last_seen)
        VALUES(?,?,?,?,?,?,?)
        ON CONFLICT(id) DO UPDATE SET
            login=excluded.login,
            points=excluded.points,
            watch_seconds=excluded.watch_seconds,
            is_sub=excluded.is_sub,
            is_follower=excluded.is_follower,
            last_seen=excluded.last_seen`)
		if err != nil {
			return fmt.Errorf("prepare user upsert: %w", err)
		}
		defer stmt.Close()
		for _, u := range users {
			if _, err := stmt.Exec(u.ID, u.Login, u.Points, u.WatchSeconds,
				b2i(u.IsSub), b2i(u.IsFollower), u.LastSeen); err != nil {
				return fmt.Errorf("save user %s: %w", u.Login, err)
			}
		}
	}

	if len(gambles) > 0 {
		stmt, err := tx.Prepare(`INSERT INTO gamble_log(user_id, wager, won, delta, ts) VALUES (?,?,?,?,?)`)
		if err != nil {
			return fmt.Errorf("prepare gamble log: %w", err)
		}
		defer stmt.Close()
		for _, g := range gambles {
			if _, err := stmt.Exec(g.userID, g.wager, b2i(g.won), g.delta, g.ts); err != nil {
				return fmt.Errorf("save gamble log: %w", err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// RunFlusher flushes every interval and trims the cache every minute until
// stop is closed.
func (s *Store) RunFlusher(interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	trim := time.NewTicker(time.Minute)
	defer trim.Stop()
	failing := false
	for {
		select {
		case <-stop:
			return
		case now := <-trim.C:
			if n := s.Trim(now, cacheIdleTTL, cacheMaxEntries); n > 0 {
				log().Debugw("trimmed idle viewers from memory", "evicted", n, "cached", s.CacheSize())
			}
		case <-t.C:
			err := s.Flush()
			switch {
			case err != nil && !failing:
				log().Errorw("saving to the database failed; will keep retrying", "err", err)
				failing = true
			case err == nil && failing:
				log().Infow("database writes recovered")
				failing = false
			}
		}
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// GambleStats summarizes one user's gamble history.
type GambleStats struct {
	Bets, Wins  int64
	Net         int64 // total points won minus lost
	Wagered     int64
	BiggestWin  int64 // largest net gain from a single bet
	BiggestLoss int64 // largest stake lost on a single bet
	// Streak is the current run: positive for wins, negative for losses.
	Streak int64
}

// GambleStats returns userID's gamble record, flushing first.
func (s *Store) GambleStats(userID string) (GambleStats, error) {
	if err := s.Flush(); err != nil {
		log().Warnw("flush before gamble stats failed; recent bets may be missing", "err", err)
	}
	var st GambleStats
	err := s.db.QueryRow(`
        SELECT COUNT(*),
               COALESCE(SUM(won), 0),
               COALESCE(SUM(delta), 0),
               COALESCE(SUM(wager), 0),
               COALESCE(MAX(CASE WHEN won = 1 THEN delta END), 0),
               COALESCE(MAX(CASE WHEN won = 0 THEN wager END), 0)
        FROM gamble_log WHERE user_id = ?`, userID).
		Scan(&st.Bets, &st.Wins, &st.Net, &st.Wagered, &st.BiggestWin, &st.BiggestLoss)
	if err != nil {
		return GambleStats{}, fmt.Errorf("gamble stats: %w", err)
	}

	rows, err := s.db.Query(`SELECT won FROM gamble_log WHERE user_id = ? ORDER BY id DESC LIMIT 100`, userID)
	if err != nil {
		return GambleStats{}, fmt.Errorf("gamble streak: %w", err)
	}
	defer rows.Close()
	first := -1
	for rows.Next() {
		var won int
		if err := rows.Scan(&won); err != nil {
			return GambleStats{}, err
		}
		if first == -1 {
			first = won
		}
		if won != first {
			break
		}
		if won == 1 {
			st.Streak++
		} else {
			st.Streak--
		}
	}
	return st, rows.Err()
}
