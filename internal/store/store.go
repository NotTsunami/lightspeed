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
	Gamble       GambleStats
}

// GambleStats is a viewer's gamble record, kept as running totals.
type GambleStats struct {
	Bets, Wins  int64
	Net         int64 // total points won minus lost
	BiggestWin  int64 // largest net gain from a single bet
	BiggestLoss int64 // largest stake lost on a single bet
	// Streak is the current run: positive for wins, negative for losses.
	Streak int64
}

// Store is the concurrency-safe data layer.
type Store struct {
	db *sql.DB

	mu    sync.Mutex
	cache map[string]*cached  // keyed by user ID
	dirty map[string]struct{} // user IDs pending flush

	// flushMu serializes flushes, so two can't commit out of order and leave an
	// older balance on disk.
	flushMu sync.Mutex
}

// cached is a user in memory, with its last use for trimming.
type cached struct {
	User
	touched time.Time
}

// schemaVersion is the schema this build reads and writes, stored in SQLite's
// user_version. To change the schema, append a step to migrations.
const schemaVersion = 1

// schemaV1 is the first released schema.
const schemaV1 = `
CREATE TABLE users (
    id                TEXT PRIMARY KEY,
    login             TEXT NOT NULL,
    points            INTEGER NOT NULL DEFAULT 0,
    watch_seconds     INTEGER NOT NULL DEFAULT 0,
    is_sub            INTEGER NOT NULL DEFAULT 0,
    is_follower       INTEGER NOT NULL DEFAULT 0,
    last_seen         INTEGER NOT NULL DEFAULT 0,
    gamble_bets       INTEGER NOT NULL DEFAULT 0,
    gamble_wins       INTEGER NOT NULL DEFAULT 0,
    gamble_net        INTEGER NOT NULL DEFAULT 0,
    gamble_best_win   INTEGER NOT NULL DEFAULT 0,
    gamble_worst_loss INTEGER NOT NULL DEFAULT 0,
    gamble_streak     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_users_points ON users(points DESC);
CREATE INDEX idx_users_login ON users(login);

CREATE TABLE counters (
    name  TEXT PRIMARY KEY,
    value INTEGER NOT NULL DEFAULT 0
);
`

// userColumns is every users column, in the order scanUser reads them.
const userColumns = `id, login, points, watch_seconds, is_sub, is_follower, last_seen,
    gamble_bets, gamble_wins, gamble_net, gamble_best_win, gamble_worst_loss, gamble_streak`

// migrations[v] upgrades a database at schema version v to v+1.
var migrations = []func(*sql.Tx) error{migrateToV1}

// migrate brings the database up to schemaVersion, one transaction per step.
func migrate(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if v > schemaVersion {
		return fmt.Errorf("the database has schema version %d but this build only knows %d; it was written by a newer lightspeed", v, schemaVersion)
	}
	for ; v < schemaVersion; v++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if err = migrations[v](tx); err == nil {
			// PRAGMA takes no bound parameters; v is an int.
			_, err = tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, v+1))
		}
		if err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("upgrade database to schema version %d: %w", v+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("upgrade database to schema version %d: %w", v+1, err)
		}
		if v > 0 {
			log().Infow("database upgraded", "schema_version", v+1)
		}
	}
	return nil
}

// migrateToV1 creates the schema in an empty database. Version 0 is also what
// pre-release databases carry: there, bets were rows in gamble_log, which are
// folded into the per-viewer totals.
func migrateToV1(tx *sql.Tx) error {
	exists := func(table string) (bool, error) {
		var n int
		err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n)
		return n > 0, err
	}
	hasUsers, err := exists("users")
	if err != nil {
		return err
	}
	if !hasUsers {
		_, err := tx.Exec(schemaV1)
		return err
	}

	log().Infow("upgrading a pre-release database")
	if _, err := tx.Exec(`
ALTER TABLE users ADD COLUMN gamble_bets       INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN gamble_wins       INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN gamble_net        INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN gamble_best_win   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN gamble_worst_loss INTEGER NOT NULL DEFAULT 0;
ALTER TABLE users ADD COLUMN gamble_streak     INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS idx_users_points ON users(points DESC);
CREATE INDEX IF NOT EXISTS idx_users_login ON users(login);
CREATE TABLE IF NOT EXISTS counters (
    name  TEXT PRIMARY KEY,
    value INTEGER NOT NULL DEFAULT 0
);`); err != nil {
		return err
	}
	hasLog, err := exists("gamble_log")
	if err != nil || !hasLog {
		return err
	}
	// The streak is the run of bets since the last one with the other outcome.
	_, err = tx.Exec(`
UPDATE users SET (gamble_bets, gamble_wins, gamble_net, gamble_best_win, gamble_worst_loss) = (
    SELECT COUNT(*), SUM(won), SUM(delta),
           MAX(0, COALESCE(MAX(CASE WHEN won = 1 THEN delta END), 0)),
           COALESCE(MAX(CASE WHEN won = 0 THEN wager END), 0)
    FROM gamble_log WHERE user_id = users.id)
WHERE id IN (SELECT user_id FROM gamble_log);

UPDATE users SET gamble_streak = (
    SELECT COUNT(*) * (CASE (SELECT won FROM gamble_log WHERE user_id = users.id ORDER BY id DESC LIMIT 1)
                       WHEN 1 THEN 1 ELSE -1 END)
    FROM gamble_log g
    WHERE g.user_id = users.id
      AND g.id > COALESCE((SELECT MAX(x.id) FROM gamble_log x
                           WHERE x.user_id = users.id
                             AND x.won != (SELECT won FROM gamble_log WHERE user_id = users.id ORDER BY id DESC LIMIT 1)), 0))
WHERE id IN (SELECT user_id FROM gamble_log);

DROP TABLE gamble_log;`)
	return err
}

// Open initializes the database (WAL mode) and creates or upgrades the schema.
func Open(path string) (*Store, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// SQLite has one writer; one connection avoids lock contention.
	db.SetMaxOpenConns(1)

	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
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
	u, err = scanUser(s.db.QueryRow(`SELECT `+userColumns+` FROM users WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, false, nil
	}
	return u, err == nil, err
}

// scanUser reads one row of userColumns.
func scanUser(row *sql.Row) (User, error) {
	var u User
	var isSub, isFollower int
	g := &u.Gamble
	if err := row.Scan(&u.ID, &u.Login, &u.Points, &u.WatchSeconds, &isSub, &isFollower, &u.LastSeen,
		&g.Bets, &g.Wins, &g.Net, &g.BiggestWin, &g.BiggestLoss, &g.Streak); err != nil {
		return User{}, err
	}
	u.IsSub = isSub != 0
	u.IsFollower = isFollower != 0
	return u, nil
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
	u, err := scanUser(s.db.QueryRow(`SELECT `+userColumns+` FROM users WHERE login = ? ORDER BY last_seen DESC LIMIT 1`, login))
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log().Errorw("login lookup failed", "login", login, "err", err)
		}
		return User{}, false
	}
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

// SettleWager credits winnings (0 on a loss), adds the bet to the user's
// gamble record, and returns the new balance.
func (s *Store) SettleWager(id string, wager, payout int64, won bool) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.getOrLoadLocked(id, "")
	g := &u.Gamble
	g.Bets++
	if won {
		u.Points = addSat(u.Points, payout)
		g.Wins++
		g.Net = addSat(g.Net, payout-wager)
		g.BiggestWin = max(g.BiggestWin, payout-wager)
		g.Streak = max(g.Streak, 0) + 1
	} else {
		g.Net = addSat(g.Net, -wager)
		g.BiggestLoss = max(g.BiggestLoss, wager)
		g.Streak = min(g.Streak, 0) - 1
	}
	s.dirty[id] = struct{}{}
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

// SetFollower sets a user's follower status and reports what it was before.
func (s *Store) SetFollower(id, login string, isFollower bool) (was bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.getOrLoadLocked(id, login)
	was = u.IsFollower
	u.IsFollower = isFollower
	s.dirty[id] = struct{}{}
	return was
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

// Flush writes changed users in one transaction. On failure they are re-queued
// for the next flush.
func (s *Store) Flush() error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	if len(s.dirty) == 0 {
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
	s.dirty = make(map[string]struct{})
	s.mu.Unlock()

	if err := s.write(pending); err != nil {
		s.mu.Lock()
		for _, u := range pending {
			s.dirty[u.ID] = struct{}{}
		}
		s.mu.Unlock()
		return err
	}
	return nil
}

func (s *Store) write(users []User) (err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()

	stmt, err := tx.Prepare(`
        INSERT INTO users(` + userColumns + `)
        VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
        ON CONFLICT(id) DO UPDATE SET
            login=excluded.login,
            points=excluded.points,
            watch_seconds=excluded.watch_seconds,
            is_sub=excluded.is_sub,
            is_follower=excluded.is_follower,
            last_seen=excluded.last_seen,
            gamble_bets=excluded.gamble_bets,
            gamble_wins=excluded.gamble_wins,
            gamble_net=excluded.gamble_net,
            gamble_best_win=excluded.gamble_best_win,
            gamble_worst_loss=excluded.gamble_worst_loss,
            gamble_streak=excluded.gamble_streak`)
	if err != nil {
		return fmt.Errorf("prepare user upsert: %w", err)
	}
	defer stmt.Close()
	for _, u := range users {
		g := u.Gamble
		if _, err := stmt.Exec(u.ID, u.Login, u.Points, u.WatchSeconds,
			b2i(u.IsSub), b2i(u.IsFollower), u.LastSeen,
			g.Bets, g.Wins, g.Net, g.BiggestWin, g.BiggestLoss, g.Streak); err != nil {
			return fmt.Errorf("save user %s: %w", u.Login, err)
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
