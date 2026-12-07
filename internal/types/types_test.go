package types

import (
	"encoding/json"
	"strings"
	"testing"
)

// unmarshalCase describes one JSON enum decode case.
type unmarshalCase[T comparable] struct {
	name    string
	input   string
	want    T
	wantErr string
}

// runUnmarshalCases checks valid and invalid JSON enum decodes.
func runUnmarshalCases[T comparable](t *testing.T, tests []unmarshalCase[T]) {
	t.Helper()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got T
			err := json.Unmarshal([]byte(tt.input), &got)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("UnmarshalJSON() error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("UnmarshalJSON() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("UnmarshalJSON() = %v, want %v", got, tt.want)
			}
		})
	}
}

// streamValidateCase describes one stream validation fixture.
type streamValidateCase struct {
	name    string
	stream  *Stream
	wantErr string
}

// streamCase builds a stream validation fixture with an optional expected error.
func streamCase(name string, stream *Stream, wantErr ...string) streamValidateCase {
	tc := streamValidateCase{name: name, stream: stream}
	if len(wantErr) > 0 {
		tc.wantErr = wantErr[0]
	}
	return tc
}

func TestCodecUnmarshalJSON(t *testing.T) {
	runUnmarshalCases(t, []unmarshalCase[Codec]{
		{name: "empty rejected", input: `""`, wantErr: "codec: must be pcm, mp3, or opus"},
		{name: "pcm", input: `"pcm"`, want: CodecPCM},
		{name: "mp3", input: `"mp3"`, want: CodecMP3},
		{name: "opus", input: `"opus"`, want: CodecOpus},
		{name: "unknown rejected", input: `"aac"`, wantErr: "codec: must be pcm, mp3, or opus"},
	})
}
func TestRecordingModeUnmarshalJSON(t *testing.T) {
	runUnmarshalCases(t, []unmarshalCase[RecordingMode]{
		{name: "empty rejected", input: `""`, wantErr: "recording_mode: must be hourly or ondemand"},
		{name: "hourly", input: `"hourly"`, want: RecordingHourly},
		{name: "ondemand", input: `"ondemand"`, want: RecordingOnDemand},
		{name: "invalid rejected", input: `"manual"`, wantErr: "recording_mode: must be hourly or ondemand"},
	})
}
func TestStorageModeUnmarshalJSON(t *testing.T) {
	runUnmarshalCases(t, []unmarshalCase[StorageMode]{
		{name: "empty rejected", input: `""`, wantErr: "storage_mode: must be local, s3, or both"},
		{name: "local", input: `"local"`, want: StorageLocal},
		{name: "s3", input: `"s3"`, want: StorageS3},
		{name: "both", input: `"both"`, want: StorageBoth},
		{name: "invalid rejected", input: `"remote"`, wantErr: "storage_mode: must be local, s3, or both"},
	})
}
func TestValidateBitrate(t *testing.T) {
	tests := []struct {
		name    string
		codec   Codec
		bitrate int
		wantErr string
	}{
		{name: "opus default", codec: CodecOpus, bitrate: 0},
		{name: "opus min", codec: CodecOpus, bitrate: 64},
		{name: "opus max", codec: CodecOpus, bitrate: 256},
		{name: "opus below min", codec: CodecOpus, bitrate: 63, wantErr: "bitrate: must be between 64 and 256 for Opus"},
		{name: "opus above max", codec: CodecOpus, bitrate: 257, wantErr: "bitrate: must be between 64 and 256 for Opus"},
		{name: "pcm default", codec: CodecPCM, bitrate: 0},
		{name: "pcm rejects non-zero", codec: CodecPCM, bitrate: 128, wantErr: "bitrate: not supported for PCM"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateBitrate(tt.codec, tt.bitrate)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("validateBitrate(%q, %d) error = %v, want containing %q", tt.codec, tt.bitrate, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateBitrate(%q, %d) error = %v", tt.codec, tt.bitrate, err)
			}
		})
	}
}
func TestStreamValidateModeAware(t *testing.T) {
	tests := []streamValidateCase{
		streamCase("legacy caller with empty password remains valid", &Stream{Host: "stream.example.com", Port: 9000, Codec: CodecMP3}),
		streamCase("caller requires host", &Stream{Mode: StreamModeCaller, Port: 9000, Codec: CodecMP3}, "host: is required"),
		streamCase("listener allows empty host", &Stream{Mode: StreamModeListener, Port: 9000, Codec: CodecMP3}),
		streamCase("listener rejects stream id", &Stream{Mode: StreamModeListener, Port: 9000, Codec: CodecMP3, StreamID: "studio"}, "stream_id: not supported for listener mode"),
		streamCase("invalid mode", &Stream{Mode: StreamMode("pull"), Host: "stream.example.com", Port: 9000, Codec: CodecMP3}, "mode: must be caller or listener"),
		streamCase("password min length accepted", &Stream{Host: "stream.example.com", Port: 9000, Codec: CodecMP3, Password: "1234567890"}),
		streamCase("short password rejected", &Stream{Host: "stream.example.com", Port: 9000, Codec: CodecMP3, Password: "short"}, "password: must be empty or between 10 and 64 characters"),
		streamCase("long password rejected", &Stream{Host: "stream.example.com", Port: 9000, Codec: CodecMP3, Password: strings.Repeat("x", 65)}, "password: must be empty or between 10 and 64 characters"),
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.stream.Validate()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Validate() error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Validate() error = %v", err)
			}
		})
	}
}

func TestStreamTransportBehaviorByMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		stream       *Stream
		wantEndpoint string
	}{
		{
			name:         "legacy caller uses remote endpoint",
			stream:       &Stream{Host: "stream.example.com"},
			wantEndpoint: "stream.example.com:0",
		},
		{
			name:         "listener uses default bind host",
			stream:       &Stream{Mode: StreamModeListener},
			wantEndpoint: "0.0.0.0:0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.stream.Endpoint(); got != tt.wantEndpoint {
				t.Errorf("Endpoint() = %q, want %q", got, tt.wantEndpoint)
			}
		})
	}
}

func TestWSRuntimeStatusCarriesArchiveHealth(t *testing.T) {
	data, err := json.Marshal(WSRuntimeStatus{
		Uploads:          UploadBacklog{Pending: 3, Overdue: 1, Failed: 2, Lost: 4},
		RecordingStorage: []RecordingStorageStatus{{Path: "/rec", AvailableBytes: 5, Low: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Uploads          map[string]int   `json:"uploads"`
		RecordingStorage []map[string]any `json:"recording_storage"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"pending": 3, "overdue": 1, "failed": 2, "lost": 4}
	for k, v := range want {
		if got.Uploads[k] != v {
			t.Errorf("uploads.%s = %d, want %d", k, got.Uploads[k], v)
		}
	}
	if len(got.RecordingStorage) != 1 || got.RecordingStorage[0]["path"] != "/rec" || got.RecordingStorage[0]["low"] != true {
		t.Errorf("recording_storage = %v, want one low /rec entry", got.RecordingStorage)
	}
}
