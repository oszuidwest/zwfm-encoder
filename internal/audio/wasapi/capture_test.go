package wasapi

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/oszuidwest/zwfm-encoder/internal/audio/capture"
)

// busySession always has audio, so only a cancel stops it.
type busySession struct{ closes atomic.Int32 }

func (s *busySession) Next() ([]byte, error) { return []byte{0, 0, 0, 0}, nil }
func (s *busySession) Wake()                 {}
func (s *busySession) Close()                { s.closes.Add(1) }

func TestStart(t *testing.T) {
	t.Run("open fails", func(t *testing.T) {
		errDenied := errors.New("access denied")
		src, err := start(t.Context(), func() (capture.Session, error) { return nil, errDenied })
		if src != nil || !errors.Is(err, errDenied) {
			t.Fatalf("start() = %v, %v; want nil, %v", src, err, errDenied)
		}
	})
	for name, cancelInOpen := range map[string]bool{"cancelled while opening": true, "cancel stops a busy session": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := &busySession{}
				ctx, cancel := context.WithCancel(t.Context())
				src, err := start(ctx, func() (capture.Session, error) {
					if cancelInOpen {
						cancel()
					}
					return s, nil
				})
				if err != nil {
					t.Fatal(err)
				}
				cancel()
				if err := src.Wait(); err != nil || s.closes.Load() != 1 {
					t.Fatalf("Wait() = %v with %d closes, want nil and 1", err, s.closes.Load())
				}
			})
		})
	}
}

func TestFindByDirectShowName(t *testing.T) {
	t.Parallel()
	devices := []capture.Device{
		{ID: "a", Name: "Microphone (Realtek High Definition Audio)"},
		{ID: "b", Name: "Line In (Realtek High Definition Audio)"},
		{ID: "c", Name: "Microphone (USB Audio CODEC)"},
		{ID: "e", Name: "Mic 🎙 (Studio Interface Model X1)"},
		{ID: "f", Name: "Mic 🎙 (Studio Interface Model X2)"},
		{ID: "g", Name: "Headset Microphone"},
		{ID: "h", Name: "Headset Microphone"},
		{ID: "i", Name: "Inputs (Studio Interface Model 2)"},
		{ID: "j", Name: "Line 1-2 (Audient iD4 USB Inter"},
		{ID: "k", Name: "Line 1-2 (Audient iD4 USB Interface)"},
		{ID: "l", Name: "Microphone (Realtek High Defin🎙)"},
	}
	tests := []struct {
		name    string
		legacy  string
		wantID  string
		wantCut bool
		wantErr string
	}{
		{name: "exact name", legacy: "Microphone (USB Audio CODEC)", wantID: "c"},
		{name: "exact name shared", legacy: "Headset Microphone", wantErr: "matches 2 devices"},
		{name: "truncated by DirectShow", legacy: "Microphone (Realtek High Defini", wantID: "a", wantCut: true},
		// The old device list trimmed the space the truncation ended on.
		{name: "truncated before a space", legacy: "Inputs (Studio Interface Model", wantID: "i", wantCut: true},
		// The emoji takes two units: 30 units fit, the 31st would split it.
		{name: "truncated before a surrogate pair", legacy: "Microphone (Realtek High Defin", wantID: "l", wantCut: true},
		{name: "truncated into two devices", legacy: "Mic 🎙 (Studio Interface Model", wantErr: "matches 2 devices"},
		{name: "exact and truncated collide", legacy: "Line 1-2 (Audient iD4 USB Inter", wantErr: "matches 2 devices"},
		{name: "short prefix is no match", legacy: "Microphone", wantErr: "not found"},
		{name: "gone", legacy: "Stereo Mix (Realtek High Defini", wantErr: "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, cut, err := FindByDirectShowName(devices, tt.legacy)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("FindByDirectShowName(%q) = %+v, %v; want error containing %q", tt.legacy, got, err, tt.wantErr)
				}
				return
			}
			if err != nil || got.ID != tt.wantID || cut != tt.wantCut {
				t.Fatalf("FindByDirectShowName(%q) = %+v, %t, %v; want ID %q, truncated %t", tt.legacy, got, cut, err, tt.wantID, tt.wantCut)
			}
		})
	}
}
