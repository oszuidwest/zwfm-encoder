package recording

import (
	"fmt"
	"testing"
	"time"
)

// I10 beside a dead destination, whose backlog always has a recording due.
func TestDeadDestinationLeavesTurnsForOthers(t *testing.T) {
	t.Parallel()
	const (
		waiting = 25              // With an hour's backoff, 21 already keep the worker busy.
		attempt = 3 * time.Minute // Three dials that time out, for the PUT and for the HEAD.
	)
	for _, tc := range []struct {
		name     string
		state    ticketState
		attempts int
		wantTurn int
	}{
		{name: "new recording", state: ticketReady, wantTurn: 1},
		{name: "retry", state: ticketReady, attempts: 1, wantTurn: waiting + 1},
		{name: "cleanup", state: ticketDelivered, attempts: 1, wantTurn: waiting + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, cfg := newIdentityStore(t)
			r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
			now := time.Now()
			for i := range waiting {
				id := fmt.Sprintf("dead%d", i)
				r.outbox.publish(&ticket{
					ID: id, State: ticketReady, Path: id + ".mp3", Dest: "dead", // No stored credentials: every attempt fails.
					ReadyAt: now.Add(-48 * time.Hour), Attempts: 7, NextAttempt: now.Add(-time.Minute),
				})
			}
			tk := readyTestTicket(t, r, []byte("audio"))
			tk.State, tk.Attempts = tc.state, tc.attempts
			if tc.attempts > 0 {
				tk.NextAttempt = now
			}
			if err := r.outbox.update(&tk); err != nil {
				t.Fatal(err)
			}

			u := testUploader(r)
			u.now = func() time.Time { return now }
			for turn := 1; ; turn++ {
				next, due, _ := r.outbox.nextDue(now)
				if !due || turn > 4*waiting {
					t.Fatalf("no turn after %d attempts, want turn %d", turn-1, tc.wantTurn)
				}
				now = now.Add(attempt)
				u.process(t.Context(), &next)
				if next.ID == tk.ID {
					if turn != tc.wantTurn {
						t.Errorf("got turn %d, want %d", turn, tc.wantTurn)
					}
					break
				}
			}
			assertDelivered(t, r, tk.Path)
		})
	}
}
