package store

import (
	"database/sql"
	"fmt"
	"math"
	"os"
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
	if got, _ := st.AddPoints("u", "login", 1_000_000); got != math.MaxInt64 {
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
	st.Award("u1", "alice", 5*time.Minute, points)
	if bal := st.Get("u1", "").Points; bal != 40 {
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

// TestUnreadableUserChangesNothing: when a viewer's row can't be read, no
// change is applied anywhere. A transfer in particular must not take points
// from the sender and drop the recipient's credit.
func TestUnreadableUserChangesNothing(t *testing.T) {
	st := openTemp(t)
	st.AddPoints("a", "alice", 100)
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	// alice is cached; bob is not, and reading him now fails.
	st.db.Close()

	if bal, ok := st.Transfer("a", "alice", "b", "bob", 30); ok || bal != 100 {
		t.Fatalf("transfer to an unreadable user: ok=%v, sender balance %d; want refused and 100", ok, bal)
	}
	if _, ok := st.Transfer("b", "bob", "a", "alice", 30); ok {
		t.Fatal("transfer from an unreadable user was allowed")
	}
	if _, ok := st.AddPoints("b", "bob", 50); ok {
		t.Fatal("AddPoints reported success for an unreadable user")
	}
	if _, ok := st.TryWager("b", "bob", 5); ok {
		t.Fatal("TryWager reported success for an unreadable user")
	}
	st.Award("b", "bob", time.Minute, func(User) int64 { return 5 })
	st.SetSub("b", "bob", true)
	st.MarkSeen("b", "bob", true)
	if st.SetFollower("b", "bob", true) {
		t.Fatal("SetFollower reported a previous follow for an unreadable user")
	}
	if u := st.Get("b", "bob"); u.Points != 0 || u.IsSub {
		t.Fatalf("unreadable user picked up state: %+v", u)
	}
	if got := st.Get("a", "alice").Points; got != 100 {
		t.Fatalf("sender balance = %d, want 100", got)
	}
	if n := st.CacheSize(); n != 1 {
		t.Fatalf("cache holds %d users, want only alice (no stand-in for bob)", n)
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

// TestPathWithURICharacters: the database opens at the path given, even when
// the path holds characters that mean something in a SQLite URI.
func TestPathWithURICharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my #1 bot 100%")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "viewers.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("open %q: %v", path, err)
	}
	st.AddPoints("u", "viewer", 5)
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("the database was not created at the path given: %v", err)
	}
	if st, err = Open(path); err != nil || st.Get("u", "").Points != 5 {
		t.Fatalf("reopening %q: %v", path, err)
	}
	st.Close()
}

func TestEmptyPathIsRefused(t *testing.T) {
	if st, err := Open(" "); err == nil {
		st.Close()
		t.Fatal("an empty path opened a temporary database")
	}
}

func TestCommandsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cmd.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, response := range map[string]string{"discord": "old link", "hugs": "hug {count}"} {
		if err := st.SaveCommand(name, response); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SaveCommand("discord", "new link"); err != nil { // replaces
		t.Fatal(err)
	}
	if _, err := st.IncrCounter(CommandCounter("hugs")); err != nil {
		t.Fatal(err)
	}
	st.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	got := map[string]string{}
	cmds, err := st.Commands()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cmds {
		got[c.Name] = c.Response
	}
	if len(got) != 2 || got["discord"] != "new link" || got["hugs"] != "hug {count}" {
		t.Fatalf("commands after reopening = %v", got)
	}

	if err := st.DeleteCommand("hugs"); err != nil {
		t.Fatal(err)
	}
	if cmds, _ := st.Commands(); len(cmds) != 1 || cmds[0].Name != "discord" {
		t.Fatalf("after deleting hugs: %+v", cmds)
	}
	if n, _ := st.IncrCounter(CommandCounter("hugs")); n != 1 {
		t.Fatalf("a deleted command's counter survived: next value %d", n)
	}
	if err := st.DeleteCommand("never-existed"); err != nil {
		t.Fatalf("deleting a missing command: %v", err)
	}
}

func TestSettingsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok, err := st.Setting("rate"); v != "" || ok || err != nil {
		t.Fatalf("a setting never set = %q, %v, %v", v, ok, err)
	}
	for _, value := range []string{"0.4", "0.45 0.5"} { // the second replaces
		if err := st.SaveSetting("rate", value); err != nil {
			t.Fatal(err)
		}
	}
	st.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if v, ok, err := st.Setting("rate"); v != "0.45 0.5" || !ok || err != nil {
		t.Fatalf("after reopening the setting = %q, %v, %v", v, ok, err)
	}
	if err := st.DeleteSetting("rate"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := st.Setting("rate"); ok {
		t.Fatal("a deleted setting is still there")
	}
	if err := st.DeleteSetting("never-existed"); err != nil {
		t.Fatalf("deleting a missing setting: %v", err)
	}
}

// TestOlderDatabaseIsUpgraded: a database at the first released schema gains
// the later tables and keeps its data.
func TestOlderDatabaseIsUpgraded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schemaV1 + `; PRAGMA user_version = 1;
INSERT INTO users(id, login, points) VALUES ('1', 'viewer', 900);
INSERT INTO counters(name, value) VALUES ('cmd:hugs', 7);`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("open a version 1 database: %v", err)
	}
	defer st.Close()
	if v := schemaVersionOf(t, st.db); v != len(migrations) {
		t.Fatalf("user_version = %d, want %d", v, len(migrations))
	}
	if u := st.Get("1", ""); u.Points != 900 || u.Login != "viewer" {
		t.Fatalf("existing viewer changed: %+v", u)
	}
	if n, err := st.IncrCounter("cmd:hugs"); err != nil || n != 8 {
		t.Fatalf("existing counter = %d, %v; want 8", n, err)
	}
	if err := st.SaveCommand("new", "works"); err != nil {
		t.Fatalf("the commands table is missing after the upgrade: %v", err)
	}
	if err := st.SaveSetting("new", "works"); err != nil {
		t.Fatalf("the settings table is missing after the upgrade: %v", err)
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
	if v := schemaVersionOf(t, st.db); v != len(migrations) {
		t.Fatalf("user_version = %d, want %d", v, len(migrations))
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
	if _, err := st.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, len(migrations)+1)); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "newer lightspeed") {
		t.Fatalf("err = %v, want a refusal naming a newer build", err)
	}
}
