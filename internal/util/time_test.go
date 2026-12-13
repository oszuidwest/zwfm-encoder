package util

import (
	"testing"
	"time"
)

func TestFilenameTimeParsesSuffixedRecordingName(t *testing.T) {
	t.Parallel()

	got, ok := FilenameTime("Studio-2026-09-28-14-37-2.mp3")
	if !ok {
		t.Fatal("FilenameTime() did not parse a collision-suffixed recording name")
	}
	want := time.Date(2026, time.September, 28, 14, 37, 0, 0, time.Local)
	if !got.Equal(want) {
		t.Fatalf("FilenameTime() = %v, want %v", got, want)
	}
}

func TestFormatDurationUnitBoundaries(t *testing.T) {
	t.Parallel()
	for ms, want := range map[int64]string{60000: "1m 0s", 3599000: "59m 59s", 3600000: "1h 0m", 86400000: "1d 0h"} {
		if got := FormatDuration(ms); got != want {
			t.Errorf("FormatDuration(%d) = %q, want %q", ms, got, want)
		}
	}
}
