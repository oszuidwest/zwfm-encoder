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

func TestBackoffNextDoublesToCap(t *testing.T) {
	b := NewBackoff(time.Second, 5*time.Second)
	for _, want := range []time.Duration{2 * time.Second, 4 * time.Second, 5 * time.Second} {
		b.Next()
		if b.current != want {
			t.Fatalf("delay after Next() = %s, want %s", b.current, want)
		}
	}
}
