package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/silencedump"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestWebhookChannelSendPayloads(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		send func(*WebhookChannel, *config.Snapshot) error
		want map[string]any
	}{
		{
			name: "silence start",
			send: func(channel *WebhookChannel, cfg *config.Snapshot) error {
				return channel.SendSilenceStart(context.Background(), cfg, -48.5, -52.3)
			},
			want: map[string]any{
				"event":          "silence_start",
				"level_left_db":  -48.5,
				"level_right_db": -52.3,
				"threshold":      -40.0,
			},
		},
		{
			name: "silence end",
			send: func(channel *WebhookChannel, cfg *config.Snapshot) error {
				return channel.SendSilenceEnd(context.Background(), cfg, 65000, -12.3, -14.1)
			},
			want: map[string]any{
				"event":               "silence_end",
				"silence_duration_ms": float64(65000),
				"level_left_db":       -12.3,
				"level_right_db":      -14.1,
				"threshold":           -40.0,
			},
		},
		{
			name: "channel imbalance start",
			send: func(channel *WebhookChannel, cfg *config.Snapshot) error {
				// Right louder: signed balance and magnitude differ, so a swap fails.
				return channel.SendChannelImbalanceStart(context.Background(), cfg, ChannelImbalanceData{
					LevelL: -30, LevelR: -6, BalanceDB: -24, ImbalanceDB: 24, ThresholdDB: 12,
				})
			},
			// A start has no duration yet; duration_ms must be absent.
			want: map[string]any{
				"event":          "channel_imbalance_start",
				"level_left_db":  -30.0,
				"level_right_db": -6.0,
				"balance_db":     -24.0,
				"imbalance_db":   24.0,
				"threshold":      12.0,
				"duration_ms":    nil,
			},
		},
		{
			name: "channel imbalance end",
			send: func(channel *WebhookChannel, cfg *config.Snapshot) error {
				return channel.SendChannelImbalanceEnd(context.Background(), cfg, ChannelImbalanceData{
					LevelL: -8, LevelR: -9.5, ThresholdDB: 12, DurationMs: 180000,
				})
			},
			// A zero balance must still be sent.
			want: map[string]any{
				"event":          "channel_imbalance_end",
				"level_left_db":  -8.0,
				"level_right_db": -9.5,
				"balance_db":     0.0,
				"duration_ms":    float64(180000),
				"imbalance_db":   0.0,
				"threshold":      12.0,
			},
		},
		{
			name: "input lost",
			send: func(channel *WebhookChannel, cfg *config.Snapshot) error {
				return channel.SendInputLost(context.Background(), cfg, InputData{Input: "hw:1", Error: "device gone", DurationMs: 42000})
			},
			want: map[string]any{"event": "input_lost", "input": "hw:1", "last_error": "device gone"},
		},
		{
			name: "input restored",
			send: func(channel *WebhookChannel, cfg *config.Snapshot) error {
				return channel.SendInputRestored(context.Background(), cfg, InputData{Input: "hw:1", Error: "device gone", DurationMs: 42000})
			},
			want: map[string]any{"event": "input_restored", "input": "hw:1", "duration_ms": float64(42000)},
		},
		{
			name: "uploads overdue",
			send: func(channel *WebhookChannel, cfg *config.Snapshot) error {
				return channel.SendUploadsOverdue(context.Background(), cfg, &UploadsOverdueData{
					Count:     3,
					Oldest:    time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC),
					Recorders: []string{"Archive", "Studio"},
					LastError: "request timed out",
				})
			},
			want: map[string]any{
				"event": "upload_overdue",
				"message": "3 recordings have waited more than 2 hours for S3 (oldest since 2026-10-22T08:00:00Z; " +
					"recorders: Archive, Studio). Last error: request timed out",
				"overdue_uploads": float64(3),
				"oldest_upload":   "2026-10-22T08:00:00Z",
				"recorders":       []any{"Archive", "Studio"},
				"last_error":      "request timed out",
			},
		},
		{
			name: "uploads overdue cleared",
			send: func(channel *WebhookChannel, cfg *config.Snapshot) error {
				return channel.SendUploadsOverdue(context.Background(), cfg, &UploadsOverdueData{})
			},
			want: map[string]any{
				"event":   "upload_overdue_cleared",
				"message": "All overdue recordings have been uploaded.",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			payload := captureWebhookPayload(t, func(webhookURL string) error {
				return tt.send(&WebhookChannel{}, &config.Snapshot{
					WebhookURL:       webhookURL,
					SilenceThreshold: -40,
				})
			})
			assertWebhookPayload(t, payload, tt.want)
		})
	}
}

func TestSendWebhookTestPayload(t *testing.T) {
	t.Parallel()

	payload := captureWebhookPayload(t, func(webhookURL string) error {
		return SendWebhookTest(webhookURL, "ZuidWest FM")
	})
	assertWebhookPayload(t, payload, map[string]any{
		"event":   "test",
		"message": "This is a test notification from ZuidWest FM",
	})
}

func TestWebhookChannelRejectsNonSuccessStatus(t *testing.T) {
	t.Parallel()

	for _, status := range []int{
		http.StatusMultipleChoices,
		http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect,
		http.StatusInternalServerError,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/target" {
					t.Error("webhook followed redirect")
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.Header().Set("Location", "/target")
				w.WriteHeader(status)
			}))
			defer server.Close()

			err := (&WebhookChannel{}).SendSilenceStart(context.Background(), &config.Snapshot{
				WebhookURL: server.URL,
			}, -48, -52)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("status %d", status)) {
				t.Fatalf("SendSilenceStart() error = %v, want status %d", err, status)
			}
		})
	}
}

func TestSendWebhookErrorsLeaveOutURL(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for webhookURL, want := range map[string]string{
		"http://127.0.0.1/token":       "failed to send webhook request: context canceled",
		"http://127.0.0.1/token?a#%zz": `failed to create webhook request: invalid URL escape "%zz"`,
	} {
		if err := sendWebhook(ctx, webhookURL, &WebhookPayload{}); err == nil || err.Error() != want {
			t.Errorf("sendWebhook error = %v, want %s", err, want)
		}
	}
}

func TestWebhookChannelSubscribesOnlyToEnabledEvents(t *testing.T) {
	t.Parallel()

	assertSubscribesOnlyToEnabledEvents(t, &WebhookChannel{}, true, func(events types.EventSubscriptions, configured bool) *config.Snapshot {
		cfg := &config.Snapshot{WebhookEvents: events}
		if configured {
			cfg.WebhookURL = "http://127.0.0.1/webhook"
		}
		return cfg
	})
}

func TestWebhookDumpPayloadSendsRecording(t *testing.T) {
	t.Parallel()
	send := func(contents string) map[string]any {
		t.Helper()
		data := &AudioDumpData{Result: &silencedump.EncodeResult{Filename: "dump.mp3", Data: []byte(contents)}}
		return captureWebhookPayload(t, func(webhookURL string) error {
			return sendWebhookDumpReady(t.Context(), webhookURL, data)
		})
	}
	assertWebhookPayload(t, send("m"), map[string]any{
		"audio_dump_base64": "bQ==", "audio_dump_filename": "dump.mp3", "audio_dump_size_bytes": float64(1),
	})
	assertWebhookPayload(t, send(""), map[string]any{
		"audio_dump_base64": nil, "audio_dump_filename": nil, "audio_dump_size_bytes": nil, "audio_dump_error": nil,
	})
}

func captureWebhookPayload(t *testing.T, send func(string) error) map[string]any {
	t.Helper()

	payloads := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", got)
		}

		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode webhook payload: %v", err)
		}
		payloads <- payload
	}))
	defer server.Close()

	if err := send(server.URL); err != nil {
		t.Fatalf("send webhook: %v", err)
	}
	return awaitCall(t, payloads, "webhook payload")
}

func assertWebhookPayload(t *testing.T, payload, want map[string]any) {
	t.Helper()

	for key, wantValue := range want {
		// A nil want means the key must be absent, not present as null.
		if wantValue == nil {
			if got, ok := payload[key]; ok {
				t.Errorf("payload[%q] = %v, want key absent", key, got)
			}
			continue
		}
		if got := payload[key]; !reflect.DeepEqual(got, wantValue) {
			t.Errorf("payload[%q] = %v, want %v", key, got, wantValue)
		}
	}
	timestamp, ok := payload["timestamp"].(string)
	if !ok {
		t.Fatalf("payload timestamp = %v, want RFC3339 string", payload["timestamp"])
	}
	if _, err := time.Parse(time.RFC3339, timestamp); err != nil {
		t.Errorf("payload timestamp %q is not RFC3339: %v", timestamp, err)
	}
}

func TestWebhookChannelImbalanceDumpPayload(t *testing.T) {
	t.Parallel()

	// Right louder: signed balance and magnitude differ, so a swap fails.
	balanceDB, imbalanceDB := -24.0, 24.0
	data := AudioDumpData{
		Trigger:     silencedump.TriggerChannelImbalance,
		LevelL:      -30,
		LevelR:      -6,
		BalanceDB:   &balanceDB,
		ImbalanceDB: &imbalanceDB,
		ThresholdDB: 12,
		DurationMs:  30000,
	}
	payload := captureWebhookPayload(t, func(webhookURL string) error {
		return sendWebhookDumpReady(context.Background(), webhookURL, &data)
	})
	assertWebhookPayload(t, payload, map[string]any{
		"event":        "audio_dump_ready",
		"trigger":      "channel_imbalance",
		"duration_ms":  float64(30000),
		"threshold":    12.0,
		"balance_db":   -24.0,
		"imbalance_db": 24.0,
		// Only silence dumps carry silence_duration_ms.
		"silence_duration_ms": nil,
	})
}
