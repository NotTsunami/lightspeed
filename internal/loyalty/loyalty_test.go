package loyalty

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/NotTsunami/lightspeed/internal/config"
	"github.com/NotTsunami/lightspeed/internal/store"
)

// TestBlocked covers the blocklist: the always-excluded default bots, the
// configured users, and case/@-insensitive matching, while leaving an ordinary
// viewer unblocked.
func TestBlocked(t *testing.T) {
	m := New(nil, config.LoyaltyConfig{BlockedUsers: []string{"MyAltAccount"}})

	cases := []struct {
		login string
		want  bool
	}{
		{"sery_bot", true},       // default bot
		{"streamelements", true}, // default bot
		{"nightbot", true},       // default bot
		{"Nightbot", true},       // case-insensitive
		{"@nightbot", true},      // leading @ tolerated
		{"myaltaccount", true},   // configured, normalized
		{"viewer123", false},     // ordinary chatter
	}
	for _, c := range cases {
		if got := m.Blocked(c.login); got != c.want {
			t.Errorf("Blocked(%q) = %v, want %v", c.login, got, c.want)
		}
	}
}

func TestNoAwardsWhileOffline(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.LoyaltyConfig{Enabled: true, IntervalSeconds: 60, PointsPerInterval: 10, SubMultiplier: 2, FollowerMultiplier: 1.5}
	m := New(st, cfg)
	live := false
	m.SetLiveCheck(func() bool { return live })

	m.MarkActive("1", "viewer")
	m.award(time.Minute)
	if p := st.Get("1", "").Points; p != 0 {
		t.Fatalf("awarded %d points while offline", p)
	}
	live = true
	m.award(time.Minute)
	if p := st.Get("1", "").Points; p != 10 {
		t.Fatalf("points = %d after a live award, want 10", p)
	}

	cfg.EarnWhileOffline = true
	m2 := New(st, cfg)
	m2.SetLiveCheck(func() bool { return false })
	m2.MarkActive("1", "viewer")
	m2.award(time.Minute)
	if p := st.Get("1", "").Points; p != 20 {
		t.Fatalf("earn_while_offline: points = %d, want 20", p)
	}
}

// TestAwardCreditsWatchTime checks that each live award adds the interval to
// the viewer's watch time, that offline earning (earn_while_offline) adds
// points but no watch time, and that blocked users get neither.
func TestAwardCreditsWatchTime(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "w.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg := config.LoyaltyConfig{Enabled: true, IntervalSeconds: 300, PointsPerInterval: 10, SubMultiplier: 2, FollowerMultiplier: 1.5, EarnWhileOffline: true}
	m := New(st, cfg)
	live := true
	m.SetLiveCheck(func() bool { return live })

	m.MarkActive("1", "viewer")
	m.MarkActive("2", "nightbot")
	m.award(5 * time.Minute)
	m.award(5 * time.Minute)
	if w := st.Get("1", "").WatchSeconds; w != 600 {
		t.Fatalf("watch seconds = %d after two live awards, want 600", w)
	}

	live = false
	m.award(5 * time.Minute)
	u := st.Get("1", "")
	if u.WatchSeconds != 600 || u.Points != 30 {
		t.Fatalf("offline award: watch=%d points=%d, want watch=600 points=30", u.WatchSeconds, u.Points)
	}
	if b := st.Get("2", ""); b.WatchSeconds != 0 || b.Points != 0 {
		t.Fatalf("blocked bot credited: %+v", b)
	}
}

// TestExcludedLogins: logins passed to New (the bot's own account) are blocked
// like the defaults, case-insensitively.
func TestExcludedLogins(t *testing.T) {
	m := New(nil, config.LoyaltyConfig{}, "MyBot")
	if !m.Blocked("mybot") || !m.Blocked("@MYBOT") {
		t.Fatal("the excluded bot account should be blocked")
	}
	if m.Blocked("viewer") {
		t.Fatal("an ordinary viewer should not be blocked")
	}
}
