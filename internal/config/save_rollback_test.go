package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
)

func TestCommittedSaveFailureKeepsMemoryAlignedWithDisk(t *testing.T) {
	// Keep this test serial: the injected directory-sync failure is package-wide.
	cfg, path := newLoadedConfig(t)
	failure := errors.New("directory sync failed")
	syncConfigDir = func(string) error { return failure }
	t.Cleanup(func() { syncConfigDir = syncDirPath })
	for _, mutate := range []func() error{
		func() error {
			return cfg.AddStream(&types.Stream{Host: "localhost", Port: 9000, Codec: types.CodecMP3})
		},
		func() error { return cfg.AddRecorder(newNamedRecorder(t, "Saved")) },
	} {
		if err := mutate(); !errors.Is(err, ErrSaveCommitted) || !errors.Is(err, failure) {
			t.Fatalf("post-commit failure = %v, want committed state and original error", err)
		}
		reloaded := New(path)
		mustLoad(t, reloaded)
		if !reflect.DeepEqual(reloaded.Snapshot(), cfg.Snapshot()) {
			t.Fatal("durability error rolled memory back after the disk replacement committed")
		}
	}
}

func TestStreamAndRecorderMutationsRollBackAfterSaveFailure(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"add stream", "update stream", "remove stream", "add recorder", "update recorder", "remove recorder"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			cfg, _ := newLoadedConfig(t)
			for i := range 2 {
				stream := &types.Stream{Host: "localhost", Port: 9000 + i, Codec: types.CodecMP3}
				if err := cfg.AddStream(stream); err != nil {
					t.Fatal(err)
				}
				name := []string{"One", "Two"}[i]
				if err := cfg.AddRecorder(newNamedRecorder(t, name)); err != nil {
					t.Fatal(err)
				}
			}
			before := cfg.Snapshot()
			blocked := filepath.Join(t.TempDir(), "file-not-directory")
			if err := os.WriteFile(blocked, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cfg.filePath = filepath.Join(blocked, "config.json")
			stream, recorder := before.Streams[0], before.Recorders[0]
			var err error
			switch operation {
			case "add stream":
				err = cfg.AddStream(&types.Stream{Host: "new-host", Port: 9010, Codec: types.CodecMP3})
			case "update stream":
				stream.Host = "new-host"
				err = cfg.UpdateStream(&stream, false)
			case "remove stream":
				err = cfg.RemoveStream(stream.ID)
			case "add recorder":
				err = cfg.AddRecorder(newNamedRecorder(t, "Three"))
			case "update recorder":
				recorder.Name = "Changed"
				err = cfg.UpdateRecorder(&recorder, false)
			case "remove recorder":
				err = cfg.RemoveRecorder(recorder.ID)
			}
			if err == nil {
				t.Fatal("mutation succeeded despite blocked persistence")
			}
			if !reflect.DeepEqual(cfg.Snapshot(), before) {
				t.Fatal("failed save changed in-memory configuration")
			}
		})
	}
}

func TestFailedSettingsSavesKeepMemoryUnchanged(t *testing.T) {
	cfg, _ := newLoadedConfig(t)
	key := cfg.RecordingAPIKey()
	settings := cfg.Snapshot()
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.filePath = filepath.Join(blocked, "config.json")
	if err := cfg.SetRecordingAPIKey("unsaved-key"); err == nil || cfg.RecordingAPIKey() != key {
		t.Fatalf("SetRecordingAPIKey = %v, key %q; want failure keeping %q", err, cfg.RecordingAPIKey(), key)
	}
	update := &SettingsUpdate{
		AudioInput: "unsaved", SilenceThreshold: -30, SilenceDurationMs: 1000, SilenceRecoveryMs: 1000, PeakHoldMs: 1000,
		ChannelImbalanceThreshold:   settings.ChannelImbalanceThreshold,
		ChannelImbalanceDurationMs:  settings.ChannelImbalanceDurationMs,
		ChannelImbalanceRecoveryMs:  settings.ChannelImbalanceRecoveryMs,
		RecordingMaxDurationMinutes: settings.RecordingMaxDurationMinutes,
	}
	if errs := update.Validate(); len(errs) > 0 {
		t.Fatalf("invalid test settings: %v", errs)
	}
	if _, err := cfg.ApplySettings(update, true); err == nil || !reflect.DeepEqual(cfg.Snapshot(), settings) {
		t.Fatalf("ApplySettings = %v; want failure keeping the previous configuration", err)
	}
}

func TestReadersDoNotWaitForStorage(t *testing.T) {
	// Keep this test serial: the injected directory sync is package-wide.
	cfg, _ := newLoadedConfig(t)
	before := cfg.DetectorSettings()
	syncing, release := make(chan struct{}), make(chan struct{})
	syncConfigDir = func(string) error {
		close(syncing)
		<-release
		return nil
	}
	t.Cleanup(func() { syncConfigDir = syncDirPath })

	update := minimalValidUpdate()
	update.SilenceThreshold = before.SilenceThreshold - 10
	beforeInput := cfg.AudioInput()
	update.AudioInput = beforeInput + "-changed"
	saved := make(chan error, 1)
	go func() {
		_, err := cfg.ApplySettings(update, true)
		saved <- err
	}()
	select {
	case <-syncing:
	case err := <-saved:
		t.Fatalf("ApplySettings() = %v before the directory sync", err)
	}

	type reading struct {
		detector             DetectorSettingsSnapshot
		snapshotInput, input string
	}
	read := make(chan reading, 1)
	go func() {
		read <- reading{cfg.DetectorSettings(), cfg.Snapshot().AudioInput, cfg.AudioInput()}
	}()
	select {
	case got := <-read:
		if got.detector != before || got.snapshotInput != beforeInput || got.input != beforeInput {
			t.Errorf("readers during save = %+v, want the committed %+v and input %q", got, before, beforeInput)
		}
	case <-time.After(time.Second):
		t.Error("config readers waited for storage to confirm a save")
	}
	close(release)
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if got := cfg.DetectorSettings().SilenceThreshold; got != update.SilenceThreshold {
		t.Fatalf("SilenceThreshold after save = %v, want %v", got, update.SilenceThreshold)
	}
	if got := cfg.Snapshot().AudioInput; got != update.AudioInput || cfg.AudioInput() != update.AudioInput {
		t.Fatalf("audio input after save = %q, want %q", got, update.AudioInput)
	}
}

func TestConcurrentChangesAreAllKept(t *testing.T) {
	t.Parallel()
	cfg, path := newLoadedConfig(t)
	const streams = 8
	var wg sync.WaitGroup
	for i := range streams {
		wg.Go(func() {
			if err := cfg.AddStream(&types.Stream{Host: "localhost", Port: 9000 + i, Codec: types.CodecMP3}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	reloaded := New(path)
	mustLoad(t, reloaded)
	saved, live := reloaded.ConfiguredStreams(), cfg.ConfiguredStreams()
	if !reflect.DeepEqual(saved, live) {
		t.Fatalf("saved streams %+v differ from live streams %+v", saved, live)
	}
	if len(saved) != streams {
		t.Fatalf("saved %d streams, want %d", len(saved), streams)
	}
	for i := range streams {
		if !slices.ContainsFunc(saved, func(s types.Stream) bool { return s.Port == 9000+i }) {
			t.Errorf("stream on port %d was lost", 9000+i)
		}
	}
}
