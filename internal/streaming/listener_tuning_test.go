package streaming

import (
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestListenerQueueBuffersTargetDuration(t *testing.T) {
	t.Parallel()
	tests := []struct {
		codec types.Codec
		want  int
	}{
		// The PCM encoder writes one chunk per 10 ms block: 2 s / 10 ms.
		{codec: types.CodecPCM, want: 200},
		// Opus: ceil(2 s / 60 ms), at any bitrate.
		{codec: types.CodecOpus, want: 34},
		// MP3: ceil(2 s / 24 ms), one frame per chunk.
		{codec: types.CodecMP3, want: 84},
	}
	for _, tt := range tests {
		if got := listenerQueueChunks(&types.Stream{Codec: tt.codec}); got != tt.want {
			t.Errorf("listenerQueueChunks(%s) = %d, want %d", tt.codec, got, tt.want)
		}
	}
}

func TestListenerLatencyRaisedForPCMOnly(t *testing.T) {
	t.Parallel()
	if got := listenerLatency(&types.Stream{Codec: types.CodecPCM}); got != listenerLatencyPCM {
		t.Fatalf("listenerLatency(pcm) = %s, want %s", got, listenerLatencyPCM)
	}
	if got := listenerLatency(&types.Stream{Codec: types.CodecMP3}); got != srtfanout.DefaultLatency {
		t.Fatalf("listenerLatency(mp3) = %s, want %s", got, srtfanout.DefaultLatency)
	}
}
