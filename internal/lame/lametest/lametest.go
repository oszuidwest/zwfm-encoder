// Package lametest gates tests that need libmp3lame.
package lametest

import (
	"os"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/lame"
)

// Require skips t without libmp3lame, or fails it when REQUIRE_LAME is set.
func Require(t testing.TB) {
	t.Helper()
	if err := lame.Available(); err != nil {
		if os.Getenv("REQUIRE_LAME") != "" {
			t.Fatalf("REQUIRE_LAME is set but %v", err)
		}
		t.Skip(err)
	}
}
