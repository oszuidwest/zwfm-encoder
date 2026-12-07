package silencedump

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/lame"
)

func TestEncodeToMP3WritesDump(t *testing.T) {
	if err := lame.Available(); err != nil {
		if os.Getenv("REQUIRE_LAME") != "" {
			t.Fatalf("REQUIRE_LAME is set but %v", err)
		}
		t.Skip(err)
	}
	dir := t.TempDir()
	start := time.Date(2026, 12, 7, 14, 30, 0, 0, time.UTC)
	result := encodeToMP3(dir, make([]byte, 2*audio.BytesPerSecond), TriggerChannelImbalance, 7, start, time.Second)
	if result.Error != nil {
		t.Fatal(result.Error)
	}
	data, err := os.ReadFile(filepath.Join(dir, result.Filename)) //nolint:gosec // G304: test temp dir
	if err != nil {
		t.Fatal(err)
	}
	// MPEG-1 Layer III without CRC, 64 kbit/s at 48 kHz.
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xFB || data[2] != 0x54 {
		t.Fatalf("dump starts with % x, want a 64 kbit/s 48 kHz MP3 frame", data[:min(4, len(data))])
	}
	// Allow for encoder delay and padding in the final MP3 frames.
	if want := 2 * 64000 / 8; int64(len(data)) != result.FileSize || len(data) < want || len(data) > want+2000 {
		t.Fatalf("dump is %d bytes, FileSize %d; want about %d", len(data), result.FileSize, want)
	}
}
