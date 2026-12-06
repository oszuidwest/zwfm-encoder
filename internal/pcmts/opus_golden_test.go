//go:build !goexperiment.simd && !amd64.v3

package pcmts

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"runtime"
	"slices"
	"testing"
)

// gopus packets differ between amd64 and arm64, and with GOEXPERIMENT=simd or
// GOAMD64=v3. A changed hash means the encoder output changed, which the
// FFmpeg comparisons must then confirm.
func TestOpusPacketsGolden(t *testing.T) {
	t.Parallel()
	want, ok := map[string]string{
		"arm64": "8db6c4169a7be25782548e5734b923ba5e66089f606a404c6247ada54d155eae",
		"amd64": "c92e8d54fd1b86a938b9f74ec1b02605e926af14d7a3addc50b2ef7707192d0d",
	}[runtime.GOARCH]
	if !ok {
		t.Skipf("no golden packets for %s", runtime.GOARCH)
	}
	h := sha256.New()
	for _, au := range slices.Concat(demuxAUs(t, encodeOpus(t, 128, testMusic(100*BlockFrames)))...) {
		_ = binary.Write(h, binary.LittleEndian, uint32(len(au.packet))) //nolint:gosec // G115: small packets
		h.Write(au.packet)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		t.Fatalf("packet hash %s, want %s", got, want)
	}
}
