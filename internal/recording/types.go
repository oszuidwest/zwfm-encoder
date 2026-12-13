// Package recording provides audio recording with S3 upload capabilities.
package recording

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
)

// Sentinel errors for recording operations.
var (
	// ErrHourlyRecorderNotControllable is returned when trying to start/stop an hourly recorder via API.
	ErrHourlyRecorderNotControllable = errors.New("hourly recorders cannot be started/stopped via API")

	// ErrAlreadyRecording is returned when trying to start a recorder that is already recording.
	ErrAlreadyRecording = errors.New("recorder is already recording")

	// ErrNotRecording is returned when trying to stop a recorder that is not recording.
	ErrNotRecording = errors.New("recorder is not recording")

	// ErrRecorderStopping is returned when trying to start a recorder that is still stopping.
	ErrRecorderStopping = errors.New("recorder is stopping")

	// ErrRecorderDisabled is returned when trying to start a disabled recorder.
	ErrRecorderDisabled = errors.New("recorder is disabled")

	// ErrManagerNotRunning is returned when trying to start a recorder while recording is stopped.
	ErrManagerNotRunning = errors.New("recording is not running")

	// ErrRecorderNotFound is returned for a recorder ID the manager does not have.
	ErrRecorderNotFound = errors.New("recorder not found")
)

// S3Config is the configuration for S3-compatible storage.
type S3Config struct {
	Endpoint        string `json:"endpoint,omitempty"`
	Bucket          string `json:"bucket,omitempty"`
	AccessKeyID     string `json:"access_key_id,omitempty"`
	SecretAccessKey string `json:"secret_access_key,omitempty"`
}

const (
	// LinuxStateRecordingDir is the systemd StateDirectory-backed recording spool path.
	LinuxStateRecordingDir = "/var/lib/encoder/recordings"
)

// DefaultSpoolDir returns the platform default directory for recording spool state.
func DefaultSpoolDir() string {
	switch runtime.GOOS {
	case "windows":
		return filepath.Join(util.WindowsDataDir(), "recordings")
	case "darwin":
		// Per user, not the shared /tmp where another user could plant upload
		// tickets. Without a home directory it falls through to a root-only path.
		if configDir, err := os.UserConfigDir(); err == nil {
			return filepath.Join(configDir, "encoder", "recordings")
		}
	}
	return LinuxStateRecordingDir
}

// RecorderToS3Config extracts S3 configuration from a Recorder.
func RecorderToS3Config(r *types.Recorder) *S3Config {
	return &S3Config{
		Endpoint:        r.S3Endpoint,
		Bucket:          r.S3Bucket,
		AccessKeyID:     r.S3AccessKeyID,
		SecretAccessKey: r.S3SecretAccessKey,
	}
}
