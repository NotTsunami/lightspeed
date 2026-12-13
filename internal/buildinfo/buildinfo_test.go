package buildinfo

import "testing"

func TestVersion(t *testing.T) {
	if got := Version(); got == "" {
		t.Fatal("an unstamped build should still report a version")
	}
	version = "v9.9.9"
	t.Cleanup(func() { version = "" })
	if got := Version(); got != "v9.9.9" {
		t.Fatalf("Version() = %q, want the stamped release", got)
	}
}
