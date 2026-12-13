package config

import (
	"errors"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestApplySettingsResolvesAgainstSavedSettings(t *testing.T) {
	t.Parallel()
	cfg, _ := newLoadedConfig(t)
	seed := minimalValidUpdate()
	seed.AudioInput = "saved-input"
	seed.WebhookURL = "https://hooks.example.com/saved"
	seed.GraphClientSecret = "saved-secret"
	if _, err := cfg.ApplySettings(seed, true); err != nil {
		t.Fatal(err)
	}

	update := minimalValidUpdate()
	update.AudioInput = "new-input"
	if changed, err := cfg.ApplySettings(update, false); !errors.Is(err, ErrAudioInputUnchecked) || changed {
		t.Fatalf("unchecked input change = (%v, %v), want ErrAudioInputUnchecked", changed, err)
	}
	if got := cfg.AudioInput(); got != seed.AudioInput {
		t.Fatalf("AudioInput() after a refused change = %q, want %q", got, seed.AudioInput)
	}
	if changed, err := cfg.ApplySettings(update, true); err != nil || !changed {
		t.Fatalf("checked input change = (%v, %v), want a reported change", changed, err)
	}
	snap := cfg.Snapshot()
	if snap.WebhookURL != seed.WebhookURL || snap.GraphClientSecret != seed.GraphClientSecret {
		t.Fatalf("empty hidden values replaced the saved ones: webhook %q, secret %q", snap.WebhookURL, snap.GraphClientSecret)
	}

	update.ClearWebhookURL, update.ClearGraphClientSecret = true, true
	if changed, err := cfg.ApplySettings(update, false); err != nil || changed {
		t.Fatalf("unchanged input = (%v, %v), want no change and no check", changed, err)
	}
	if snap := cfg.Snapshot(); snap.WebhookURL != "" || snap.GraphClientSecret != "" {
		t.Fatalf("clear flags kept webhook %q, secret %q", snap.WebhookURL, snap.GraphClientSecret)
	}
}

func TestUpdatesKeepSavedSecrets(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		secret string
		clear  bool
		want   string
	}{
		{name: "keep when empty", want: "saved-secret-1"},
		{name: "replace when set", secret: "new-secret-12", want: "new-secret-12"},
		{name: "clear when flagged", clear: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg, _ := newLoadedConfig(t)
			stream := &types.Stream{Host: "localhost", Port: 9000, Codec: types.CodecMP3, Password: "saved-secret-1"}
			if err := cfg.AddStream(stream); err != nil {
				t.Fatal(err)
			}
			recorder := newNamedRecorder(t, "Studio")
			recorder.S3Bucket, recorder.S3AccessKeyID, recorder.S3SecretAccessKey = "bucket", "key", "saved-secret-1"
			if !tt.clear {
				recorder.StorageMode = types.StorageBoth // S3 needs a secret, so clearing it needs local storage.
			}
			if err := cfg.AddRecorder(recorder); err != nil {
				t.Fatal(err)
			}

			editedStream := *stream
			editedStream.Password, editedStream.CreatedAt = tt.secret, 0
			if err := cfg.UpdateStream(&editedStream, tt.clear); err != nil {
				t.Fatal(err)
			}
			editedRecorder := *recorder
			editedRecorder.S3SecretAccessKey, editedRecorder.CreatedAt = tt.secret, 0
			if err := cfg.UpdateRecorder(&editedRecorder, tt.clear); err != nil {
				t.Fatal(err)
			}

			savedStream, savedRecorder := cfg.Stream(stream.ID), cfg.Recorder(recorder.ID)
			if savedStream.Password != tt.want || savedRecorder.S3SecretAccessKey != tt.want {
				t.Fatalf("saved password %q, S3 secret %q, want %q", savedStream.Password, savedRecorder.S3SecretAccessKey, tt.want)
			}
			if savedStream.CreatedAt != stream.CreatedAt || savedRecorder.CreatedAt != recorder.CreatedAt {
				t.Fatal("an update replaced CreatedAt")
			}
			if editedStream != *savedStream || editedRecorder != *savedRecorder {
				t.Fatal("the updated stream or recorder does not match what was saved")
			}
		})
	}
}

func TestKeptPasswordIsTheOneSavedLast(t *testing.T) {
	cfg, _ := newLoadedConfig(t)
	stream := &types.Stream{Host: "localhost", Port: 9000, Codec: types.CodecMP3, Password: "saved-secret-1"}
	if err := cfg.AddStream(stream); err != nil {
		t.Fatal(err)
	}
	syncing, release := holdDirSync(t)

	edit := func(password string) <-chan error {
		done := make(chan error, 1)
		edited := *stream
		edited.Password = password
		go func() { done <- cfg.UpdateStream(&edited, false) }()
		return done
	}
	rotated := edit("rotated-secret")
	select {
	case <-syncing:
	case err := <-rotated:
		t.Fatalf("UpdateStream() = %v before the directory sync", err)
	}
	// Starts while the rotation is saved but not yet in effect.
	kept := edit("")
	time.Sleep(50 * time.Millisecond)
	release()
	for _, done := range []<-chan error{rotated, kept} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got := cfg.Stream(stream.ID).Password; got != "rotated-secret" {
		t.Fatalf("password = %q, want the rotation saved before the edit that kept it", got)
	}
}

func TestKeptWebhookIsTheOneSavedLast(t *testing.T) {
	cfg, _ := newLoadedConfig(t)
	seed := minimalValidUpdate()
	seed.WebhookURL = "https://hooks.example.com/old-token"
	if _, err := cfg.ApplySettings(seed, true); err != nil {
		t.Fatal(err)
	}
	syncing, release := holdDirSync(t)

	save := func(webhookURL string) <-chan error {
		done := make(chan error, 1)
		update := minimalValidUpdate()
		update.AudioInput = seed.AudioInput
		update.WebhookURL = webhookURL
		go func() {
			_, err := cfg.ApplySettings(update, false)
			done <- err
		}()
		return done
	}
	rotated := save("https://hooks.example.com/rotated-token")
	select {
	case <-syncing:
	case err := <-rotated:
		t.Fatalf("ApplySettings() = %v before the directory sync", err)
	}
	// Starts while the rotation is saved but not yet in effect.
	kept := save("")
	time.Sleep(50 * time.Millisecond)
	release()
	for _, done := range []<-chan error{rotated, kept} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got := cfg.Snapshot().WebhookURL; got != "https://hooks.example.com/rotated-token" {
		t.Fatalf("webhook URL = %q, want the rotation saved before the save that kept it", got)
	}
}

func TestUpdateStreamReturnsTheSavedStream(t *testing.T) {
	t.Parallel()
	cfg, _ := newLoadedConfig(t)
	stream := &types.Stream{Mode: types.StreamModeListener, Port: 9000, Codec: types.CodecMP3}
	if err := cfg.AddStream(stream); err != nil {
		t.Fatal(err)
	}
	edited := *stream
	edited.Host = ""
	if err := cfg.UpdateStream(&edited, false); err != nil {
		t.Fatal(err)
	}
	if saved := cfg.Stream(stream.ID); edited != *saved {
		t.Fatalf("UpdateStream left %+v, saved %+v", edited, *saved)
	}
}
