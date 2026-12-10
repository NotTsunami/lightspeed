package store

import (
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestAddPointsSaturates verifies a balance near the int64 ceiling pins at
// MaxInt64 instead of wrapping to a negative number.
func TestAddPointsSaturates(t *testing.T) {
	for _, tc := range []struct{ a, b, want int64 }{
		{math.MaxInt64 - 5, 10, math.MaxInt64},  // positive overflow pins high
		{math.MaxInt64, 1, math.MaxInt64},       // already at ceiling
		{math.MinInt64 + 5, -10, math.MinInt64}, // negative overflow pins low
		{100, -30, 70},                          // ordinary add, no saturation
	} {
		if got := addSat(tc.a, tc.b); got != tc.want {
			t.Errorf("addSat(%d, %d) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}

	st := openTemp(t)
	st.AddPoints("u", "login", math.MaxInt64)
	if got := st.AddPoints("u", "login", 1_000_000); got != math.MaxInt64 {
		t.Fatalf("balance = %d, want MaxInt64 (%d)", got, int64(math.MaxInt64))
	}
}

func openTemp(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// TestConcurrentAddPoints runs the cache-miss path (which drops the lock) under
// contention: no deadlock, no lost increments.
func TestConcurrentAddPoints(t *testing.T) {
	st := openTemp(t)

	const (
		users      = 20
		goroutines = 8
		perG       = 500
	)
	var wg sync.WaitGroup
	for range goroutines {
		wg.Go(func() {
			for i := range perG {
				id := string(rune('a' + i%users))
				st.AddPoints(id, "login", 1)
			}
		})
	}
	wg.Wait()

	var total int64
	for i := range users {
		total += st.Get(string(rune('a'+i)), "").Points
	}
	if want := int64(goroutines * perG); total != want {
		t.Fatalf("total points = %d, want %d", total, want)
	}
}

// TestPersistenceRoundTrip reloads a flushed user into a fresh cache.
func TestPersistenceRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rt.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	st.AddPoints("u1", "alice", 42)
	st.SetSub("u1", "alice", true)
	if err := st.Close(); err != nil { // Close flushes
		t.Fatalf("close: %v", err)
	}

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	u := st2.Get("u1", "")
	if u.Points != 42 || !u.IsSub || u.Login != "alice" {
		t.Fatalf("reloaded user = %+v, want points=42 sub=true login=alice", u)
	}
}

// TestAwardPersistsWatchTime: Award credits watch time and points, sees the
// user's current state, and watch time survives a restart.
func TestAwardPersistsWatchTime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "award.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	st.SetSub("u1", "alice", true)
	points := func(u User) int64 {
		if u.IsSub {
			return 20
		}
		return 10
	}
	st.Award("u1", "alice", 5*time.Minute, points)
	if bal := st.Award("u1", "alice", 5*time.Minute, points); bal != 40 {
		t.Fatalf("balance = %d, want 40 (sub rate twice)", bal)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st2.Close()
	if u := st2.Get("u1", ""); u.WatchSeconds != 600 || u.Points != 40 {
		t.Fatalf("reloaded user = %+v, want watch=600 points=40", u)
	}
}

// TestTryWagerAtomic confirms a wager is only deducted when affordable.
func TestTryWagerAtomic(t *testing.T) {
	st := openTemp(t)
	st.AddPoints("u", "u", 100)

	if bal, ok := st.TryWager("u", "u", 150); ok || bal != 100 {
		t.Fatalf("overdraw allowed: ok=%v bal=%d", ok, bal)
	}
	if bal, ok := st.TryWager("u", "u", 60); !ok || bal != 40 {
		t.Fatalf("valid wager failed: ok=%v bal=%d", ok, bal)
	}
}

// TestTransfer covers the happy path plus the three rejection cases:
// insufficient funds, non-positive amount, and self-transfer.
func TestTransfer(t *testing.T) {
	st := openTemp(t)
	st.AddPoints("a", "alice", 100)
	st.AddPoints("b", "bob", 10)

	if bal, ok := st.Transfer("a", "alice", "b", "bob", 30); !ok || bal != 70 {
		t.Fatalf("transfer failed: ok=%v bal=%d", ok, bal)
	}
	if got := st.Get("b", "bob").Points; got != 40 {
		t.Fatalf("recipient balance = %d, want 40", got)
	}
	if bal, ok := st.Transfer("a", "alice", "b", "bob", 1000); ok || bal != 70 {
		t.Fatalf("overdraw allowed: ok=%v bal=%d", ok, bal)
	}
	if _, ok := st.Transfer("a", "alice", "b", "bob", 0); ok {
		t.Fatalf("non-positive transfer allowed")
	}
	if _, ok := st.Transfer("a", "alice", "a", "alice", 5); ok {
		t.Fatalf("self-transfer allowed")
	}

	// A transfer that would push the recipient past MaxInt64 is rejected
	// outright, leaving both balances untouched.
	st.AddPoints("rich", "rich", math.MaxInt64)
	if bal, ok := st.Transfer("a", "alice", "rich", "rich", 50); ok || bal != 70 {
		t.Fatalf("recipient overflow allowed: ok=%v bal=%d", ok, bal)
	}
	if got := st.Get("rich", "rich").Points; got != math.MaxInt64 {
		t.Fatalf("recipient balance mutated on rejected transfer = %d", got)
	}
}

// TestGetByLogin resolves a flushed user by login and reports absence cleanly.
func TestGetByLogin(t *testing.T) {
	st := openTemp(t)
	st.AddPoints("u1", "alice", 5)

	u, ok := st.GetByLogin("alice")
	if !ok || u.ID != "u1" || u.Points != 5 {
		t.Fatalf("GetByLogin = %+v ok=%v, want id=u1 points=5", u, ok)
	}
	if _, ok := st.GetByLogin("nobody"); ok {
		t.Fatalf("GetByLogin returned a missing user")
	}
}

// TestIncrCounter verifies counters start at 1 and persist per name.
func TestIncrCounter(t *testing.T) {
	st := openTemp(t)
	for want := int64(1); want <= 3; want++ {
		got, err := st.IncrCounter("hugs")
		if err != nil || got != want {
			t.Fatalf("IncrCounter #%d = %d err=%v, want %d", want, got, err, want)
		}
	}
	if got, _ := st.IncrCounter("kisses"); got != 1 {
		t.Fatalf("independent counter = %d, want 1", got)
	}
}

func TestFailedFlushIsRetried(t *testing.T) {
	st := openTemp(t)
	st.AddPoints("u1", "keeper", 42)
	if _, err := st.db.Exec(`ALTER TABLE users RENAME TO users_away`); err != nil {
		t.Fatal(err)
	}
	if err := st.Flush(); err == nil {
		t.Fatal("expected flush to fail with the users table missing")
	}
	if _, err := st.db.Exec(`ALTER TABLE users_away RENAME TO users`); err != nil {
		t.Fatal(err)
	}
	if err := st.Flush(); err != nil {
		t.Fatalf("retry flush: %v", err)
	}
	u, ok := st.GetByLogin("keeper")
	if !ok || u.Points != 42 {
		t.Fatalf("after retry got %+v ok=%v, want 42 points persisted", u, ok)
	}
}

func TestTrimEvictsIdleCleanUsers(t *testing.T) {
	st := openTemp(t)
	for i := range 300 { // a raid's worth of one-time chatters
		st.MarkSeen(fmt.Sprintf("raider%d", i), fmt.Sprintf("raider%d", i), false)
	}
	st.AddPoints("regular", "regular", 50)
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	st.AddPoints("pending", "pending", 7) // unsaved: must survive any trim

	later := time.Now().Add(time.Hour)
	st.Get("regular", "regular") // touched just now...
	st.mu.Lock()
	st.cache["regular"].touched = later // ...and again "in the future", so it's not idle
	st.mu.Unlock()

	if n := st.Trim(later, 30*time.Minute, 0); n != 300 {
		t.Fatalf("evicted %d, want the 300 idle raiders", n)
	}
	if got := st.CacheSize(); got != 2 {
		t.Fatalf("cache size = %d, want 2 (regular + pending)", got)
	}
	// Evicted users reload from disk with their data intact.
	if u := st.Get("raider5", ""); u.Login != "raider5" || u.LastSeen == 0 {
		t.Fatalf("reloaded raider = %+v", u)
	}
	if u := st.Get("pending", ""); u.Points != 7 {
		t.Fatalf("unsaved user lost its points: %+v", u)
	}
}

func TestTrimCapsCacheSize(t *testing.T) {
	st := openTemp(t)
	for i := range 50 {
		st.MarkSeen(fmt.Sprintf("u%d", i), fmt.Sprintf("u%d", i), false)
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	st.Trim(time.Now(), time.Hour, 20)
	if got := st.CacheSize(); got != 20 {
		t.Fatalf("cache size = %d, want 20", got)
	}
}

// TestGambleStats: the record is kept as running totals and survives a restart.
func TestGambleStats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gamble.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	st.AddPoints("g", "gambler", 1000)
	play := func(wager, payout int64, won bool) {
		t.Helper()
		if _, ok := st.TryWager("g", "gambler", wager); !ok {
			t.Fatal("wager rejected")
		}
		st.SettleWager("g", wager, payout, won)
	}
	play(100, 200, true) // +100
	play(50, 0, false)   // -50
	play(300, 600, true) // +300
	play(10, 20, true)   // +10

	want := GambleStats{Bets: 4, Wins: 3, Net: 360, BiggestWin: 300, BiggestLoss: 50, Streak: 2}
	if got := st.Get("g", "").Gamble; got != want {
		t.Fatalf("stats = %+v, want %+v", got, want)
	}
	if none := st.Get("nobody", "").Gamble; none != (GambleStats{}) {
		t.Fatalf("a viewer who never bet has stats %+v", none)
	}

	play(20, 0, false)
	play(20, 0, false)
	want = GambleStats{Bets: 6, Wins: 3, Net: 320, BiggestWin: 300, BiggestLoss: 50, Streak: -2}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if got := st2.Get("g", "").Gamble; got != want {
		t.Fatalf("reloaded stats = %+v, want %+v", got, want)
	}
	if u, ok := st2.GetByLogin("gambler"); !ok || u.Gamble != want || u.Points != 1320 {
		t.Fatalf("GetByLogin = %+v ok=%v, want the same stats and 1320 points", u, ok)
	}
}

// TestMarkSeenTracksSubBadge: a chat message's badge sets subscriber status
// both ways.
func TestMarkSeenTracksSubBadge(t *testing.T) {
	st := openTemp(t)
	st.SetSub("u", "viewer", true) // from a sub notice
	st.MarkSeen("u", "viewer", true)
	if !st.Get("u", "").IsSub {
		t.Fatal("a sub badge should keep subscriber status")
	}
	st.MarkSeen("u", "viewer", false)
	if st.Get("u", "").IsSub {
		t.Fatal("a message without a sub badge should end subscriber status")
	}
}

func TestSetFollowerReportsPrevious(t *testing.T) {
	st := openTemp(t)
	if st.SetFollower("u", "viewer", true) {
		t.Fatal("a new viewer was reported as already following")
	}
	if !st.SetFollower("u", "viewer", true) {
		t.Fatal("a repeat follow was not reported as already following")
	}
}

func schemaVersionOf(t *testing.T, db *sql.DB) int {
	t.Helper()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// TestNewDatabaseIsVersioned: a fresh database is stamped, and reopening it
// changes nothing.
func TestNewDatabaseIsVersioned(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v := schemaVersionOf(t, st.db); v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}
	st.AddPoints("u", "viewer", 5)
	st.Close()
	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()
	if st.Get("u", "").Points != 5 {
		t.Fatal("reopening lost data")
	}
}

// TestNewerDatabaseIsRefused: an older build must not write to a schema it
// doesn't know.
func TestNewerDatabaseIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion+1)); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer lightspeed") {
		t.Fatalf("err = %v, want a refusal naming a newer build", err)
	}
}

// TestPreReleaseDatabaseIsUpgraded: a database from before schema versions,
// with bets as gamble_log rows, keeps its balances and gains the totals.
func TestPreReleaseDatabaseIsUpgraded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    login         TEXT NOT NULL,
    points        INTEGER NOT NULL DEFAULT 0,
    watch_seconds INTEGER NOT NULL DEFAULT 0,
    is_sub        INTEGER NOT NULL DEFAULT 0,
    is_follower   INTEGER NOT NULL DEFAULT 0,
    last_seen     INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX idx_users_points ON users(points DESC);
CREATE TABLE gamble_log (
    id      INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id TEXT NOT NULL,
    wager   INTEGER NOT NULL,
    won     INTEGER NOT NULL,
    delta   INTEGER NOT NULL,
    ts      INTEGER NOT NULL
);
CREATE TABLE counters (name TEXT PRIMARY KEY, value INTEGER NOT NULL DEFAULT 0);
INSERT INTO users(id, login, points, watch_seconds, is_sub) VALUES
    ('1', 'winner', 900, 3600, 1), ('2', 'loser', 40, 60, 0), ('3', 'lurker', 10, 600, 0);
INSERT INTO counters(name, value) VALUES ('cmd:hugs', 7);
INSERT INTO gamble_log(user_id, wager, won, delta, ts) VALUES
    ('1', 100, 1, 100, 1), ('2', 30, 0, -30, 2), ('1', 50, 0, -50, 3),
    ('1', 300, 1, 300, 4), ('2', 20, 0, -20, 5), ('1', 10, 1, 10, 6);`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("open pre-release database: %v", err)
	}
	defer st.Close()
	if v := schemaVersionOf(t, st.db); v != schemaVersion {
		t.Fatalf("user_version = %d, want %d", v, schemaVersion)
	}
	winner := st.Get("1", "")
	if winner.Points != 900 || winner.WatchSeconds != 3600 || !winner.IsSub || winner.Login != "winner" {
		t.Fatalf("winner's existing data changed: %+v", winner)
	}
	if want := (GambleStats{Bets: 4, Wins: 3, Net: 360, BiggestWin: 300, BiggestLoss: 50, Streak: 2}); winner.Gamble != want {
		t.Fatalf("winner stats = %+v, want %+v", winner.Gamble, want)
	}
	if want := (GambleStats{Bets: 2, Net: -50, BiggestLoss: 30, Streak: -2}); st.Get("2", "").Gamble != want {
		t.Fatalf("loser stats = %+v, want %+v", st.Get("2", "").Gamble, want)
	}
	if lurker := st.Get("3", ""); lurker.Points != 10 || lurker.Gamble != (GambleStats{}) {
		t.Fatalf("lurker = %+v, want 10 points and no bets", lurker)
	}
	if n, err := st.IncrCounter("cmd:hugs"); err != nil || n != 8 {
		t.Fatalf("counter = %d, %v; want 8", n, err)
	}
	var n int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'gamble_log'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("gamble_log still present (%d, %v)", n, err)
	}
	if u, ok := st.GetByLogin("loser"); !ok || u.ID != "2" {
		t.Fatalf("login lookup after upgrade = %+v, %v", u, ok)
	}
}
