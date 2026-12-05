// Package streaming manages SRT streams. MP3 and Opus streams run an FFmpeg
// process; PCM streams are muxed to SMPTE 302M in MPEG-TS in-process and sent
// with gosrt.
package streaming

import (
	"fmt"
	"net/url"
	"strconv"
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

// buildEncodeArgs returns the shared FFmpeg input and codec arguments used by
// both caller and listener encoding modes.
func buildEncodeArgs(stream *types.Stream) []string {
	codecArgs := types.BuildCodecArgs(stream.Codec, stream.Bitrate)
	args := ffmpeg.BaseInputArgs()
	args = append(args, "-hide_banner", "-loglevel", "warning", "-codec:a")
	return append(args, codecArgs...)
}

// BuildCallerArgs returns FFmpeg arguments for caller-mode SRT streaming.
func BuildCallerArgs(stream *types.Stream) []string {
	args := buildEncodeArgs(stream)
	return append(args, "-f", stream.Codec.Format(), BuildSRTURL(stream))
}

// BuildListenerPipeArgs returns FFmpeg arguments for listener-mode pipe encoding.
func BuildListenerPipeArgs(stream *types.Stream) []string {
	args := buildEncodeArgs(stream)
	format := stream.Codec.Format()
	if format == "mpegts" {
		args = append(args, "-pat_period", "0.1")
	}
	return append(args, "-f", format, "pipe:1")
}

// Caller-mode SRT options, shared by the FFmpeg URL and the gosrt config of
// PCM callers so both connect alike.
const (
	callerSRTPayloadSize = 1316 // pkt_size: 7 TS packets
	callerSRTOverheadBW  = 100  // oheadbw
	callerSRTMaxBW       = -1   // maxbw: unlimited
	srtPBKeyLen          = 16   // pbkeylen when a password is set
)

// BuildSRTURL constructs a caller-mode SRT streaming URL.
func BuildSRTURL(stream *types.Stream) string {
	params := url.Values{}
	params.Set("pkt_size", strconv.Itoa(callerSRTPayloadSize))
	params.Set("oheadbw", strconv.Itoa(callerSRTOverheadBW))
	params.Set("maxbw", strconv.Itoa(callerSRTMaxBW))
	params.Set("transtype", "live")
	params.Set("latency", strconv.FormatInt(callerSRTLatency.Microseconds(), 10))
	params.Set("mode", string(types.StreamModeCaller))
	params.Set("streamid", stream.StreamID)
	if stream.Password != "" {
		params.Set("passphrase", stream.Password)
		params.Set("pbkeylen", strconv.Itoa(srtPBKeyLen))
	}
	return fmt.Sprintf("srt://%s:%d?%s", stream.Host, stream.Port, params.Encode())
}

// callerSRTConfig is the gosrt config with the options of [BuildSRTURL].
// gosrt's Latency, like libsrt's SRTO_LATENCY, sets both directions.
func callerSRTConfig(stream *types.Stream) srt.Config {
	cfg := srt.DefaultConfig()
	cfg.PayloadSize = callerSRTPayloadSize
	cfg.OverheadBW = callerSRTOverheadBW
	cfg.MaxBW = callerSRTMaxBW
	cfg.TransmissionType = "live"
	cfg.Latency = callerSRTLatency
	cfg.StreamId = stream.StreamID
	if stream.Password != "" {
		cfg.Passphrase = stream.Password
		cfg.PBKeylen = srtPBKeyLen
	}
	return cfg
}
