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
			// The listener's empty host is saved as the default, which the
			// caller's stream must then show.
			stream := &types.Stream{Mode: types.StreamModeListener, Port: 9000, Codec: types.CodecMP3, Password: "saved-secret-1"}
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
			editedStream.Password, editedStream.Host, editedStream.CreatedAt = tt.secret, "", 0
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

// saveRotationThenKeep saves rotated and, while that save waits for its
// directory sync, starts a save that leaves the value empty to keep it. Use it
// only in serial tests: it replaces the package-wide directory sync hook.
func saveRotationThenKeep(t *testing.T, rotated string, save func(value string) error) {
	t.Helper()
	syncing, release := holdDirSync(t)
	start := func(value string) <-chan error {
		done := make(chan error, 1)
		go func() { done <- save(value) }()
		return done
	}
	rotation := start(rotated)
	select {
	case <-syncing:
	case err := <-rotation:
		t.Fatalf("rotation = %v before the directory sync", err)
	}
	// Starts while the rotation is saved but not yet in effect.
	kept := start("")
	time.Sleep(50 * time.Millisecond)
	release()
	for _, done := range []<-chan error{rotation, kept} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestKeptPasswordAndS3SecretAreTheOnesSavedLast(t *testing.T) {
	cfg, _ := newLoadedConfig(t)
	stream := &types.Stream{Host: "localhost", Port: 9000, Codec: types.CodecMP3, Password: "saved-secret-1"}
	recorder := newNamedRecorder(t, "Studio")
	recorder.S3SecretAccessKey = "saved-secret-1"
	if err := errors.Join(cfg.AddStream(stream), cfg.AddRecorder(recorder)); err != nil {
		t.Fatal(err)
	}
	saveRotationThenKeep(t, "rotated-secret", func(password string) error {
		edited := *stream
		edited.Password = password
		return cfg.UpdateStream(&edited, false)
	})
	saveRotationThenKeep(t, "rotated-secret", func(secret string) error {
		edited := *recorder
		edited.S3SecretAccessKey = secret
		return cfg.UpdateRecorder(&edited, false)
	})
	if password, secret := cfg.Stream(stream.ID).Password, cfg.Recorder(recorder.ID).S3SecretAccessKey; password != "rotated-secret" || secret != "rotated-secret" {
		t.Fatalf("password %q, S3 secret %q, want the rotations saved before the edits that kept them", password, secret)
	}
}

func TestKeptWebhookAndGraphSecretAreTheOnesSavedLast(t *testing.T) {
	cfg, _ := newLoadedConfig(t)
	save := func(secret string) error {
		update := minimalValidUpdate()
		update.WebhookURL, update.GraphClientSecret = secret, secret
		_, err := cfg.ApplySettings(update, false)
		return err
	}
	if err := save("https://hooks.example.com/old-token"); err != nil {
		t.Fatal(err)
	}
	const rotated = "https://hooks.example.com/rotated-token"
	saveRotationThenKeep(t, rotated, save)
	if got := cfg.Snapshot(); got.WebhookURL != rotated || got.GraphClientSecret != rotated {
		t.Fatalf("webhook URL %q, Graph secret %q, want the rotation saved before the save that kept it", got.WebhookURL, got.GraphClientSecret)
	}
}
