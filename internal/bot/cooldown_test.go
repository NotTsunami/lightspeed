package bot

import (
	"testing"
	"time"
)

func TestCooldowns(t *testing.T) {
	c := newCooldowns()
	now := time.Now()
	if !c.try("u", 10*time.Second, now) {
		t.Fatal("first try should pass")
	}
	if c.try("u", 10*time.Second, now.Add(3*time.Second)) {
		t.Fatal("try within the window should fail")
	}
	if got := c.remaining("u", 10*time.Second, now.Add(3*time.Second)); got != 7*time.Second {
		t.Fatalf("remaining = %s, want 7s", got)
	}
	if !c.try("u", 10*time.Second, now.Add(10*time.Second)) {
		t.Fatal("try after the window should pass")
	}
	if !c.try("v", 0, now) || !c.try("v", 0, now) {
		t.Fatal("a zero window never blocks")
	}
	if got := waitSeconds(2*time.Second + time.Millisecond); got != 3 {
		t.Fatalf("waitSeconds rounds up: got %d, want 3", got)
	}
}
