// Package streaming manages SRT streams. gosrt sends every stream; FFmpeg or
// the in-process PCM encoder only encodes.
package streaming

import (
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// callerSRTLatency is the SRT receiver buffer for caller-mode streams. It bounds
// how long the link can recover lost packets before audio must play out, so it
// dominates end-to-end latency. SRT negotiates the effective value as the
// maximum of both peers, so the receiving server must be configured at or below
// this value to benefit.
const callerSRTLatency = 2 * time.Second

// BuildPipeArgs returns FFmpeg arguments that encode stdin to stdout, for
// callers and listeners alike.
func BuildPipeArgs(stream *types.Stream) []string {
	args := ffmpeg.BaseInputArgs()
	args = append(args, "-hide_banner", "-loglevel", "warning", "-codec:a")
	args = append(args, types.BuildCodecArgs(stream.Codec, stream.Bitrate)...)
	format := stream.Codec.Format()
	if format == "mpegts" {
		args = append(args, "-pat_period", "0.1")
	}
	return append(args, "-f", format, "pipe:1")
}

// Caller-mode SRT options, as FFmpeg's libsrt caller used them.
const (
	callerSRTPayloadSize = 1316 // pkt_size: 7 TS packets
	srtPBKeyLen          = 16   // pbkeylen when a password is set
)

// callerSRTConfig sets latency in both directions, like libsrt. FFmpeg also
// set oheadbw and maxbw, which gosrt v0.13 ignores.
func callerSRTConfig(stream *types.Stream) srt.Config {
	cfg := srt.DefaultConfig()
	cfg.PayloadSize = callerSRTPayloadSize
	cfg.TransmissionType = "live"
	cfg.Latency = callerSRTLatency
	cfg.StreamId = stream.StreamID
	if stream.Password != "" {
		cfg.Passphrase = stream.Password
		cfg.PBKeylen = srtPBKeyLen
	}
	return cfg
}
