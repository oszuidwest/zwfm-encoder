package util

import (
	"testing"
	"time"
)

func TestBackoffCurrentAddsJitter(t *testing.T) {
	b := NewBackoff(time.Second, time.Second)
	if d := b.Current(); d <= time.Second || d >= 1500*time.Millisecond {
		t.Fatalf("Current() = %s, want a jittered delay between 1s and 1.5s", d)
	}
}
