package eventlog

import (
	"slices"
	"testing"
	"time"
)

func TestGroupEventsCountsEachFailedAttemptOnce(t *testing.T) {
	t.Parallel()

	const failures = 15
	tests := []struct {
		name          string
		failed, retry EventType
		details       map[string]any
	}{
		{"stream", StreamError, StreamRetry, map[string]any{"stream_name": "Main", "mode": "caller"}},
		{"upload", UploadFailed, UploadRetry, map[string]any{"recorder_name": "hourly", "filename": "a.mp3"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			base := time.Date(2026, 6, 21, 10, 0, 0, 0, time.UTC)
			var events []Event
			for i := range failures {
				events = append(events,
					testEvent(base, 2*i, tt.failed, tt.details),
					testEvent(base, 2*i+1, tt.retry, tt.details),
				)
			}
			slices.Reverse(events)

			groups := GroupEvents(decorateNewestFirst(events...), nil)
			if len(groups.Attention) != 1 {
				t.Fatalf("attention len = %d, want 1", len(groups.Attention))
			}
			if got, want := groups.Attention[0].Chips, []string{"15 tries"}; !slices.Equal(got, want) {
				t.Fatalf("chips = %v, want %v for %d failed attempts", got, want, failures)
			}
		})
	}
}
