package streaming

import (
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestListenerFanoutConfigTuning(t *testing.T) {
	t.Parallel()
	tests := []struct {
		codec   types.Codec
		queue   int
		latency time.Duration
	}{
		// The PCM encoder writes one chunk per 10 ms block: 2 s / 10 ms.
		{codec: types.CodecPCM, queue: 200, latency: listenerLatencyPCM},
		// Opus: ceil(2 s / 60 ms), at any bitrate.
		{codec: types.CodecOpus, queue: 34, latency: srtfanout.DefaultLatency},
		// MP3: ceil(2 s / 24 ms), one frame per chunk.
		{codec: types.CodecMP3, queue: 84, latency: srtfanout.DefaultLatency},
	}
	for _, tt := range tests {
		cfg := listenerFanoutConfig(&types.Stream{Codec: tt.codec})
		if cfg.QueueChunks != tt.queue || cfg.Latency != tt.latency {
			t.Errorf("listenerFanoutConfig(%s) = queue %d latency %s, want %d %s", tt.codec, cfg.QueueChunks, cfg.Latency, tt.queue, tt.latency)
		}
	}
}
