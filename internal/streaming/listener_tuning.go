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

// listenerQueueChunks returns the queue depth for listenerBufferDuration,
// clamped to min/max bounds. The PCM encoder hands the fan-out one chunk per
// 10 ms block, because io.Pipe hands each block's write (at most 3008 bytes)
// to one read of listenerStdoutBufferSize; FFmpeg's chunks are reads of up to
// that size at the codec's byte rate.
func listenerQueueChunks(stream *types.Stream) int {
	if stream.Codec == types.CodecPCM {
		return min(int(listenerBufferDuration/pcmts.BlockDuration), maxListenerQueueChunks)
	}
	bytesPerSec := listenerBytesPerSecond(stream)
	targetBytes := bytesPerSec * int(listenerBufferDuration.Milliseconds()) / 1000
	chunks := (targetBytes + listenerStdoutBufferSize - 1) / listenerStdoutBufferSize
	return min(max(chunks, minListenerQueueChunks), maxListenerQueueChunks)
}

// listenerLatency returns PCM-specific SRT latency or the fan-out default.
func listenerLatency(stream *types.Stream) time.Duration {
	if stream.Codec == types.CodecPCM {
		return listenerLatencyPCM
	}
	return srtfanout.DefaultLatency
}

// listenerBytesPerSecond returns the configured or default bitrate of a
// compressed codec in bytes per second, used to size its listener queue.
func listenerBytesPerSecond(stream *types.Stream) int {
	kbit := stream.Bitrate
	if kbit <= 0 {
		kbit = stream.Codec.DefaultBitrate()
	}
	return kbit * 1000 / 8
}
