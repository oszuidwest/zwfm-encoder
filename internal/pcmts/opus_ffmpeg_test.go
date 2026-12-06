package pcmts

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/ffmpeg"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

// Tests against a real FFmpeg. Their names match the 'FFmpeg|MPEGTS' filter
// of the CI jobs that install FFmpeg and set REQUIRE_FFMPEG.

func requireFFmpegOpus(t *testing.T) (ffmpegPath, ffprobePath string) {
	t.Helper()
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err == nil {
		ffprobePath, err = exec.LookPath("ffprobe")
	}
	if err == nil {
		var out []byte
		out, err = exec.CommandContext(t.Context(), ffmpegPath, "-hide_banner", "-encoders").Output() //nolint:gosec // G204: FFmpeg from PATH
		if err == nil && !bytes.Contains(out, []byte(" libopus ")) {
			err = fmt.Errorf("%s has no libopus encoder", ffmpegPath)
		}
	}
	if err != nil && os.Getenv("REQUIRE_FFMPEG") != "" {
		t.Fatalf("REQUIRE_FFMPEG is set but %v", err)
	} else if err != nil {
		t.Skip(err)
	}
	return ffmpegPath, ffprobePath
}

// runTool runs a tool on stdin and returns its stdout; with -v error any
// stderr is a problem.
func runTool(t *testing.T, stdin []byte, path string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), path, args...) //nolint:gosec // G204: FFmpeg tools from PATH, test arguments
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() > 0 {
		t.Fatalf("%s %v: %v\n%s", path, args, err, stderr.String())
	}
	return out
}

// ffmpegOpusTS encodes pcm with FFmpeg's libopus and mpegts muxer, dropping
// the SDT that OpusMuxer does not write.
func ffmpegOpusTS(t *testing.T, ffmpegPath string, kbit int, pcm []byte) []byte {
	t.Helper()
	args := append(ffmpeg.BaseInputArgs(), "-v", "error", "-c:a")
	args = append(args, types.BuildCodecArgs(types.CodecOpus, kbit)...)
	ts := runTool(t, pcm, ffmpegPath, append(args, "-pat_period", "0.1", "-f", "mpegts", "pipe:1")...)
	var out []byte
	for p := range slices.Chunk(ts, PacketSize) {
		if binary.BigEndian.Uint16(p[1:])&0x1FFF != 0x0011 {
			out = append(out, p...)
		}
	}
	return out
}

// The transport stream layer must write FFmpeg's bytes for FFmpeg's packets:
// tables, PES grouping, timestamps, control headers, trims and stuffing.
func TestOpusTSMatchesFFmpegMPEGTS(t *testing.T) {
	t.Parallel()
	ffmpegPath, _ := requireFFmpegOpus(t)
	const frames = 150*BlockFrames + 77
	pcm := testMusic(frames)
	for _, kbit := range []int{64, 128, 256} {
		t.Run(strconv.Itoa(kbit), func(t *testing.T) {
			t.Parallel()
			want := ffmpegOpusTS(t, ffmpegPath, kbit, pcm)
			_, pesAUs, _ := demuxOpus(t, want)
			aus := slices.Concat(pesAUs...)
			// FFmpeg encodes the lookahead and marks the padding with an end trim.
			wantAUs := (frames + 312 + BlockFrames - 1) / BlockFrames
			if len(aus) != wantAUs || aus[0].trimStart != 312 || aus[len(aus)-1].trimEnd != wantAUs*BlockFrames-frames-312 {
				t.Fatalf("FFmpeg wrote %d AUs, trims %d/%d; want %d, 312/%d",
					len(aus), aus[0].trimStart, aus[len(aus)-1].trimEnd, wantAUs, wantAUs*BlockFrames-frames-312)
			}

			ts := opusTS{trimStart: 312}
			var got []byte
			for _, au := range aus {
				got = ts.appendAU(got, au.packet, max(au.trimEnd, 0))
			}
			if got = ts.flush(got); !bytes.Equal(got, want) {
				at := 0
				for at < min(len(got), len(want)) && got[at] == want[at] {
					at++
				}
				t.Fatalf("%d bytes differ from FFmpeg's %d at packet %d", len(got), len(want), at/PacketSize)
			}

			// Logged only: identical packets depend on FFmpeg's libopus build.
			ours := slices.Concat(demuxAUs(t, encodeOpus(t, kbit, pcm))...)
			same := 0
			for i := range min(len(ours), len(aus)) {
				if bytes.Equal(ours[i].packet, aus[i].packet) {
					same++
				}
			}
			t.Logf("%d of %d packets are identical to FFmpeg's libopus", same, len(aus))
		})
	}
}

func demuxAUs(t *testing.T, ts []byte) [][]opusAU {
	t.Helper()
	_, aus, _ := demuxOpus(t, ts)
	return aus
}

// snr returns the SNR in dB of decoded against the source, after skipping
// the encoder delay that FFmpeg's TS demuxer leaves in.
func snr(src, decoded []byte) float64 {
	decoded = decoded[312*inputFrameBytes:]
	var sig, noise float64
	for i := 0; i+1 < len(src) && i+1 < len(decoded); i += 2 {
		s := float64(int16(binary.LittleEndian.Uint16(src[i:])))     //nolint:gosec // G115: s16le
		d := float64(int16(binary.LittleEndian.Uint16(decoded[i:]))) //nolint:gosec // G115: s16le
		sig += s * s
		noise += (s - d) * (s - d)
	}
	return 10 * math.Log10(sig/noise)
}

func TestOpusEncoderDecodesLikeLibopusWithFFmpeg(t *testing.T) {
	t.Parallel()
	ffmpegPath, ffprobePath := requireFFmpegOpus(t)
	const frames = 300*BlockFrames + 100
	pcm := testMusic(frames)
	for _, kbit := range []int{64, 128, 256} {
		t.Run(strconv.Itoa(kbit), func(t *testing.T) {
			t.Parallel()
			e, err := StartEncoder(context.Background(), nil, types.CodecOpus, kbit)
			if err != nil {
				t.Fatal(err)
			}
			got := make(chan []byte, 1)
			go func() { b, _ := io.ReadAll(e.Stdout()); got <- b }()
			_, _ = e.WriteStdin(pcm)
			e.CloseStdin()
			if err := e.Wait(); err != nil {
				t.Fatal(err)
			}
			ours, theirs := <-got, ffmpegOpusTS(t, ffmpegPath, kbit, pcm)

			probe := func(ts []byte) map[string]any {
				var probed struct {
					Streams []map[string]any `json:"streams"`
				}
				out := runTool(t, ts, ffprobePath, "-v", "error", "-f", "mpegts", "-i", "pipe:0", "-of", "json",
					"-show_entries", "stream=codec_name,sample_rate,channels,start_time")
				if err := json.Unmarshal(out, &probed); err != nil || len(probed.Streams) != 1 {
					t.Fatalf("ffprobe: %v, %s", err, out)
				}
				return probed.Streams[0]
			}
			want := map[string]any{"codec_name": "opus", "sample_rate": "48000", "channels": float64(2), "start_time": probe(theirs)["start_time"]}
			if p := probe(ours); fmt.Sprint(p) != fmt.Sprint(want) {
				t.Fatalf("ffprobe = %v, want %v", p, want)
			}

			decode := func(ts []byte) []byte {
				return runTool(t, ts, ffmpegPath, "-nostdin", "-v", "error", "-f", "mpegts", "-i", "pipe:0", "-f", "s16le", "pipe:1")
			}
			// FFmpeg's TS parser skips the trims, so it decodes whole frames.
			ourPCM, theirPCM := decode(ours), decode(theirs)
			if wantLen := (frames + 312 + BlockFrames - 1) / BlockFrames * BlockBytes; len(ourPCM) != wantLen || len(theirPCM) != wantLen {
				t.Fatalf("decoded %d bytes, FFmpeg's own %d; want %d", len(ourPCM), len(theirPCM), wantLen)
			}
			// The same codec and settings must be as close to the source as
			// libopus; 1 dB leaves room for other libopus versions.
			// The bitrate must be the one asked for.
			size := func(ts []byte) (n int) {
				for _, au := range slices.Concat(demuxAUs(t, ts)...) {
					n += len(au.packet)
				}
				return n
			}
			if ourSize, theirSize := size(ours), size(theirs); math.Abs(float64(ourSize-theirSize)) > 0.03*float64(theirSize) {
				t.Fatalf("Opus packets hold %d bytes, FFmpeg's libopus %d", ourSize, theirSize)
			}
			ourSNR, theirSNR := snr(pcm, ourPCM), snr(pcm, theirPCM)
			t.Logf("SNR %.2f dB, FFmpeg's libopus %.2f dB", ourSNR, theirSNR)
			if theirSNR < 10 || ourSNR < theirSNR-1 {
				t.Fatalf("SNR %.2f dB, FFmpeg's libopus %.2f dB", ourSNR, theirSNR)
			}
		})
	}
}
