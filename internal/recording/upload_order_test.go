package recording

import (
	"slices"
	"testing"
	"time"
)

// I10 beside a dead destination, whose backlog always has a recording due.
func TestDeadDestinationLeavesTurnsForOthers(t *testing.T) {
	t.Parallel()
	ob := outbox{tickets: make(map[string]ticket)}
	now := time.Now()
	queue := []ticket{ // In the order of their turns.
		{ID: "new, older", State: ticketReady, ReadyAt: now.Add(-time.Minute)},
		{ID: "new", State: ticketReady, ReadyAt: now},
		{ID: "dead", State: ticketReady, ReadyAt: now.Add(-48 * time.Hour), NextAttempt: now.Add(-3 * time.Minute)},
		{ID: "cleanup", State: ticketDelivered, ReadyAt: now.Add(-time.Hour), NextAttempt: now.Add(-2 * time.Minute)},
		{ID: "retry", State: ticketReady, ReadyAt: now.Add(-2 * time.Hour), NextAttempt: now.Add(-time.Minute)},
	}
	for _, tk := range slices.Backward(queue) {
		ob.publish(&tk)
	}
	for _, want := range queue {
		got, _, _ := ob.nextDue(now)
		if got.ID != want.ID {
			t.Fatalf("got the turn of %q, want %q", got.ID, want.ID)
		}
		got.NextAttempt = now // Due again, behind those already waiting.
		ob.publish(&got)
	}
}
