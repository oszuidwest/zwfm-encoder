package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/audio"
	"github.com/oszuidwest/zwfm-encoder/internal/config"
	"github.com/oszuidwest/zwfm-encoder/internal/encoder"
	"github.com/oszuidwest/zwfm-encoder/internal/eventlog"
	"github.com/oszuidwest/zwfm-encoder/internal/notify"
	"github.com/oszuidwest/zwfm-encoder/internal/recording"
	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
	"github.com/oszuidwest/zwfm-encoder/internal/validation"
)

func (s *Server) writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		slog.Error("failed to encode JSON response", "error", err)
	}
}

func (s *Server) writeError(w http.ResponseWriter, status int, message string) {
	s.writeJSON(w, status, map[string]string{"error": message})
}

func (s *Server) writeMessage(w http.ResponseWriter, message string) {
	s.writeJSON(w, http.StatusOK, map[string]string{"message": message})
}

func (s *Server) writeNoContent(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeConfigError(w http.ResponseWriter, err error) {
	if errors.Is(err, config.ErrSaveCommitted) {
		s.broadcastConfigChanged()
		w.Header().Set("X-Config-Committed", "true")
		s.writeError(w, http.StatusInternalServerError, err.Error()+"; reload the page to see the saved configuration, resolve the error and restart the encoder application")
		return
	}
	if errors.Is(err, config.ErrStreamNotFound) || errors.Is(err, config.ErrRecorderNotFound) {
		s.writeError(w, http.StatusNotFound, err.Error())
		return
	}
	if errors.Is(err, config.ErrInvalidStreamConfig) || errors.Is(err, config.ErrInvalidRecorderConfig) {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, encoder.ErrRecordingNotAvailable) {
		s.writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	s.writeError(w, http.StatusInternalServerError, err.Error())
}

// maxRequestBodySize limits JSON request bodies to 1MB.
const maxRequestBodySize = 1 << 20

// parseJSON parses JSON from the request body into type T and reports whether parsing succeeded.
// Limits request body size to prevent denial of service attacks.
func parseJSON[T any](s *Server, w http.ResponseWriter, r *http.Request) (T, bool) {
	var v T
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodySize)
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid JSON: "+err.Error())
		return v, false
	}
	return v, true
}

// redactSlice maps each element through redact, taking the address so large
// structs are not copied by value.
func redactSlice[T, R any](items []T, redact func(*T) R) []R {
	resp := make([]R, len(items))
	for i := range items {
		resp[i] = redact(&items[i])
	}
	return resp
}

func redactStream(stream *types.Stream) types.StreamResponse {
	return types.StreamResponse{
		ID:          stream.ID,
		Enabled:     stream.Enabled,
		Mode:        stream.ModeOrDefault(),
		Host:        stream.Host,
		Port:        stream.Port,
		HasPassword: stream.Password != "",
		StreamID:    stream.StreamID,
		Codec:       stream.Codec,
		Bitrate:     stream.Bitrate,
		CreatedAt:   stream.CreatedAt,
	}
}

func redactRecorder(recorder *types.Recorder) types.RecorderResponse {
	return types.RecorderResponse{
		ID:            recorder.ID,
		Name:          recorder.Name,
		Enabled:       recorder.Enabled,
		Codec:         recorder.Codec,
		Bitrate:       recorder.Bitrate,
		RecordingMode: recorder.RecordingMode,
		StorageMode:   recorder.StorageMode,
		LocalPath:     recorder.LocalPath,
		S3Endpoint:    recorder.S3Endpoint,
		S3Bucket:      recorder.S3Bucket,
		S3AccessKeyID: recorder.S3AccessKeyID,
		HasS3Secret:   recorder.S3SecretAccessKey != "",
		RetentionDays: recorder.RetentionDays,
		CreatedAt:     recorder.CreatedAt,
	}
}

func validateRecorderLocalPath(recorder *types.Recorder) error {
	if recorder.StorageMode == types.StorageS3 {
		return nil
	}
	if err := util.ValidatePath("local_path", recorder.LocalPath); err != nil {
		return err
	}
	if err := util.CheckPathWritable(recorder.LocalPath); err != nil {
		return fmt.Errorf("local_path: %w", err)
	}
	return nil
}

// handleAPIConfig returns the full configuration for the frontend.
func (s *Server) handleAPIConfig(w http.ResponseWriter, r *http.Request) {
	cfg := s.config.Snapshot()

	resp := types.APIConfigResponse{
		// Audio
		AudioInput: cfg.AudioInput,
		Devices:    audio.Devices(),
		Platform:   runtime.GOOS,

		// Silence detection
		SilenceThreshold:  cfg.SilenceThreshold,
		SilenceDurationMs: cfg.SilenceDurationMs,
		SilenceRecoveryMs: cfg.SilenceRecoveryMs,
		PeakHoldMs:        cfg.PeakHoldMs,
		SilenceDump: types.SilenceDumpConfig{
			Enabled:       cfg.SilenceDumpEnabled,
			RetentionDays: cfg.SilenceDumpRetentionDays,
		},

		// Channel imbalance detection
		ChannelImbalanceThreshold:  cfg.ChannelImbalanceThreshold,
		ChannelImbalanceDurationMs: cfg.ChannelImbalanceDurationMs,
		ChannelImbalanceRecoveryMs: cfg.ChannelImbalanceRecoveryMs,

		// Notifications - Webhook
		WebhookHasURL: cfg.WebhookURL != "",
		WebhookEvents: cfg.WebhookEvents,

		// Notifications - Zabbix
		ZabbixServer:       cfg.ZabbixServer,
		ZabbixPort:         cfg.ZabbixPort,
		ZabbixHost:         cfg.ZabbixHost,
		ZabbixSilenceKey:   cfg.ZabbixSilenceKey,
		ZabbixImbalanceKey: cfg.ZabbixImbalanceKey,
		ZabbixUploadKey:    cfg.ZabbixUploadKey,
		ZabbixEvents:       cfg.ZabbixEvents.ToZabbixEventSubscriptions(),

		// Notifications - Email
		GraphTenantID:    cfg.GraphTenantID,
		GraphClientID:    cfg.GraphClientID,
		GraphFromAddress: cfg.GraphFromAddress,
		GraphRecipients:  cfg.GraphRecipients,
		GraphHasSecret:   cfg.GraphClientSecret != "",
		EmailEvents:      cfg.EmailEvents,

		// Recording
		RecordingHasAPIKey:          cfg.RecordingAPIKey != "",
		RecordingMaxDurationMinutes: cfg.RecordingMaxDurationMinutes,

		// Entities
		Streams:   redactSlice(cfg.Streams, redactStream),
		Recorders: redactSlice(cfg.Recorders, redactRecorder),
	}

	s.writeJSON(w, http.StatusOK, resp)
}

// listAudioDevices is a variable so tests can set the devices a settings save
// may choose from.
var listAudioDevices = audio.RefreshDevices

// handleAPIDevices returns available audio devices, bypassing the device
// cache so an explicit refresh sees just-connected hardware.
func (s *Server) handleAPIDevices(w http.ResponseWriter, r *http.Request) {
	devices, err := audio.RefreshDevices()
	if err != nil {
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"devices": devices})
}

// handleAPISettings updates all settings atomically.
func (s *Server) handleAPISettings(w http.ResponseWriter, r *http.Request) {
	req, ok := parseJSON[config.SettingsUpdate](s, w, r)
	if !ok {
		return
	}

	cfg := s.config.Snapshot()
	audioInputChanged := req.AudioInput != cfg.AudioInput

	preserveHiddenSettings(&req, &cfg)

	errs := req.Validate()
	// ALSA runs a command for a device like file:"|cmd", so a new input must be
	// a listed device; an unchanged one (Dante, set in config.json) stays valid.
	if audioInputChanged {
		devices, err := listAudioDevices()
		if err != nil {
			s.writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
		if !slices.ContainsFunc(devices, func(d audio.Device) bool { return d.ID == req.AudioInput }) {
			errs = append(errs, "audio_input: must be a listed audio device")
		}
	}
	if len(errs) > 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]any{
			"errors": errs,
		})
		return
	}

	// Apply ALL settings atomically (single lock, single file write)
	err := s.config.ApplySettings(&req)
	if config.Committed(err) {
		s.encoder.ApplySettingsEffects()
		if audioInputChanged {
			s.encoder.RestartInBackground()
		}
	}
	if err != nil {
		s.writeConfigError(w, err)
		return
	}

	s.broadcastConfigChanged()
	s.writeNoContent(w)
}

// handleListStreams returns all configured streams.
func (s *Server) handleListStreams(w http.ResponseWriter, r *http.Request) {
	cfg := s.config.Snapshot()
	s.writeJSON(w, http.StatusOK, redactSlice(cfg.Streams, redactStream))
}

// handleGetStream returns a single stream by ID.
func (s *Server) handleGetStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	stream := s.config.Stream(id)
	if stream == nil {
		s.writeError(w, http.StatusNotFound, "Stream not found")
		return
	}
	s.writeJSON(w, http.StatusOK, redactStream(stream))
}

// StreamRequest contains fields for creating or updating streams.
type StreamRequest struct {
	// Enabled reports whether the stream is active.
	Enabled bool `json:"enabled"`
	// Mode selects whether the stream pushes to a remote listener or exposes a local listener.
	Mode types.StreamMode `json:"mode"`
	// Host is the SRT server hostname.
	Host string `json:"host"`
	// Port is the SRT server port.
	Port int `json:"port"`
	// Password is the SRT encryption passphrase.
	Password string `json:"password"` //nolint:gosec // G117: intentional field for SRT stream auth
	// ClearPassword removes the saved password when Password is empty.
	ClearPassword bool `json:"clear_password"`
	// StreamID identifies the stream at the destination server.
	StreamID string `json:"stream_id"`
	// Codec selects the audio codec.
	Codec types.Codec `json:"codec"`
	// Bitrate is the encoding bitrate in kbit/s (0 = codec default).
	Bitrate int `json:"bitrate"`
}

func streamRequestDefaults(req *StreamRequest) (types.StreamMode, types.Codec, string) {
	mode := req.Mode.OrDefault()
	codec := req.Codec
	if mode == types.StreamModeListener && codec == "" {
		codec = types.CodecOpus
	}
	host := strings.TrimSpace(req.Host)
	if mode == types.StreamModeListener && host == "" {
		host = types.DefaultListenerBindHost
	}
	return mode, codec, host
}

// handleCreateStream creates a new stream.
func (s *Server) handleCreateStream(w http.ResponseWriter, r *http.Request) {
	req, ok := parseJSON[StreamRequest](s, w, r)
	if !ok {
		return
	}
	password, err := preserveSecret(req.Password, "", req.ClearPassword, "clear_password", "password")
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mode, codec, host := streamRequestDefaults(&req)

	// AddStream stamps ID, CreatedAt, and Enabled.
	stream := &types.Stream{
		Mode:     mode,
		Host:     host,
		Port:     req.Port,
		Password: password,
		StreamID: req.StreamID,
		Codec:    codec, // Already validated by UnmarshalJSON when present
		Bitrate:  req.Bitrate,
	}

	// Validate first - client error
	if err := stream.Validate(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Persistence failures are server errors
	err = s.config.AddStream(stream)
	if config.Committed(err) && s.encoder.State() == types.StateRunning {
		if err := s.encoder.StartStream(stream.ID); err != nil {
			slog.Warn("failed to start new stream", "stream_id", stream.ID, "error", err)
		}
	}
	if err != nil {
		s.writeConfigError(w, err)
		return
	}

	s.broadcastConfigChanged()
	s.writeJSON(w, http.StatusCreated, redactStream(stream))
}

// handleUpdateStream replaces a stream by ID.
func (s *Server) handleUpdateStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing := s.config.Stream(id)
	if existing == nil {
		s.writeError(w, http.StatusNotFound, "Stream not found")
		return
	}

	req, ok := parseJSON[StreamRequest](s, w, r)
	if !ok {
		return
	}
	password, err := preserveSecret(req.Password, existing.Password, req.ClearPassword, "clear_password", "password")
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mode, codec, host := streamRequestDefaults(&req)

	// Full replacement - preserve only ID and CreatedAt.
	// For password: empty string means keep existing unless clear_password is true.
	updated := &types.Stream{
		ID:        id,
		Enabled:   req.Enabled,
		Mode:      mode,
		Host:      host,
		Port:      req.Port,
		Password:  password,
		StreamID:  req.StreamID,
		Codec:     codec,
		Bitrate:   req.Bitrate,
		CreatedAt: existing.CreatedAt,
	}

	// Validate first - client error
	if err := updated.Validate(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Persistence failures are server errors (not-found can happen on concurrent delete)
	err = s.config.UpdateStream(updated)
	if config.Committed(err) {
		// The encoder owns the delay and binds the delayed start to the current source run.
		s.encoder.RestartStream(id)
	}
	if err != nil {
		s.writeConfigError(w, err)
		return
	}

	s.broadcastConfigChanged()
	s.writeJSON(w, http.StatusOK, redactStream(updated))
}

// handleDeleteStream deletes a stream by ID.
func (s *Server) handleDeleteStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.config.Stream(id) == nil {
		s.writeError(w, http.StatusNotFound, "Stream not found")
		return
	}

	// Stop before removing the config: Stop emits stream_stopped for every
	// runtime state, which needs the configured name, and ends any pending retry.
	if err := s.encoder.StopStream(id); err != nil {
		//nolint:gosec // G706: structured logging of request-derived ID
		slog.Warn("failed to stop stream before delete", "stream_id", id, "error", err)
	}

	err := s.config.RemoveStream(id)
	// Catch any start that claimed the stream after the first stop.
	_ = s.encoder.StopStream(id)
	if err != nil {
		s.writeConfigError(w, err)
		return
	}

	s.broadcastConfigChanged()
	s.writeNoContent(w)
}

// handleListRecorders returns all configured recorders.
func (s *Server) handleListRecorders(w http.ResponseWriter, r *http.Request) {
	cfg := s.config.Snapshot()
	s.writeJSON(w, http.StatusOK, redactSlice(cfg.Recorders, redactRecorder))
}

// handleGetRecorder returns a single recorder by ID.
func (s *Server) handleGetRecorder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	recorder := s.config.Recorder(id)
	if recorder == nil {
		s.writeError(w, http.StatusNotFound, "Recorder not found")
		return
	}
	s.writeJSON(w, http.StatusOK, redactRecorder(recorder))
}

// RecorderRequest contains fields for creating or updating recorders.
type RecorderRequest struct {
	// Name is the recorder display name.
	Name string `json:"name"`
	// Enabled reports whether the recorder is active.
	Enabled bool `json:"enabled"`
	// Codec selects the recording codec.
	Codec types.Codec `json:"codec"`
	// Bitrate is the encoding bitrate in kbit/s (0 = codec default).
	Bitrate int `json:"bitrate"`
	// RecordingMode selects the recording mode.
	RecordingMode types.RecordingMode `json:"recording_mode"`
	// StorageMode selects local/S3 storage behavior.
	StorageMode types.StorageMode `json:"storage_mode"`
	// LocalPath is the local directory for recordings.
	LocalPath string `json:"local_path"`
	// S3Endpoint is the S3-compatible endpoint URL.
	S3Endpoint string `json:"s3_endpoint"`
	// S3Bucket is the target S3 bucket name.
	S3Bucket string `json:"s3_bucket"`
	// S3AccessKeyID is the S3 access key ID.
	S3AccessKeyID string `json:"s3_access_key_id"`
	// S3SecretAccessKey is the S3 secret for authentication.
	S3SecretAccessKey string `json:"s3_secret_access_key"`
	// ClearS3Secret removes the saved S3 secret when S3SecretAccessKey is empty.
	ClearS3Secret bool `json:"clear_s3_secret"`
	// RetentionDays is the number of days to retain recordings.
	RetentionDays int `json:"retention_days"`
}

// handleCreateRecorder creates a new recorder.
func (s *Server) handleCreateRecorder(w http.ResponseWriter, r *http.Request) {
	req, ok := parseJSON[RecorderRequest](s, w, r)
	if !ok {
		return
	}
	s3Secret, err := preserveSecret(
		req.S3SecretAccessKey,
		"",
		req.ClearS3Secret,
		"clear_s3_secret",
		"s3_secret_access_key",
	)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// AddRecorder stamps ID, CreatedAt, and Enabled.
	recorder := &types.Recorder{
		Name:              req.Name,
		Codec:             req.Codec, // Already validated by UnmarshalJSON
		Bitrate:           req.Bitrate,
		RecordingMode:     req.RecordingMode, // Already validated by UnmarshalJSON
		StorageMode:       req.StorageMode,   // Already validated by UnmarshalJSON
		LocalPath:         req.LocalPath,
		S3Endpoint:        req.S3Endpoint,
		S3Bucket:          req.S3Bucket,
		S3AccessKeyID:     req.S3AccessKeyID,
		S3SecretAccessKey: s3Secret,
		RetentionDays:     req.RetentionDays,
	}

	// Validate first - client error
	if err := recorder.Validate(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateRecorderLocalPath(recorder); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Persistence/manager failures are server errors
	if err := s.encoder.AddRecorder(recorder); err != nil {
		s.writeConfigError(w, err)
		return
	}

	s.broadcastConfigChanged()
	s.writeJSON(w, http.StatusCreated, redactRecorder(recorder))
}

// handleUpdateRecorder replaces a recorder by ID.
func (s *Server) handleUpdateRecorder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing := s.config.Recorder(id)
	if existing == nil {
		s.writeError(w, http.StatusNotFound, "Recorder not found")
		return
	}

	req, ok := parseJSON[RecorderRequest](s, w, r)
	if !ok {
		return
	}
	s3Secret, err := preserveSecret(
		req.S3SecretAccessKey,
		existing.S3SecretAccessKey,
		req.ClearS3Secret,
		"clear_s3_secret",
		"s3_secret_access_key",
	)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Full replacement; ID, CreatedAt and (in config) FilePrefix are preserved.
	// For S3 secret: empty string means keep existing unless clear_s3_secret is true.
	updated := &types.Recorder{
		ID:                id,
		Name:              req.Name,
		Enabled:           req.Enabled,
		Codec:             req.Codec,
		Bitrate:           req.Bitrate,
		RecordingMode:     req.RecordingMode,
		StorageMode:       req.StorageMode,
		LocalPath:         req.LocalPath,
		S3Endpoint:        req.S3Endpoint,
		S3Bucket:          req.S3Bucket,
		S3AccessKeyID:     req.S3AccessKeyID,
		S3SecretAccessKey: s3Secret,
		RetentionDays:     req.RetentionDays,
		CreatedAt:         existing.CreatedAt,
	}

	// Validate first - client error
	if err := updated.Validate(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateRecorderLocalPath(updated); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Persistence/manager failures are server errors (not-found can happen on concurrent delete)
	if err := s.encoder.UpdateRecorder(updated); err != nil {
		s.writeConfigError(w, err)
		return
	}

	s.broadcastConfigChanged()
	s.writeJSON(w, http.StatusOK, redactRecorder(updated))
}

// handleDeleteRecorder deletes a recorder by ID.
func (s *Server) handleDeleteRecorder(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.config.Recorder(id) == nil {
		s.writeError(w, http.StatusNotFound, "Recorder not found")
		return
	}

	if err := s.encoder.RemoveRecorder(id); err != nil {
		s.writeConfigError(w, err)
		return
	}

	s.broadcastConfigChanged()
	s.writeNoContent(w)
}

// doRecorderAction starts or stops a recorder and maps domain errors onto an
// HTTP status: unavailable recording support is 503, everything else 400.
// It returns 0 with an empty message on success. Shared by the session-auth
// and API-key recorder endpoints so the mapping lives in one place.
func (s *Server) doRecorderAction(id string, start bool) (status int, errMsg string) {
	var err error
	if start {
		if s.encoder.State() != types.StateRunning {
			return http.StatusBadRequest, "Encoder must be running to start recorder"
		}
		err = s.encoder.StartRecorder(id)
	} else {
		err = s.encoder.StopRecorder(id)
	}
	if err == nil {
		return 0, ""
	}
	if errors.Is(err, encoder.ErrRecordingNotAvailable) {
		return http.StatusServiceUnavailable, err.Error()
	}
	return http.StatusBadRequest, err.Error()
}

// handleRecorderAction handles start/stop actions for a recorder.
func (s *Server) handleRecorderAction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	action := r.PathValue("action")

	if action != "start" && action != "stop" {
		s.writeError(w, http.StatusBadRequest, "invalid action: must be start or stop")
		return
	}
	start := action == "start"

	if status, errMsg := s.doRecorderAction(id, start); errMsg != "" {
		s.writeError(w, status, errMsg)
		return
	}
	if start {
		s.writeMessage(w, "Recorder started")
	} else {
		s.writeMessage(w, "Recorder stopped")
	}
}

// S3TestRequest contains fields for testing S3 connectivity.
type S3TestRequest struct {
	// RecorderID optionally identifies an existing recorder for hidden-secret fallback.
	RecorderID string `json:"recorder_id,omitempty"`
	// Endpoint is the S3-compatible endpoint URL.
	Endpoint string `json:"s3_endpoint"`
	// Bucket is the target S3 bucket name.
	Bucket string `json:"s3_bucket"`
	// AccessKey is the S3 access key ID.
	AccessKey string `json:"s3_access_key_id"` //nolint:gosec // G117: intentional field for S3 auth credentials
	// SecretKey is the S3 secret for authentication.
	SecretKey string `json:"s3_secret_access_key"`
}

func (s *Server) resolveS3TestSecret(req *S3TestRequest) (string, bool) {
	if req.SecretKey != "" || req.RecorderID == "" {
		return req.SecretKey, true
	}

	recorder := s.config.Recorder(req.RecorderID)
	if recorder == nil {
		return "", false
	}
	return recorder.S3SecretAccessKey, true
}

// handleTestS3 tests S3 connectivity.
func (s *Server) handleTestS3(w http.ResponseWriter, r *http.Request) {
	req, ok := parseJSON[S3TestRequest](s, w, r)
	if !ok {
		return
	}

	secretKey, ok := s.resolveS3TestSecret(&req)
	if !ok {
		s.writeError(w, http.StatusNotFound, "Recorder not found")
		return
	}

	for _, issue := range types.ValidateS3Credentials(req.Bucket, req.AccessKey, secretKey) {
		s.writeError(w, http.StatusBadRequest, issue.Field+" is required")
		return
	}

	cfg := &types.Recorder{
		S3Endpoint:        req.Endpoint,
		S3Bucket:          req.Bucket,
		S3AccessKeyID:     req.AccessKey,
		S3SecretAccessKey: secretKey,
	}

	if err := recording.TestRecorderS3Connection(cfg); err != nil {
		s.writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	s.writeMessage(w, "S3 connection successful")
}

// NotificationTestRequest contains fields for testing notifications.
//
// Pointer fields distinguish omitted values from explicit overrides when
// notification test handlers merge request fields with saved config.
type NotificationTestRequest struct {
	WebhookURL *string `json:"webhook_url,omitempty"`

	GraphTenantID     *string `json:"graph_tenant_id,omitempty"`
	GraphClientID     *string `json:"graph_client_id,omitempty"`
	GraphClientSecret *string `json:"graph_client_secret,omitempty"`
	GraphFromAddress  *string `json:"graph_from_address,omitempty"`
	GraphRecipients   *string `json:"graph_recipients,omitempty"`

	ZabbixServer       *string `json:"zabbix_server,omitempty"`
	ZabbixPort         *int    `json:"zabbix_port,omitempty"`
	ZabbixHost         *string `json:"zabbix_host,omitempty"`
	ZabbixSilenceKey   *string `json:"zabbix_silence_key,omitempty"`
	ZabbixImbalanceKey *string `json:"zabbix_imbalance_key,omitempty"`
	ZabbixUploadKey    *string `json:"zabbix_upload_key,omitempty"`
}

// deref returns *p when p is non-nil, otherwise fallback. Used by notification-test
// handlers to merge request fields with saved config: omitted JSON fields fall back,
// explicit values (including "") are used as-is.
func deref[T any](p *T, fallback T) T {
	if p != nil {
		return *p
	}
	return fallback
}

// preserveSecret resolves a submitted secret against the stored one: empty
// keeps the saved value, non-empty replaces it, and the clear flag blanks it.
// A clear flag combined with a new value is rejected as ambiguous.
func preserveSecret(value, saved string, clearRequested bool, clearField, valueField string) (string, error) {
	if clearRequested && value != "" {
		return "", fmt.Errorf("%s: conflicts with non-empty %s", clearField, valueField)
	}
	if clearRequested {
		return "", nil
	}
	return cmp.Or(value, saved), nil
}

// preserveHiddenSettings keeps saved hidden values when settings forms submit
// empty placeholders. Clear flags bypass preservation so Validate can report
// conflicts with newly submitted values.
func preserveHiddenSettings(req *config.SettingsUpdate, cfg *config.Snapshot) {
	if !req.ClearWebhookURL {
		req.WebhookURL = cmp.Or(req.WebhookURL, cfg.WebhookURL)
	}
	if !req.ClearGraphClientSecret {
		req.GraphClientSecret = cmp.Or(req.GraphClientSecret, cfg.GraphClientSecret)
	}
}

// handleAPITestWebhook tests webhook notification connectivity.
func (s *Server) handleAPITestWebhook(w http.ResponseWriter, r *http.Request) {
	req, ok := parseJSON[NotificationTestRequest](s, w, r)
	if !ok {
		return
	}

	cfg := s.config.Snapshot()
	webhookURL := deref(req.WebhookURL, cfg.WebhookURL)

	if issues := types.ValidateWebhookURL(webhookURL, validation.RequireComplete); len(issues) > 0 {
		msg := "No webhook URL configured"
		if issues[0].Code == types.WebhookURLInvalid {
			msg = "Webhook URL is invalid"
		}
		s.writeError(w, http.StatusBadRequest, msg)
		return
	}

	if err := notify.SendWebhookTest(webhookURL, cfg.StationName); err != nil {
		s.writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	s.writeMessage(w, "Webhook test sent")
}

// handleAPITestEmail tests email notification.
func (s *Server) handleAPITestEmail(w http.ResponseWriter, r *http.Request) {
	req, ok := parseJSON[NotificationTestRequest](s, w, r)
	if !ok {
		return
	}

	cfg := s.config.Snapshot()
	tenantID := deref(req.GraphTenantID, cfg.GraphTenantID)
	clientID := deref(req.GraphClientID, cfg.GraphClientID)
	clientSecret := deref(req.GraphClientSecret, cfg.GraphClientSecret)
	fromAddress := deref(req.GraphFromAddress, cfg.GraphFromAddress)
	recipients := deref(req.GraphRecipients, cfg.GraphRecipients)

	graphCfg := &notify.GraphConfig{
		TenantID:     tenantID,
		ClientID:     clientID,
		ClientSecret: clientSecret,
		FromAddress:  fromAddress,
		Recipients:   recipients,
	}

	if issues := graphCfg.CredentialsIssues(); len(issues) > 0 {
		s.writeError(w, http.StatusBadRequest, "Email not fully configured")
		return
	}

	if err := notify.SendTestEmail(graphCfg, cfg.StationName); err != nil {
		s.writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	s.writeMessage(w, "Test email sent")
}

// handleAPITestZabbix tests Zabbix trapper notification connectivity.
func (s *Server) handleAPITestZabbix(w http.ResponseWriter, r *http.Request) {
	req, ok := parseJSON[NotificationTestRequest](s, w, r)
	if !ok {
		return
	}

	cfg := s.config.Snapshot()
	server := deref(req.ZabbixServer, cfg.ZabbixServer)
	port := deref(req.ZabbixPort, cfg.ZabbixPort)
	host := deref(req.ZabbixHost, cfg.ZabbixHost)
	silenceKey := deref(req.ZabbixSilenceKey, cfg.ZabbixSilenceKey)
	imbalanceKey := deref(req.ZabbixImbalanceKey, cfg.ZabbixImbalanceKey)
	uploadKey := deref(req.ZabbixUploadKey, cfg.ZabbixUploadKey)

	if issues := types.ValidateZabbixConfigured(server, host, silenceKey, imbalanceKey, uploadKey); len(issues) > 0 {
		s.writeError(w, http.StatusBadRequest, "Zabbix not fully configured")
		return
	}
	if !validation.ValidPort(port) {
		s.writeError(w, http.StatusBadRequest, "Zabbix port must be between 1 and 65535")
		return
	}

	keys := []struct{ label, key string }{
		{"silence key", silenceKey},
		{"imbalance key", imbalanceKey},
		{"upload key", uploadKey},
	}
	for _, k := range keys {
		if k.key == "" {
			continue
		}
		if err := notify.SendZabbixTest(server, port, host, k.key); err != nil {
			s.writeError(w, http.StatusBadGateway, k.label+": "+err.Error())
			return
		}
	}

	s.writeMessage(w, "Zabbix test sent")
}

// handleAPIRegenerateKey generates a new recording API key.
func (s *Server) handleAPIRegenerateKey(w http.ResponseWriter, r *http.Request) {
	newKey := config.GenerateAPIKey()
	err := s.config.SetRecordingAPIKey(newKey)
	if !config.Committed(err) {
		s.writeConfigError(w, err)
		return
	}

	s.broadcastConfigChanged()
	response := map[string]string{"api_key": newKey}
	if err != nil {
		// The new key is live and /api/config never returns it, so return it with the error.
		response["warning"] = err.Error() + "; resolve the error and restart the encoder application"
	}
	s.writeJSON(w, http.StatusOK, response)
}

// HealthResponse is the response body for the health endpoint.
type HealthResponse struct {
	// Status is the overall health status (healthy or unhealthy).
	Status string `json:"status"`
	// EncoderState is the encoder's current state string.
	EncoderState string `json:"encoder_state"`
	// StreamCount is the number of configured streams.
	StreamCount int `json:"stream_count"`
	// StreamsStable is the number of stable streams.
	StreamsStable int `json:"streams_stable"`
	// RecorderCount is the number of configured recorders.
	RecorderCount int `json:"recorder_count"`
	// RecordersRunning is the number of running recorders.
	RecordersRunning int `json:"recorders_running"`
	// UptimeSeconds is the encoder uptime in seconds.
	UptimeSeconds int64 `json:"uptime_seconds"`
	// SilenceDetected reports whether silence is currently detected.
	SilenceDetected bool `json:"silence_detected"`
	// ChannelImbalanceDetected reports whether channel imbalance is active.
	// It is informational and does not affect health status.
	ChannelImbalanceDetected bool `json:"channel_imbalance_detected"`
}

// readinessMaxStorageAge rejects storage observations older than three check intervals.
const readinessMaxStorageAge = 3 * time.Minute

// handleHealth returns the health status of the encoder.
// It returns 200 OK if healthy, 503 Service Unavailable if unhealthy.
// Health is defined as: encoder running.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	cfg := s.config.Snapshot()
	resp, httpStatus := buildHealthResponse(&healthInputs{
		encoderStatus:    s.encoder.Status(),
		streams:          cfg.Streams,
		streamStatuses:   s.encoder.StreamStatuses(cfg.Streams),
		recorders:        cfg.Recorders,
		recorderStatuses: s.encoder.RecorderStatuses(),
		audioLevels:      s.encoder.AudioLevels(),
	})
	s.writeJSON(w, httpStatus, resp)
}

type healthInputs struct {
	encoderStatus    types.EncoderStatus
	streams          []types.Stream
	streamStatuses   map[string]types.ProcessStatus
	recorders        []types.Recorder
	recorderStatuses map[string]types.ProcessStatus
	audioLevels      audio.AudioLevels
}

// buildHealthResponse assembles /health without treating audio conditions as failures.
// Use /ready for broadcast-impacting conditions such as silence or imbalance.
func buildHealthResponse(in *healthInputs) (resp HealthResponse, httpStatus int) {
	isHealthy := in.encoderStatus.State == types.StateRunning

	status := "healthy"
	httpStatus = http.StatusOK
	if !isHealthy {
		status = "unhealthy"
		httpStatus = http.StatusServiceUnavailable
	}

	return HealthResponse{
		Status:                   status,
		EncoderState:             string(in.encoderStatus.State),
		StreamCount:              len(in.streams),
		StreamsStable:            countStableStreams(in.streamStatuses),
		RecorderCount:            len(in.recorders),
		RecordersRunning:         countRunningRecorders(in.recorderStatuses),
		UptimeSeconds:            in.encoderStatus.UptimeSeconds,
		SilenceDetected:          in.audioLevels.SilenceLevel == audio.SilenceLevelActive,
		ChannelImbalanceDetected: in.audioLevels.ChannelImbalanceLevel == audio.ImbalanceLevelActive,
	}, httpStatus
}

// handleReady returns the station verdict for production monitoring.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	in := s.observe()
	resp, httpStatus := buildReadyResponse(&in)
	s.writeJSON(w, httpStatus, resp)
}

// observe reads what the station verdict is judged from, once, so the
// dashboard cards and the verdict in one status message agree.
func (s *Server) observe() readyInputs {
	cfg := s.config.Snapshot()
	return readyInputs{
		audioInput:         cfg.AudioInput,
		recordingAvailable: s.encoder.RecordingAvailable(),
		encoderStatus:      s.encoder.Status(),
		streams:            cfg.Streams,
		streamStatuses:     s.encoder.StreamStatuses(cfg.Streams),
		recorders:          cfg.Recorders,
		recorderStatuses:   s.encoder.RecorderStatuses(),
		audioLevels:        s.encoder.AudioLevels(),
		uploads:            s.encoder.UploadBacklog(),
		recordingStorage:   s.encoder.RecordingStorageStatuses(),
	}
}

type readyInputs struct {
	audioInput         string
	recordingAvailable bool
	encoderStatus      types.EncoderStatus
	streams            []types.Stream
	streamStatuses     map[string]types.ProcessStatus
	recorders          []types.Recorder
	recorderStatuses   map[string]types.ProcessStatus
	audioLevels        audio.AudioLevels
	uploads            recording.UploadBacklog
	recordingStorage   []types.RecordingStorageStatus
}

// onAirComponents counts the first components, process, input and streams,
// that decide whether the station is on air.
const onAirComponents = 3

var (
	readyOK       = types.ReadyComponent{Severity: types.SeverityOK}
	severityOrder = []types.Severity{types.SeverityOK, types.SeverityPending, types.SeverityWarning, types.SeverityCritical}
)

// buildReadyResponse judges every component. /ready is 200 only when all are ok.
func buildReadyResponse(in *readyInputs) (resp types.Readiness, httpStatus int) {
	named := func(name string, c types.ReadyComponent) types.ReadyComponent {
		c.Name = name
		return c
	}
	resp.Components = []types.ReadyComponent{
		named("process", readyProcess(in.audioInput, &in.encoderStatus)),
		named("input", readyInput(&in.encoderStatus)),
		named("streams", readyStreams(in.streams, in.streamStatuses)),
		named("silence", alarm(in.audioLevels.SilenceLevel == audio.SilenceLevelActive, types.SeverityCritical, "Silence on input")),
		named("channel_imbalance", alarm(in.audioLevels.ChannelImbalanceLevel == audio.ImbalanceLevelActive, types.SeverityWarning, "Channel imbalance")),
		named("recorders", readyRecorders(in.recordingAvailable, in.recorders, in.recorderStatuses)),
		named("uploads", readyUploads(in.uploads)),
		named("recording_storage", readyRecordingStorage(in.recordingStorage, in.recorders)),
	}
	resp.Level, resp.Label = summarize(resp.Components, in.streams)
	if resp.Level != types.SeverityOK {
		return resp, http.StatusServiceUnavailable
	}
	return resp, http.StatusOK
}

// summarize returns the worst severity and a short label for the station.
func summarize(components []types.ReadyComponent, streams []types.Stream) (level types.Severity, label string) {
	level = types.SeverityOK
	var problems []string
	for _, c := range components {
		if slices.Index(severityOrder, c.Severity) > slices.Index(severityOrder, level) {
			level = c.Severity
		}
		if c.Severity != types.SeverityOK {
			problems = append(problems, c.Message)
		}
	}
	for _, c := range components[:onAirComponents] {
		switch {
		case c.Severity == types.SeverityCritical:
			return level, "Off air"
		// A transition names the station only while nothing is critical.
		case c.Severity == types.SeverityPending && level != types.SeverityCritical:
			return level, c.Message
		}
	}
	switch {
	case len(problems) == 1:
		return level, problems[0]
	case len(problems) > 1:
		return level, fmt.Sprintf("%d problems", len(problems))
	case slices.ContainsFunc(streams, func(s types.Stream) bool { return s.Enabled }):
		return level, "On air"
	}
	return level, "Running"
}

// readyProcess is never critical: a stopped encoder is an operator's choice
// unless the input reports a failure.
func readyProcess(audioInput string, status *types.EncoderStatus) types.ReadyComponent {
	message := "Encoder stopped"
	switch {
	case status.State == types.StateRunning:
		return readyOK
	case audioInput == "":
		message = "No input selected"
	case status.State == types.StateStarting:
		message = "Starting..."
	case status.State == types.StateStopping:
		message = "Stopping..."
	}
	return types.ReadyComponent{Severity: types.SeverityPending, Message: message}
}

func readyInput(status *types.EncoderStatus) types.ReadyComponent {
	switch status.Input {
	case types.InputReady:
		return readyOK
	case types.InputLost:
		return types.ReadyComponent{Severity: types.SeverityCritical, Message: "Input lost"}
	case types.InputWaiting:
		return types.ReadyComponent{Severity: types.SeverityPending, Message: "Waiting for steady audio"}
	}
	return types.ReadyComponent{Severity: types.SeverityPending, Message: "Input not running"}
}

// readyStreams needs every enabled stream up. A stream is down only on
// evidence: an error state or an error message. The station is off air when
// every deciding stream is down: the push streams, or the listeners without them.
func readyStreams(streams []types.Stream, statuses map[string]types.ProcessStatus) types.ReadyComponent {
	type tally struct{ enabled, down, pending int }
	var push, listener tally
	for i := range streams {
		stream := &streams[i]
		if !stream.Enabled {
			continue
		}
		st := statuses[stream.ID]
		t, up := &push, st.Stable
		if stream.ModeOrDefault() == types.StreamModeListener {
			t, up = &listener, st.EncoderRunning
		}
		t.enabled++
		switch {
		// Delivery wins: a recovered stream keeps its retry count.
		case st.State == types.ProcessRunning && up:
		case st.State == types.ProcessError || st.Error != "":
			t.down++
		default:
			t.pending++
		}
	}
	enabled, down := push.enabled+listener.enabled, push.down+listener.down
	deciding := push
	if push.enabled == 0 {
		deciding = listener
	}
	switch {
	case down > 0 && deciding.down == deciding.enabled:
		return types.ReadyComponent{Severity: types.SeverityCritical, Message: fmt.Sprintf("%d of %d streams down", down, enabled)}
	case down > 0:
		return types.ReadyComponent{Severity: types.SeverityWarning, Message: fmt.Sprintf("%d of %d streams down", down, enabled)}
	case push.pending+listener.pending > 0:
		return types.ReadyComponent{Severity: types.SeverityPending, Message: fmt.Sprintf("Connecting %d of %d streams", push.pending+listener.pending, enabled)}
	}
	return readyOK
}

func alarm(active bool, severity types.Severity, message string) types.ReadyComponent {
	if !active {
		return readyOK
	}
	return types.ReadyComponent{Severity: severity, Message: message}
}

// readyRecorders needs every enabled recorder running without an error, or an
// on-demand one stopped between recordings.
func readyRecorders(
	recordingAvailable bool,
	recorders []types.Recorder,
	statuses map[string]types.ProcessStatus,
) types.ReadyComponent {
	enabled, failing, stopped := 0, 0, 0
	for i := range recorders {
		recorder := &recorders[i]
		if !recorder.Enabled {
			continue
		}
		enabled++
		switch status := statuses[recorder.ID]; {
		case status.State == types.ProcessError || status.Error != "":
			failing++
		case status.State == types.ProcessRunning,
			recorder.RecordingMode == types.RecordingOnDemand && status.State == types.ProcessStopped:
		default:
			stopped++
		}
	}
	switch {
	case enabled > 0 && !recordingAvailable:
		return types.ReadyComponent{Severity: types.SeverityWarning, Message: "Recording unavailable"}
	case failing > 0:
		return types.ReadyComponent{Severity: types.SeverityWarning, Message: fmt.Sprintf("%d of %d recorders failing", failing, enabled)}
	case stopped > 0:
		return types.ReadyComponent{Severity: types.SeverityPending, Message: fmt.Sprintf("%d of %d recorders not running", stopped, enabled)}
	}
	return readyOK
}

// readyUploads warns only for recordings that need attention: a pending
// upload is normal, an overdue, failed or lost recording is not.
func readyUploads(b recording.UploadBacklog) types.ReadyComponent {
	switch {
	case b.Lost > 0:
		return types.ReadyComponent{Severity: types.SeverityWarning, Message: "Recordings lost before upload"}
	case b.Failed > 0:
		return types.ReadyComponent{Severity: types.SeverityWarning, Message: "Failed recordings kept on disk"}
	case b.Overdue > 0:
		return types.ReadyComponent{Severity: types.SeverityWarning, Message: "Uploads overdue"}
	}
	return readyOK
}

func readyRecordingStorage(paths []types.RecordingStorageStatus, recorders []types.Recorder) types.ReadyComponent {
	unchecked := types.ReadyComponent{Severity: types.SeverityWarning, Message: "Recording storage not checked"}
	if len(paths) == 0 {
		for i := range recorders {
			if recorders[i].Enabled {
				return unchecked
			}
		}
	}
	checked := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if p.Unhealthy() || time.Since(p.CheckedAt) > readinessMaxStorageAge {
			return types.ReadyComponent{Severity: types.SeverityWarning, Message: "Recording storage low, unavailable or stale"}
		}
		checked[filepath.Clean(p.Path)] = struct{}{}
	}
	// A scan started before a configuration change may omit a newly required path.
	for i := range recorders {
		r := &recorders[i]
		if !r.Enabled || r.StorageMode == types.StorageS3 {
			continue
		}
		if _, ok := checked[filepath.Clean(r.LocalPath)]; !ok {
			return unchecked
		}
	}
	return readyOK
}

func countStableStreams(statuses map[string]types.ProcessStatus) int {
	count := 0
	for _, status := range statuses {
		if status.Stable {
			count++
		}
	}
	return count
}

func countRunningRecorders(statuses map[string]types.ProcessStatus) int {
	count := 0
	for _, status := range statuses {
		if status.State == types.ProcessRunning {
			count++
		}
	}
	return count
}

// handleAPIEvents returns decorated event history from the active log.
func (s *Server) handleAPIEvents(w http.ResponseWriter, r *http.Request) {
	logPath := ""
	if s.encoder != nil {
		logPath = s.encoder.EventLogPath()
	}
	s.handleAPIEventsFromPath(w, r, logPath)
}

func (s *Server) handleAPIEventsFromPath(w http.ResponseWriter, r *http.Request, logPath string) {
	emptyResponse := map[string]any{
		"events":   []eventlog.EventView{},
		"groups":   eventlog.EmptyEventGroups(),
		"has_more": false,
	}

	limit := 50
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		if parsed, err := strconv.Atoi(limitStr); err == nil && parsed > 0 {
			limit = min(parsed, eventlog.MaxReadLimit)
		}
	}

	offset := 0
	if offsetStr := r.URL.Query().Get("offset"); offsetStr != "" {
		if parsed, err := strconv.Atoi(offsetStr); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	var filter eventlog.TypeFilter
	switch r.URL.Query().Get("type") {
	case "stream":
		filter = eventlog.FilterStream
	case "audio":
		filter = eventlog.FilterAudio
	case "recorder":
		filter = eventlog.FilterRecorder
	default:
		filter = eventlog.FilterAll
	}

	if logPath == "" {
		s.writeJSON(w, http.StatusOK, emptyResponse)
		return
	}

	eventList, hasMore, err := eventlog.ReadLast(logPath, limit, offset, filter)
	if err != nil {
		slog.Warn("failed to read events", "error", err)
		s.writeError(w, http.StatusInternalServerError, "Could not read event history")
		return
	}

	views := eventlog.DecorateEvents(eventList)
	streamExists := func(streamID string) bool { return s.config.Stream(streamID) != nil }
	s.writeJSON(w, http.StatusOK, map[string]any{
		"events":   views,
		"groups":   eventlog.GroupEvents(views, streamExists),
		"has_more": hasMore,
	})
}
