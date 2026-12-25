package recording

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func readyLike(t *testing.T, r *GenericRecorder, like *ticket, name string, attempts int, next time.Time) ticket {
	t.Helper()
	tk := *like
	tk.Path = filepath.Join(filepath.Dir(like.Path), name+".mp3")
	tk.BaseKey, tk.Key, tk.SHA256 = name+".mp3", name+".mp3", ""
	if err := os.WriteFile(tk.Path, []byte(name), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := r.outbox.newTicket(&tk); err != nil {
		t.Fatal(err)
	}
	tk.State, tk.Attempts, tk.NextAttempt = ticketReady, attempts, next
	if err := r.outbox.update(&tk); err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestUploadSuccessEndsBackoffOfItsDestination(t *testing.T) {
	t.Parallel()
	_, cfg := newIdentityStore(t)
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	uploaded := readyTestTicket(t, r, []byte("audio"))
	now := time.Now()

	want := make(map[string]ticket)
	for name, change := range map[string]func(tk *ticket){
		"waiting":           func(*ticket) {},
		"other destination": func(tk *ticket) { tk.Dest = "other" },
		"cleanup":           func(tk *ticket) { tk.State = ticketDelivered },
		"recovering":        func(tk *ticket) { tk.recovering = true },
	} {
		tk := readyLike(t, r, &uploaded, name, 7, now.Add(time.Hour))
		change(&tk)
		if err := r.outbox.update(&tk); err != nil {
			t.Fatal(err)
		}
		want[name] = tk
	}

	u := testUploader(r)
	u.now = func() time.Time { return now }
	u.process(t.Context(), &uploaded)
	assertDelivered(t, r, uploaded.Path)

	restarted := openRecovered(t, r.spoolDir)
	for name, tk := range want {
		saved, _ := ticketFor(restarted, tk.Path)
		if saved.Attempts != tk.Attempts || !saved.NextAttempt.Equal(tk.NextAttempt) {
			t.Errorf("%s after a restart = %+v, want attempts %d and the wait until %v", name, saved, tk.Attempts, tk.NextAttempt)
		}
		if name == "waiting" {
			tk.NextAttempt = now
		}
		if got, _ := ticketFor(r.outbox, tk.Path); got != tk {
			t.Errorf("%s after the upload = %+v, want %+v", name, got, tk)
		}
	}
}

// Otherwise a destination that works now and then keeps the others waiting.
func TestReleasedRecordingsQueueBehindDueOnes(t *testing.T) {
	t.Parallel()
	now := time.Now()
	ob := &outbox{tickets: make(map[string]ticket), wake: make(chan struct{}, 1)}
	for _, tk := range []ticket{
		{ID: "released", Dest: "back", ReadyAt: now.Add(-8 * time.Hour), NextAttempt: now.Add(time.Minute)},
		{ID: "released, oldest", Dest: "back", ReadyAt: now.Add(-9 * time.Hour), NextAttempt: now.Add(time.Hour)},
		{ID: "due", Dest: "back", ReadyAt: now.Add(-7 * time.Hour), NextAttempt: now.Add(-2 * time.Minute)},
		{ID: "other due", Dest: "other", ReadyAt: now.Add(-time.Hour), NextAttempt: now.Add(-time.Minute)},
		{ID: "other new", Dest: "other", ReadyAt: now},
	} {
		tk.State = ticketReady
		ob.publish(&tk)
	}
	ob.makeDue("back", now)
	var got []string
	for tk, due, _ := ob.nextDue(now); due; tk, due, _ = ob.nextDue(now) {
		got = append(got, tk.ID)
		delete(ob.tickets, tk.ID)
	}
	if want := []string{"other new", "due", "other due", "released, oldest", "released"}; !slices.Equal(got, want) {
		t.Errorf("order = %q, want %q", got, want)
	}
}

func TestFailingRecordingDoesNotHoldUpReleasedOnes(t *testing.T) {
	t.Parallel()
	store, cfg := newIdentityStore(t)
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	uploaded := readyTestTicket(t, r, []byte("audio"))
	now := time.Now()
	want := []string{uploaded.ID}
	var failing ticket
	for i, name := range []string{"failing", "waiting1", "waiting2", "waiting3"} {
		tk := readyLike(t, r, &uploaded, name, 3, now.Add(time.Hour))
		tk.ReadyAt = now.Add(time.Duration(i-9) * time.Hour)
		if err := r.outbox.update(&tk); err != nil {
			t.Fatal(err)
		}
		if name == "failing" {
			failing, store.rejectKey = tk, tk.Key
		}
		want = append(want, tk.ID)
	}
	want = append(want, failing.ID)

	u := testUploader(r)
	u.now = func() time.Time { return now }
	var got []string
	tk, due, wait := r.outbox.nextDue(now)
	for ; due && len(got) <= len(want); tk, due, wait = r.outbox.nextDue(now) {
		got = append(got, tk.ID)
		now = now.Add(time.Second)
		u.process(t.Context(), &tk)
	}
	if !slices.Equal(got, want) {
		t.Errorf("attempts = %q, want %q", got, want)
	}
	if attempts := failing.Attempts + 2; wait != uploadBackoff(attempts) {
		t.Errorf("wait after failed attempt %d = %v, want %v", attempts, wait, uploadBackoff(attempts))
	}
}

func TestReleasedBacklogIsUploadedOnce(t *testing.T) {
	t.Parallel()
	store, cfg := newIdentityStore(t)
	r := newTestRecorder(t, GenericRecorderConfig{Recorder: cfg})
	first := readyTestTicket(t, r, []byte("audio"))
	want := []string{first.Key}
	for i := range 4 {
		tk := readyLike(t, r, &first, fmt.Sprintf("waiting%d", i), 7, time.Now().Add(time.Hour))
		want = append(want, tk.Key)
	}
	u := testUploader(r)
	u.start(false)
	t.Cleanup(u.stop)
	for i := range 4 {
		tk := readyLike(t, r, &first, fmt.Sprintf("new%d", i), 0, time.Time{})
		want = append(want, tk.Key)
	}
	if !WaitFor(30*time.Second, func() bool { return pendingTickets(r) == 0 }) {
		t.Errorf("%d recordings still wait", pendingTickets(r))
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	slices.Sort(store.keys)
	slices.Sort(want)
	if !slices.Equal(store.keys, want) {
		t.Errorf("uploaded keys = %q, want each once: %q", store.keys, want)
	}
}
