package eventlog

import (
	"slices"
	"testing"
	"time"
)

func TestGroupEventsCountsEachFailedAttemptOnce(t *testing.T) {
	t.Parallel()

	base := time.Date(2026, 6, 21, 10, 0, 0, 0, time.UTC)
	details := map[string]any{"recorder_name": "hourly", "filename": "a.mp3"}
	for _, newestFirst := range [][]EventType{
		{StreamRetry, StreamError, StreamRetry, StreamError},
		{UploadFailed, UploadRetry, UploadFailed},
		{RecorderError, RecorderError},
	} {
		var events []Event
		for i, eventType := range newestFirst {
			events = append(events, testEvent(base, -i, eventType, details))
		}
		groups := GroupEvents(decorateNewestFirst(events...), nil)
		if len(groups.Attention) != 1 || !slices.Equal(groups.Attention[0].Chips, []string{"2 tries"}) {
			t.Errorf("%v: attention = %+v, want one incident with 2 tries", newestFirst, groups.Attention)
		}
	}
}
