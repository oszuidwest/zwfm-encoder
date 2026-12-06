package coreaudio

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

// requireDevice skips without REQUIRE_COREAUDIO=1: capture needs an input and
// microphone permission.
func requireDevice(t *testing.T) {
	t.Helper()
	if os.Getenv("REQUIRE_COREAUDIO") != "1" {
		t.Skip("set REQUIRE_COREAUDIO=1 to use the real audio devices")
	}
}

func TestDevicesLiveListsInputs(t *testing.T) {
	requireDevice(t)
	devices, err := Devices()
	if err != nil {
		t.Fatalf("Devices() error = %v", err)
	}
	if len(devices) == 0 {
		t.Fatal("Devices() found no input device")
	}
	defaultID, err := defaultInputDevice()
	if err != nil {
		t.Fatalf("defaultInputDevice() error = %v", err)
	}
	if want, _ := inputDevice(defaultID); devices[0] != want {
		t.Errorf("first device %+v is not the default input %+v", devices[0], want)
	}
	for _, d := range devices {
		t.Logf("%q uid=%q", d.Name, d.ID)
		if d.ID == "" || d.Name == "" {
			t.Errorf("device %+v lacks a UID or name", d)
		}
	}
	if status, err := microphoneAuthorization(); err != nil || status != authAuthorized {
		t.Errorf("microphoneAuthorization() = %d, %v; live capture needs %d", status, err, authAuthorized)
	}
	if _, err := Open(context.Background(), ":1"); err == nil || !strings.Contains(err.Error(), "select the input again") {
		t.Errorf("Open(\":1\") = %v, want an error that asks to select the input again", err)
	}
}

// firstInput returns the UID of a listed input, so the live test needs no
// particular microphone.
func firstInput(t *testing.T) string {
	t.Helper()
	listed, err := Devices()
	if err != nil || len(listed) == 0 {
		t.Fatalf("Devices() = %v, %v; want an input to open by UID", listed, err)
	}
	return listed[0].ID
}

func TestCaptureLive(t *testing.T) {
	requireDevice(t)
	for _, device := range []string{DefaultInput, firstInput(t)} {
		t.Run("device="+device, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			c, err := Open(ctx, device)
			if err != nil {
				t.Fatalf("Open(%q) error = %v", device, err)
			}
			waited := make(chan error, 1)
			go func() { waited <- c.Wait() }()

			const seconds = 2
			want := seconds * capture.SampleRate * frameBytes
			var pcm []byte
			buf := make([]byte, 4096)
			start := time.Now()
			stall := time.AfterFunc(10*time.Second, cancel) // Ends a Read on a silent queue.
			for len(pcm) < want {
				n, err := c.Read(buf)
				if err != nil {
					t.Fatalf("Read() error after %d bytes = %v", len(pcm), err)
				}
				pcm = append(pcm, buf[:n]...)
			}
			if !stall.Stop() {
				t.Fatal("capture delivered too little audio within 10s")
			}
			elapsed := time.Since(start)
			if elapsed < 1700*time.Millisecond || elapsed > 2600*time.Millisecond {
				t.Errorf("%d bytes took %s, want about %ds at 48 kHz stereo s16", want, elapsed, seconds)
			}
			var sumL, sumR, diff float64
			for i := 0; i+3 < len(pcm); i += 4 {
				l := float64(int16(binary.LittleEndian.Uint16(pcm[i:])))   //nolint:gosec // G115: reinterpret s16le samples
				r := float64(int16(binary.LittleEndian.Uint16(pcm[i+2:]))) //nolint:gosec // G115: reinterpret s16le samples
				sumL += l * l
				sumR += r * r
				diff += (l - r) * (l - r)
			}
			frames := float64(len(pcm) / 4)
			t.Logf("rms L=%.1f R=%.1f L-R=%.1f elapsed=%s", math.Sqrt(sumL/frames), math.Sqrt(sumR/frames), math.Sqrt(diff/frames), elapsed)
			if sumL == 0 && sumR == 0 {
				t.Error("captured only digital silence; is microphone access granted?")
			}

			read := make(chan error, 1)
			go func() {
				for {
					if _, err := c.Read(buf); err != nil {
						read <- err
						return
					}
				}
			}()
			time.Sleep(30 * time.Millisecond)
			cancel()
			select {
			case err := <-read:
				if !errors.Is(err, io.EOF) {
					t.Errorf("Read after cancel = %v, want io.EOF", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Read did not return after cancel")
			}
			select {
			case err := <-waited:
				if err != nil {
					t.Errorf("Wait() = %v, want nil", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Wait did not return after cancel")
			}
		})
	}
}
