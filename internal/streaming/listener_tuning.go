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
	// minListenerQueueChunks keeps low-bitrate queues deep enough for bursts.
	minListenerQueueChunks = 8
	// maxListenerQueueChunks bounds memory per subscriber.
	maxListenerQueueChunks = 256
	// listenerLatencyPCM gives PCM retransmission time for its larger queue.
	listenerLatencyPCM = time.Second
	// opusChunkDuration is below the audio a stdout read holds at 256 kbit/s,
	// the highest Opus bitrate (83 ms on average, measured), leaving room for
	// shorter reads during VBR peaks.
	opusChunkDuration = 60 * time.Millisecond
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

// PCM sizes the queue by blocks (a read holds at most about 1.4 blocks) and
// Opus by the audio a read holds; FFmpeg sizing uses the codec byte rate.
func listenerQueueChunks(stream *types.Stream) int {
	switch stream.Codec {
	case types.CodecPCM:
		return min(int(listenerBufferDuration/pcmts.BlockDuration), maxListenerQueueChunks)
	case types.CodecOpus:
		return int((listenerBufferDuration + opusChunkDuration - 1) / opusChunkDuration)
	}
	bytesPerSec := listenerBytesPerSecond(stream)
	targetBytes := bytesPerSec * int(listenerBufferDuration.Milliseconds()) / 1000
	chunks := (targetBytes + encoderStdoutBufferSize - 1) / encoderStdoutBufferSize
	return min(max(chunks, minListenerQueueChunks), maxListenerQueueChunks)
}

// listenerLatency returns PCM-specific SRT latency or the fan-out default.
func listenerLatency(stream *types.Stream) time.Duration {
	if stream.Codec == types.CodecPCM {
		return listenerLatencyPCM
	}
	return srtfanout.DefaultLatency
}

// listenerBytesPerSecond sizes the compressed codec's listener queue.
func listenerBytesPerSecond(stream *types.Stream) int {
	kbit := stream.Bitrate
	if kbit <= 0 {
		kbit = stream.Codec.DefaultBitrate()
	}
	return kbit * 1000 / 8
}
