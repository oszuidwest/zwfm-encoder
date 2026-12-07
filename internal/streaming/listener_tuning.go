package streaming

import (
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/srtfanout"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

const (
	// listenerBufferDuration is the target buffered audio per subscriber.
	listenerBufferDuration = 2 * time.Second
	// listenerLatencyPCM gives PCM retransmission time for its larger queue.
	listenerLatencyPCM = time.Second
	// opusChunkDuration is below the audio a stdout read holds at 256 kbit/s,
	// the highest Opus bitrate (83 ms on average, measured), leaving room for
	// shorter reads during VBR peaks.
	opusChunkDuration = 60 * time.Millisecond
	// mp3ChunkDuration is one MP3 frame: with 10 or 20 ms capture writes,
	// stdout reads hold one frame on average (measured).
	mp3ChunkDuration = 1152 * time.Second / pcmts.SampleRate
)

// listenerFanoutConfig returns an SRT fan-out config tuned for a listener stream.
func listenerFanoutConfig(stream *types.Stream) srtfanout.Config {
	return srtfanout.Config{
		StreamID:    stream.ID,
		BindHost:    stream.ListenerBindHost(),
		Port:        stream.Port,
		Password:    stream.Password,
		QueueChunks: listenerQueueChunks(stream),
		Latency:     listenerLatency(stream),
	}
}

func listenerQueueChunks(stream *types.Stream) int {
	chunk := mp3ChunkDuration
	switch stream.Codec {
	case types.CodecPCM:
		chunk = pcmts.BlockDuration
	case types.CodecOpus:
		chunk = opusChunkDuration
	}
	return int((listenerBufferDuration + chunk - 1) / chunk)
}

// listenerLatency returns PCM-specific SRT latency or the fan-out default.
func listenerLatency(stream *types.Stream) time.Duration {
	if stream.Codec == types.CodecPCM {
		return listenerLatencyPCM
	}
	return srtfanout.DefaultLatency
}
