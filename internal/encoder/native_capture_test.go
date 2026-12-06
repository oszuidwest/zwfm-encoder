package encoder

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
)

type fakeNativeSource struct{ io.Reader }

func (fakeNativeSource) Wait() error { return nil }

func TestOpenSourcePrefersNativeCapture(t *testing.T) {
	t.Parallel()
	errOpen := errors.New("device busy")
	tests := []struct {
		name    string
		openErr error
	}{
		{name: "opened"},
		{name: "open failed", openErr: errOpen},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var gotDevice string
			e := &Encoder{
				buildCaptureCommand: func(string, string) (string, []string, error) {
					t.Error("buildCaptureCommand called despite native capture")
					return "", nil, errors.New("unexpected")
				},
				openNativeCapture: func(_ context.Context, device string) (audio.Source, error) {
					gotDevice = device
					if tt.openErr != nil {
						return nil, tt.openErr
					}
					return fakeNativeSource{bytes.NewReader([]byte{1, 2, 3, 4})}, nil
				},
			}
			src, err := e.openSource(context.Background(), "mic-1")
			if gotDevice != "mic-1" {
				t.Fatalf("native capture opened %q, want mic-1", gotDevice)
			}
			if tt.openErr != nil {
				if !errors.Is(err, tt.openErr) || src != nil {
					t.Fatalf("openSource() = %v, %v; want nil source and %v", src, err, tt.openErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("openSource() error = %v", err)
			}
			if got, _ := io.ReadAll(src); !bytes.Equal(got, []byte{1, 2, 3, 4}) {
				t.Fatalf("source read %v, want the native capture's PCM", got)
			}
		})
	}
}
