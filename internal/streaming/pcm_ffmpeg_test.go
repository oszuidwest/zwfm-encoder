package streaming

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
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
	if err != nil {
		if os.Getenv("REQUIRE_FFMPEG") != "" {
			t.Fatalf("REQUIRE_FFMPEG is set but %v", err)
		}
		t.Skip("ffmpeg or ffprobe not available")
	}
	return ffmpegPath, ffprobePath
}

// runTool runs a tool with stdin and returns its stdout. Any stderr output
// fails the test: with -v error FFmpeg is silent unless something is wrong.
func runTool(t *testing.T, path string, stdin []byte, args ...string) []byte {
	t.Helper()
	stdout, stderr := runToolStderr(t, path, stdin, args...)
	if len(stderr) > 0 {
		t.Fatalf("%s %s wrote to stderr:\n%s", filepath.Base(path), strings.Join(args, " "), stderr)
	}
	return stdout
}

// runToolStderr runs a tool with stdin and returns its stdout and stderr.
func runToolStderr(t *testing.T, path string, stdin []byte, args ...string) (stdout, stderr []byte) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), path, args...) //nolint:gosec // G204: the FFmpeg tools found on PATH, with test arguments
	cmd.Stdin = bytes.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %s: %v\n%s", filepath.Base(path), strings.Join(args, " "), err, errOut.String())
	}
	return out.Bytes(), errOut.Bytes()
}

// s302mSamples splits FFmpeg's `-c copy -f data` output into s302m packets
// using their size headers and returns the sample bytes without headers.
// Every header must say 2 channels, ID 0, 16 bits.
func s302mSamples(t *testing.T, packets []byte) (samples []byte) {
	t.Helper()
	for len(packets) > 0 {
		if len(packets) < 4 {
			t.Fatalf("%d trailing bytes are not an s302m header", len(packets))
		}
		size := int(binary.BigEndian.Uint16(packets))
		if packets[2] != 0 || packets[3] != 0 {
			t.Fatalf("s302m header % x is not 2 channels, 16 bits", packets[:4])
		}
		if len(packets) < 4+size {
			t.Fatalf("s302m packet claims %d bytes, %d left", size, len(packets)-4)
		}
		samples = append(samples, packets[4:4+size]...)
		packets = packets[4+size:]
	}
	return samples
}

func TestPCMEncoderMPEGTSDecodesBitExactWithFFmpeg(t *testing.T) {
	t.Parallel()
	ffmpegPath, ffprobePath := requireFFmpegTools(t)
	// 3.5 s and a short tail block.
	const tailFrames = 100
	pcm := testPCM(350*pcmts.BlockFrames + tailFrames)
	ts, _ := encodeWithPCMEncoder(t, pcm)

	decoded := runTool(t, ffmpegPath, ts,
		"-hide_banner", "-nostdin", "-v", "error", "-f", "mpegts", "-i", "pipe:0",
		"-map", "0:a", "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
	if !bytes.Equal(decoded, pcm) {
		t.Fatalf("FFmpeg decoded %d bytes that differ from the %d input bytes", len(decoded), len(pcm))
	}

	stream := runTool(t, ffprobePath, ts, "-v", "error", "-f", "mpegts", "-i", "pipe:0",
		"-show_entries", "stream=codec_name,sample_rate,channels,sample_fmt,bits_per_raw_sample",
		"-of", "default=noprint_wrappers=1")
	want := "codec_name=s302m\nsample_fmt=s16\nsample_rate=48000\nchannels=2\nbits_per_raw_sample=16\n"
	if string(stream) != want {
		t.Fatalf("ffprobe stream:\n%s\nwant:\n%s", stream, want)
	}

	// FFmpeg's demuxer must see one 10 ms s302m frame per PES, 900 ticks apart.
	packets := strings.Fields(string(runTool(t, ffprobePath, ts, "-v", "error", "-f", "mpegts", "-i", "pipe:0",
		"-select_streams", "a", "-show_entries", "packet=pts,size", "-of", "csv=p=0")))
	if len(packets) != 351 {
		t.Fatalf("ffprobe saw %d packets, want 351", len(packets))
	}
	for i, line := range packets {
		pts, size, _ := strings.Cut(line, ",")
		wantSize := 4 + pcmts.BlockFrames*5
		if i == 350 {
			wantSize = 4 + tailFrames*5
		}
		if pts != strconv.Itoa(126000+900*i) || size != strconv.Itoa(wantSize) {
			t.Fatalf("packet %d: pts,size = %s, want %d,%d", i, line, 126000+900*i, wantSize)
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

	// The FFmpeg pipeline that PCM streams used before, from the same builder.
	// It logs at warning level, so its stderr is not an error here.
	ffmpegTS, _ := runToolStderr(t, ffmpegPath, pcm,
		BuildListenerPipeArgs(&types.Stream{Mode: types.StreamModeListener, Codec: types.CodecPCM})...)
	ourTS, _ := encodeWithPCMEncoder(t, pcm)

	// Both streams go through FFmpeg's own demuxer, not a parser of ours.
	extract := func(ts []byte) []byte {
		return runTool(t, ffmpegPath, ts, "-hide_banner", "-nostdin", "-v", "error", "-f", "mpegts", "-i", "pipe:0",
			"-map", "0:a", "-c", "copy", "-f", "data", "pipe:1")
	}
	ffmpegSamples := s302mSamples(t, extract(ffmpegTS))
	ourSamples := s302mSamples(t, extract(ourTS))

	if len(ffmpegSamples) != len(pcm)/4*5 {
		t.Fatalf("FFmpeg wrote %d sample bytes for %d frames", len(ffmpegSamples), len(pcm)/4)
	}
	if !bytes.Equal(ourSamples, ffmpegSamples) {
		at := 0
		for at < min(len(ourSamples), len(ffmpegSamples)) && ourSamples[at] == ffmpegSamples[at] {
			at++
		}
		t.Fatalf("sample bytes differ from FFmpeg's s302m at byte %d of %d (frame %d)", at, len(ffmpegSamples), at/5)
	}
}
