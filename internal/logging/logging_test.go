package logging

import (
	"testing"

	"go.uber.org/zap"
)

func TestSetup(t *testing.T) {
	prev := zap.L()
	t.Cleanup(func() { zap.ReplaceGlobals(prev) })

	for _, format := range []string{"console", "", "json"} {
		logger, err := Setup(format, true)
		if err != nil {
			t.Fatalf("Setup(%q): %v", format, err)
		}
		if zap.L() != logger {
			t.Fatalf("Setup(%q) did not install the global logger", format)
		}
		if !logger.Core().Enabled(zap.DebugLevel) {
			t.Fatalf("Setup(%q, debug) should enable debug", format)
		}
	}
	if _, err := Setup("xml", false); err == nil {
		t.Fatal("Setup accepted an unknown format")
	}
}
