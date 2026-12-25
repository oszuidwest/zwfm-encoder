package recording

import (
	"slices"
	"testing"
	"time"
)

// A success sends the backlog of its destination, behind what was due already.
// One recording that keeps failing (I10) leaves turns for the others, and its
// backoff keeps growing.
func TestUploadSuccessEndsWaitOfItsDestination(t *testing.T) {
	t.Parallel()
	store, cfg := newIdentityStore(t)
	store.rejectKey = "failing"
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	fresh := readyTestTicket(t, r, []byte("audio"))
	fresh.DeleteAfterUpload = false // The others share its file.
	r.outbox.publish(&fresh)
	now := time.Now()
	oldest, later := now.Add(-9*time.Hour), now.Add(time.Hour)
	add := func(id, dest string, state ticketState, ready, next time.Time) {
		tk := fresh
		tk.ID, tk.Key, tk.Dest, tk.State = id, id, dest, state
		tk.ReadyAt, tk.Attempts, tk.NextAttempt = ready, 3, next
		r.outbox.publish(&tk)
	}
	add("due", fresh.Dest, ticketReady, now.Add(-time.Hour), now.Add(-time.Minute))
	add("failing", fresh.Dest, ticketReady, oldest, later)
	add("waiting", fresh.Dest, ticketReady, now.Add(-8*time.Hour), later)
	add("elsewhere", "elsewhere", ticketReady, now, later)
	add("cleanup", fresh.Dest, ticketDelivered, now, later)

	u := testUploader(r)
	u.now = func() time.Time { return now }
	for tk, due, _ := r.outbox.nextDue(now); due; tk, due, _ = r.outbox.nextDue(now) {
		now = now.Add(time.Second)
		u.process(t.Context(), &tk)
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if want := []string{fresh.Key, "due", "failing", "waiting", "failing"}; !slices.Equal(store.keys, want) {
		t.Errorf("attempts = %q, want %q", store.keys, want)
	}
	failing, wait := r.outbox.tickets["failing"], uploadBackoff(5)
	if !failing.ReadyAt.Equal(oldest) || !failing.NextAttempt.Equal(now.Add(wait)) {
		t.Errorf("failing recording = %+v, want it ready since %v and a wait of %v", failing, oldest, wait)
	}
	for _, id := range []string{"elsewhere", "cleanup"} {
		if got := r.outbox.tickets[id].NextAttempt; !got.Equal(later) {
			t.Errorf("%s waits until %v, want %v", id, got, later)
		}
	}
}
