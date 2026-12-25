package util

import (
	"math/rand/v2"
	"sync"
	"time"
)

// Backoff provides retry delay calculation with exponential growth.
type Backoff struct {
	mu       sync.Mutex
	current  time.Duration
	initial  time.Duration
	maxDelay time.Duration
	factor   float64
}

// NewBackoff returns a new Backoff with the given initial and maximum delays.
func NewBackoff(initial, maxDelay time.Duration) *Backoff {
	return &Backoff{
		current:  initial,
		initial:  initial,
		maxDelay: maxDelay,
		factor:   2.0,
	}
}

// Next returns the current delay plus jitter and advances to the next value.
func (b *Backoff) Next() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()

	delay := b.current
	b.current = min(time.Duration(float64(b.current)*b.factor), b.maxDelay)
	return jitter(delay)
}

// Current returns the current delay plus jitter.
func (b *Backoff) Current() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return jitter(b.current)
}

// CurrentUpTo returns the current delay, capped at limit, plus jitter. The
// delay itself keeps growing past limit.
func (b *Backoff) CurrentUpTo(limit time.Duration) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return jitter(min(b.current, limit))
}

// jitter adds up to 50% of d at random so that retries do not run in lockstep.
func jitter(d time.Duration) time.Duration {
	if d < 2 {
		return d
	}
	//nolint:gosec // Non-security random for jitter
	return d + rand.N(d/2)
}

// Reset restores the delay to its initial value.
func (b *Backoff) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.current = b.initial
}
