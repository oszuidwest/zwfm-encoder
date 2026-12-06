package streaming

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/pcmts"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// Golden tests against a real FFmpeg. Their names match the 'FFmpeg|MPEGTS'
// filter of the CI jobs that install FFmpeg and set REQUIRE_FFMPEG.

func requireFFmpegTools(t *testing.T) (ffmpegPath, ffprobePath string) {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err == nil {
		ffprobePath, err = exec.LookPath("ffprobe")
	}
	if err != nil && os.Getenv("REQUIRE_FFMPEG") != "" {
		t.Fatalf("REQUIRE_FFMPEG is set but %v", err)
	} else if err != nil {
		t.Skip("ffmpeg or ffprobe not available")
	}
	return ffmpegPath, ffprobePath
}

// runTool runs a tool on stdin and returns its stdout. Unless allowStderr is
// set, any stderr fails the test: with -v error FFmpeg only reports problems.
func runTool(t *testing.T, allowStderr bool, stdin []byte, path string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), path, args...) //nolint:gosec // G204: FFmpeg tools from PATH, test arguments
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || (!allowStderr && stderr.Len() > 0) {
		t.Fatalf("%s %v: %v\n%s", path, args, err, stderr.String())
	}
	return out
}

// s302mSamples strips the s302m headers from FFmpeg's `-c copy -f data`
// output; every header must say 2 channels, ID 0, 16 bits.
func s302mSamples(t *testing.T, packets []byte) (samples []byte) {
	t.Helper()
	for len(packets) > 0 {
		size := 4 + int(binary.BigEndian.Uint16(packets))
		if len(packets) < size || packets[2] != 0 || packets[3] != 0 {
			t.Fatalf("bad s302m packet % x with %d bytes left", packets[:min(4, len(packets))], len(packets))
		}
		samples = append(samples, packets[4:size]...)
		packets = packets[size:]
	}
	return samples
}

func TestPCMEncoderMPEGTSDecodesBitExactWithFFmpeg(t *testing.T) {
	t.Parallel()
	ffmpegPath, ffprobePath := requireFFmpegTools(t)
	pcm := testPCM(350*pcmts.BlockFrames + 100) // 3.5 s and a short tail block
	ts := pcmts.NewMuxer().AppendBlock(nil, pcm)
	// JSON avoids depending on ffprobe's text output format.
	var probed struct {
		Streams []map[string]any `json:"streams"`
		Packets []map[string]any `json:"packets"`
	}
	out := runTool(t, false, ts, ffprobePath, "-v", "error", "-f", "mpegts", "-i", "pipe:0", "-select_streams", "a", "-of", "json",
		"-show_entries", "stream=codec_name,sample_rate,channels,sample_fmt,bits_per_raw_sample:packet=pts,size")
	if err := json.Unmarshal(out, &probed); err != nil {
		t.Fatal(err)
	}

	decoded := runTool(t, false, ts, ffmpegPath, "-nostdin", "-v", "error", "-f", "mpegts", "-i", "pipe:0",
		"-map", "0:a", "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
	if !bytes.Equal(decoded, pcm) {
		t.Fatalf("FFmpeg decoded %d bytes that differ from the %d input bytes", len(decoded), len(pcm))
	}
	want := map[string]string{"codec_name": "s302m", "sample_fmt": "s16", "sample_rate": "48000", "channels": "2", "bits_per_raw_sample": "16"}
	if len(probed.Streams) != 1 || len(probed.Streams[0]) != len(want) {
		t.Fatalf("ffprobe streams = %v, want one with %v", probed.Streams, want)
	}
	for key, value := range want {
		if got := fmt.Sprint(probed.Streams[0][key]); got != value {
			t.Errorf("stream %s = %s, want %s", key, got, value)
		}
	}
	// One s302m frame per PES, 900 ticks apart; the final frame is short.
	if len(probed.Packets) != 351 {
		t.Fatalf("ffprobe saw %d packets, want 351", len(probed.Packets))
	}
	for i, p := range probed.Packets {
		wantSize := 4 + 5*min(pcmts.BlockFrames, len(pcm)/4-i*pcmts.BlockFrames)
		if fmt.Sprint(p["pts"]) != fmt.Sprint(126000+900*i) || fmt.Sprint(p["size"]) != fmt.Sprint(wantSize) {
			t.Fatalf("packet %d: pts %v size %v, want %d %d", i, p["pts"], p["size"], 126000+900*i, wantSize)
		}
	}
}

func TestPCMEncoderSamplesMatchFFmpegS302M(t *testing.T) {
	t.Parallel()
	ffmpegPath, _ := requireFFmpegTools(t)
	if !ffmpegHasEncoder(t, ffmpegPath, "s302m") && os.Getenv("REQUIRE_FFMPEG") == "" {
		t.Skip("ffmpeg encoder s302m not available")
	}
	pcm := testPCM(350*pcmts.BlockFrames + 100)
	// The FFmpeg pipeline PCM streams used before, from the same builder; it
	// logs at warning level.
	ffmpegTS := runTool(t, true, pcm, ffmpegPath,
		BuildPipeArgs(&types.Stream{Mode: types.StreamModeListener, Codec: types.CodecPCM})...)
	ourTS := pcmts.NewMuxer().AppendBlock(nil, pcm)

	// Both streams go through FFmpeg's own demuxer, not a parser of ours.
	extract := func(ts []byte) []byte {
		return s302mSamples(t, runTool(t, false, ts, ffmpegPath, "-nostdin", "-v", "error", "-f", "mpegts", "-i", "pipe:0",
			"-map", "0:a", "-c", "copy", "-f", "data", "pipe:1"))
	}
	ffmpegSamples, ourSamples := extract(ffmpegTS), extract(ourTS)
	if len(ffmpegSamples) != len(pcm)/4*5 || !bytes.Equal(ourSamples, ffmpegSamples) {
		at := 0
		for at < min(len(ourSamples), len(ffmpegSamples)) && ourSamples[at] == ffmpegSamples[at] {
			at++
		}
		t.Fatalf("%d sample bytes differ from FFmpeg's %d (want %d) at byte %d", len(ourSamples), len(ffmpegSamples), len(pcm)/4*5, at)
	}
}
