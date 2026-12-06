// Package streaming manages SRT streams.
package streaming

import (
	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// BuildPipeArgs returns FFmpeg arguments that encode stdin to stdout.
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
