// Package config provides application configuration management.
package config

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/oszuidwest/zwfm-encoder/internal/types"
	"github.com/oszuidwest/zwfm-encoder/internal/util"
	"github.com/oszuidwest/zwfm-encoder/internal/validation"
)

// Sentinel errors for configuration operations.
var (
	// ErrStreamNotFound is returned when a stream ID does not exist in config.
	ErrStreamNotFound = errors.New("stream not found")

	// ErrInvalidStreamConfig is returned when a stream change would make config invalid.
	ErrInvalidStreamConfig = errors.New("invalid stream config")

	// ErrInvalidRecorderConfig is returned when a recorder change would make config invalid.
	ErrInvalidRecorderConfig = errors.New("invalid recorder config")

	// ErrRecorderNotFound is returned when a recorder ID does not exist in config.
	ErrRecorderNotFound = errors.New("recorder not found")

	// ErrSaveCommitted means the change is in the saved file, but storage did
	// not confirm the write or the runtime could not apply it. The change must
	// not be rolled back in memory.
	ErrSaveCommitted = errors.New("configuration was saved, but the change was not fully applied")

	// ErrAudioInputUnchecked is returned when settings would switch to an
	// audio input the caller did not check.
	ErrAudioInputUnchecked = errors.New("audio input changed since it was checked")
)

// Variable so persistence tests can exercise a failure after the atomic rename.
var syncConfigDir = syncDirPath

const (
	// DefaultWebPort is the default HTTP server port (8080).
	DefaultWebPort = 8080
	// DefaultWebBindAddress allows direct appliance access on a trusted LAN or VPN.
	DefaultWebBindAddress = "0.0.0.0"
	// DefaultWebUsername is the default web interface username (admin).
	DefaultWebUsername = "admin"
	// DefaultSilenceThreshold is the default silence detection threshold (-40 dB).
	DefaultSilenceThreshold = -40.0
	// DefaultSilenceDurationMs is the default silence duration before alert (15 seconds).
	DefaultSilenceDurationMs = 15000
	// DefaultSilenceRecoveryMs is the default recovery duration before clearing alert (5 seconds).
	DefaultSilenceRecoveryMs = 5000
	// DefaultPeakHoldMs is the default VU meter peak hold duration (3 seconds).
	DefaultPeakHoldMs = 3000
	// DefaultChannelImbalanceThreshold is the default L/R imbalance threshold in dB.
	DefaultChannelImbalanceThreshold = 12.0
	// DefaultChannelImbalanceDurationMs is the default imbalance duration before alert (15 seconds).
	DefaultChannelImbalanceDurationMs = 15000
	// DefaultChannelImbalanceRecoveryMs is the default balance duration before recovery (5 seconds).
	DefaultChannelImbalanceRecoveryMs = 5000
	// DefaultStationName is the default station display name shown in the web UI.
	DefaultStationName = "ZuidWest FM"
	// DefaultStationColorLight is the default accent color for light theme (#E6007E).
	DefaultStationColorLight = "#E6007E"
	// DefaultStationColorDark is the default accent color for dark theme (#E6007E).
	DefaultStationColorDark = "#E6007E"
	// DefaultRecordingMaxDurationMinutes is the default max duration for on-demand recordings (4 hours).
	DefaultRecordingMaxDurationMinutes = 240
)

// SystemConfig holds system-level configuration.
type SystemConfig struct {
	// Port is the HTTP server port to listen on.
	Port int `json:"port"`
	// BindAddress is a numeric IP to listen on; empty, 0.0.0.0 and :: listen on all interfaces.
	BindAddress string `json:"bind_address,omitempty"`
	// TrustedProxies lists proxy CIDRs allowed to supply X-Forwarded-For for login limits.
	TrustedProxies []string `json:"trusted_proxies,omitempty"`
	// Username is the web interface login username.
	Username string `json:"username"`
	// Password is the web interface login password.
	Password string `json:"password,omitempty"` //nolint:gosec // G117: config credential.
}

// WebConfig holds web UI branding settings.
type WebConfig struct {
	// StationName is the station display name shown in the web UI header.
	StationName string `json:"station_name"`
	// ColorLight is the accent color for light theme in hex format (#RRGGBB).
	ColorLight string `json:"color_light"`
	// ColorDark is the accent color for dark theme in hex format (#RRGGBB).
	ColorDark string `json:"color_dark"`
}

// AudioConfig holds audio input configuration.
type AudioConfig struct {
	// Input is the audio input device identifier (platform-specific).
	Input string `json:"input"`
}

// SilenceDetectionConfig holds silence detection settings.
type SilenceDetectionConfig struct {
	// ThresholdDB is the audio level in dB below which silence is detected.
	ThresholdDB float64 `json:"threshold_db"`
	// DurationMs is how long audio must be below threshold before alerting.
	DurationMs int64 `json:"duration_ms"`
	// RecoveryMs is how long audio must be above threshold before clearing the alert.
	RecoveryMs int64 `json:"recovery_ms"`
	// PeakHoldMs is how long the VU meter holds peak values before decay.
	PeakHoldMs int64 `json:"peak_hold_ms"`
}

// ChannelImbalanceDetectionConfig holds L/R imbalance detector settings.
type ChannelImbalanceDetectionConfig struct {
	// ThresholdDB is the strict L/R difference threshold in dB.
	ThresholdDB float64 `json:"threshold_db"`
	// DurationMs is how long the imbalance must persist before alerting.
	DurationMs int64 `json:"duration_ms"`
	// RecoveryMs is how long balance must hold before clearing the alert.
	RecoveryMs int64 `json:"recovery_ms"`
}

// WebhookConfig holds webhook notification settings.
type WebhookConfig struct {
	// URL is the endpoint to POST audio alerts to.
	URL string `json:"url"`
	// Events controls which audio events trigger webhook notifications.
	Events types.EventSubscriptions `json:"events"`
}

// EmailConfig holds Microsoft Graph email settings.
type EmailConfig struct {
	// TenantID is the Azure AD tenant ID for Graph API authentication.
	TenantID string `json:"tenant_id"`
	// ClientID is the Azure app registration client ID.
	ClientID string `json:"client_id"`
	// ClientSecret is the Azure app registration client secret.
	ClientSecret string `json:"client_secret"` //nolint:gosec // G117: intentional config field for Azure auth
	// FromAddress is the shared mailbox address to send emails from.
	FromAddress string `json:"from_address"`
	// Recipients is a comma-separated list of email addresses to notify.
	Recipients string `json:"recipients"`
	// Events controls which audio events trigger email notifications.
	Events types.EventSubscriptions `json:"events"`
}

// NotificationsConfig holds notification settings.
type NotificationsConfig struct {
	// Heartbeat holds the push monitor URL pinged every minute while the encoder runs.
	Heartbeat struct {
		URL string `json:"url"`
	} `json:"heartbeat"`
	// Webhook contains webhook notification settings.
	Webhook WebhookConfig `json:"webhook"`
	// Email contains Microsoft Graph email settings.
	Email EmailConfig `json:"email"`
	// Zabbix contains Zabbix notification settings.
	Zabbix types.ZabbixConfig `json:"zabbix"`
}

// StreamingConfig holds stream configuration.
type StreamingConfig struct {
	// Streams lists the configured stream destinations.
	Streams []types.Stream `json:"streams"`
}

// RecordingConfig holds recording configuration.
type RecordingConfig struct {
	// APIKey is the secret key for external recording control via REST API.
	APIKey string `json:"api_key"` //nolint:gosec // G117: intentional config field for recording API auth
	// MaxDurationMinutes is the maximum allowed duration for on-demand recordings.
	MaxDurationMinutes int `json:"max_duration_minutes"`
	// Recorders lists configured recording destinations.
	Recorders []types.Recorder `json:"recorders"`
}

// ConfigData holds the JSON-backed application configuration fields.
type ConfigData struct {
	// System contains system-level configuration.
	System SystemConfig `json:"system"`
	// Web contains web UI branding settings.
	Web WebConfig `json:"web"`
	// Audio contains audio input settings.
	Audio AudioConfig `json:"audio"`
	// SilenceDetection contains silence detection settings.
	SilenceDetection SilenceDetectionConfig `json:"silence_detection"`
	// ChannelImbalanceDetection contains L/R imbalance detector settings.
	ChannelImbalanceDetection ChannelImbalanceDetectionConfig `json:"channel_imbalance_detection"`
	// SilenceDump contains audio incident dump settings.
	SilenceDump types.SilenceDumpConfig `json:"silence_dump"`
	// Notifications contains notification settings.
	Notifications NotificationsConfig `json:"notifications"`
	// Streaming contains stream settings.
	Streaming StreamingConfig `json:"streaming"`
	// Recording contains recording settings.
	Recording RecordingConfig `json:"recording"`
}

// Config holds all application configuration and is safe for concurrent use.
type Config struct {
	// Keep JSON-backed fields in ConfigData so Load can copy persisted state in
	// one assignment without copying the mutex.
	ConfigData

	mu       sync.RWMutex
	writeMu  sync.Mutex // serializes Load and update, so no change is lost
	filePath string
}

// New returns an empty Config bound to filePath.
func New(filePath string) *Config {
	return &Config{filePath: filePath}
}

func defaultConfig(filePath string) *Config {
	return &Config{
		System: SystemConfig{
			Port:        DefaultWebPort,
			BindAddress: DefaultWebBindAddress,
			Username:    DefaultWebUsername,
			Password:    GenerateAPIKey(), // Random, so a new config has no shared login.
		},
		Web: WebConfig{
			StationName: DefaultStationName,
			ColorLight:  DefaultStationColorLight,
			ColorDark:   DefaultStationColorDark,
		},
		SilenceDetection: SilenceDetectionConfig{
			ThresholdDB: DefaultSilenceThreshold,
			DurationMs:  DefaultSilenceDurationMs,
			RecoveryMs:  DefaultSilenceRecoveryMs,
			PeakHoldMs:  DefaultPeakHoldMs,
		},
		ChannelImbalanceDetection: ChannelImbalanceDetectionConfig{
			ThresholdDB: DefaultChannelImbalanceThreshold,
			DurationMs:  DefaultChannelImbalanceDurationMs,
			RecoveryMs:  DefaultChannelImbalanceRecoveryMs,
		},
		Streaming: StreamingConfig{Streams: []types.Stream{}},
		Recording: RecordingConfig{Recorders: []types.Recorder{}},
		filePath:  filePath,
	}
}

// Load reads and validates an existing config file. If the file does not exist,
// Load writes a minimal validated default config. Existing files are decoded
// as-is; omitted optional Web, SilenceDetection, and ChannelImbalanceDetection
// fields inherit defaults. Explicit nulls remain zero so validation rejects
// malformed input, preserving strict null semantics while older minimal configs
// stay valid. Required system settings must still be present and valid.
func (c *Config) Load() error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()

	data, err := os.ReadFile(c.filePath)
	if os.IsNotExist(err) {
		cfg := defaultConfig(c.filePath)
		if err := cfg.validate(); err != nil {
			return err
		}
		c.copyFrom(cfg)
		return c.save()
	}
	if err != nil {
		return fmt.Errorf("failed to read config: %w", err)
	}

	if err := ensureNoDuplicateKeys(data); err != nil {
		return util.WrapError("parse config", err)
	}

	cfg := New(c.filePath)
	if err := json.Unmarshal(data, cfg); err != nil {
		return util.WrapError("parse config", err)
	}
	if err := applyOptionalDefaults(data, cfg); err != nil {
		return util.WrapError("parse config", err)
	}

	captured := slices.ContainsFunc(cfg.Recording.Recorders, func(r types.Recorder) bool { return r.FilePrefix == "" })
	if err := cfg.validate(); err != nil {
		return err
	}
	c.copyFrom(cfg)
	if captured {
		// Persist before a hand-edited name can change the assigned prefix.
		if err := c.save(); err != nil {
			slog.Warn("could not persist recorder file prefixes; they are kept in memory", "error", err)
		}
	}
	return nil
}

// applyOptionalDefaults fills defaults for omitted optional config fields.
// Present fields, including explicit nulls, keep their unmarshalled value so
// validate can reject malformed input.
func applyOptionalDefaults(data []byte, cfg *Config) error {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(data, &root); err != nil {
		return err
	}
	system, err := presentObjectFields(root, "system")
	if err != nil {
		return err
	}
	if bytes.Equal(bytes.TrimSpace(system["bind_address"]), []byte("null")) {
		return fmt.Errorf("system.bind_address: must not be null")
	}

	web, err := presentObjectFields(root, "web")
	if err != nil {
		return err
	}
	if web != nil {
		if _, ok := web["station_name"]; !ok {
			cfg.Web.StationName = DefaultStationName
		}
		if _, ok := web["color_light"]; !ok {
			cfg.Web.ColorLight = DefaultStationColorLight
		}
		if _, ok := web["color_dark"]; !ok {
			cfg.Web.ColorDark = DefaultStationColorDark
		}
	}

	silence, err := presentObjectFields(root, "silence_detection")
	if err != nil {
		return err
	}
	if silence != nil {
		if _, ok := silence["threshold_db"]; !ok {
			cfg.SilenceDetection.ThresholdDB = DefaultSilenceThreshold
		}
		if _, ok := silence["duration_ms"]; !ok {
			cfg.SilenceDetection.DurationMs = DefaultSilenceDurationMs
		}
		if _, ok := silence["recovery_ms"]; !ok {
			cfg.SilenceDetection.RecoveryMs = DefaultSilenceRecoveryMs
		}
		if _, ok := silence["peak_hold_ms"]; !ok {
			cfg.SilenceDetection.PeakHoldMs = DefaultPeakHoldMs
		}
	}

	imbalance, err := presentObjectFields(root, "channel_imbalance_detection")
	if err != nil {
		return err
	}
	if imbalance != nil {
		if _, ok := imbalance["threshold_db"]; !ok {
			cfg.ChannelImbalanceDetection.ThresholdDB = DefaultChannelImbalanceThreshold
		}
		if _, ok := imbalance["duration_ms"]; !ok {
			cfg.ChannelImbalanceDetection.DurationMs = DefaultChannelImbalanceDurationMs
		}
		if _, ok := imbalance["recovery_ms"]; !ok {
			cfg.ChannelImbalanceDetection.RecoveryMs = DefaultChannelImbalanceRecoveryMs
		}
	}

	return nil
}

// ensureNoDuplicateKeys rejects configs that repeat the same key inside any
// JSON object. Duplicates would let an explicit null override a valid earlier
// value in the raw-key map while being a no-op against the struct unmarshal,
// silently bypassing the default/null distinction.
func ensureNoDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	return walkForDuplicateKeys(dec, tok)
}

func walkForDuplicateKeys(dec *json.Decoder, tok json.Token) error {
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]struct{}{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key := keyTok.(string)
			if _, dup := seen[key]; dup {
				return fmt.Errorf("duplicate key %q", key)
			}
			seen[key] = struct{}{}
			valTok, err := dec.Token()
			if err != nil {
				return err
			}
			if err := walkForDuplicateKeys(dec, valTok); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			valTok, err := dec.Token()
			if err != nil {
				return err
			}
			if err := walkForDuplicateKeys(dec, valTok); err != nil {
				return err
			}
		}
	}
	_, err := dec.Token()
	return err
}

// presentObjectFields returns the JSON object at the given top-level key as a
// field map. It returns an empty map when the key is absent (so all nested
// defaults apply), and nil when the key is present but explicitly null (so
// unmarshalled zero values stay and validation rejects them).
func presentObjectFields(root map[string]json.RawMessage, key string) (map[string]json.RawMessage, error) {
	raw, ok := root[key]
	if !ok {
		return map[string]json.RawMessage{}, nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return nil, nil
	}
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	return fields, nil
}

func (c *Config) copyFrom(src *Config) {
	c.ConfigData = src.ConfigData
	c.filePath = src.filePath
}

func (c *Config) validate() error {
	if err := c.validateSystem(); err != nil {
		return err
	}
	// Validate station name
	name := c.Web.StationName
	if name == "" || len(name) > 30 || !util.StationNamePattern.MatchString(name) {
		return fmt.Errorf("invalid station_name %q: must be 1-30 printable characters", name)
	}
	// Validate station colors
	if !util.StationColorPattern.MatchString(c.Web.ColorLight) {
		return fmt.Errorf("invalid color_light %q: must be hex format (#RRGGBB)", c.Web.ColorLight)
	}
	if !util.StationColorPattern.MatchString(c.Web.ColorDark) {
		return fmt.Errorf("invalid color_dark %q: must be hex format (#RRGGBB)", c.Web.ColorDark)
	}
	if msg := validateSilenceThreshold("silence_detection.threshold_db", c.SilenceDetection.ThresholdDB); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if msg := validatePositiveMilliseconds("silence_detection.duration_ms", c.SilenceDetection.DurationMs); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if msg := validatePositiveMilliseconds("silence_detection.recovery_ms", c.SilenceDetection.RecoveryMs); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if msg := validatePeakHoldMs("silence_detection.peak_hold_ms", c.SilenceDetection.PeakHoldMs); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if msg := validateChannelImbalanceThreshold("channel_imbalance_detection.threshold_db", c.ChannelImbalanceDetection.ThresholdDB); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if msg := validatePositiveMilliseconds("channel_imbalance_detection.duration_ms", c.ChannelImbalanceDetection.DurationMs); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if msg := validatePositiveMilliseconds("channel_imbalance_detection.recovery_ms", c.ChannelImbalanceDetection.RecoveryMs); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if msg := validateMaxDurationMinutes("recording.max_duration_minutes", c.Recording.MaxDurationMinutes); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if msg := validateNonNegativeDays("silence_dump.retention_days", c.SilenceDump.RetentionDays); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if err := c.validateNotifications(); err != nil {
		return err
	}
	if err := c.validateStreams(); err != nil {
		return err
	}
	if err := c.validateRecorders(); err != nil {
		return err
	}
	return nil
}

func (c *Config) validateNotifications() error {
	for _, issue := range types.ValidateWebhookURL(c.Notifications.Webhook.URL, validation.AllowEmpty) {
		return fmt.Errorf("invalid %s", formatWebhookIssue("notifications.webhook.url", issue))
	}
	for _, issue := range types.ValidateWebhookURL(c.Notifications.Heartbeat.URL, validation.AllowEmpty) {
		return fmt.Errorf("invalid %s", formatWebhookIssue("notifications.heartbeat.url", issue))
	}
	if msg := validateOptionalEmail("notifications.email.from_address", c.Notifications.Email.FromAddress); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	if msg := validateRecipients("notifications.email.recipients", c.Notifications.Email.Recipients); msg != "" {
		return fmt.Errorf("invalid %s", msg)
	}
	for _, issue := range c.Notifications.Zabbix.ValidationIssues() {
		return fmt.Errorf("invalid %s", formatZabbixIssue("notifications.zabbix."+issue.Field, issue))
	}
	return nil
}

func (c *Config) validateSystem() error {
	if !validation.ValidPort(c.System.Port) {
		return fmt.Errorf("invalid system.port: must be between 1 and 65535")
	}
	if strings.TrimSpace(c.System.Username) == "" {
		return fmt.Errorf("invalid system.username: is required")
	}
	if c.System.BindAddress != "" {
		if _, err := netip.ParseAddr(c.System.BindAddress); err != nil {
			return fmt.Errorf("invalid system.bind_address: must be a numeric IPv4 or IPv6 address")
		}
	}
	if c.System.Password == "" {
		return fmt.Errorf("invalid system.password: is required")
	}
	for _, value := range c.System.TrustedProxies {
		if _, err := validation.TrustedProxyPrefix(value); err != nil {
			return fmt.Errorf("invalid system.trusted_proxies: %w", err)
		}
	}
	return nil
}

func (c *Config) validateStreams() error {
	seen := make(map[string]int, len(c.Streaming.Streams))
	listenerBinds := make(map[string]int, len(c.Streaming.Streams))
	for i := range c.Streaming.Streams {
		stream := &c.Streaming.Streams[i]
		normalizeStreamDefaults(stream)
		if strings.TrimSpace(stream.ID) == "" {
			return fmt.Errorf("invalid streaming.streams[%d].id: is required", i)
		}
		if first, ok := seen[stream.ID]; ok {
			return fmt.Errorf("invalid streaming.streams[%d].id: duplicate %q also used by streaming.streams[%d]", i, stream.ID, first)
		}
		seen[stream.ID] = i
		if err := stream.Validate(); err != nil {
			return fmt.Errorf("invalid streaming.streams[%d]: %w", i, err)
		}
		if !stream.Enabled || stream.ModeOrDefault() != types.StreamModeListener {
			continue
		}
		// Only exact duplicate listener binds are rejected here. Wildcard-vs-specific
		// overlaps are left to the OS bind error to avoid surprising validation rules.
		bind := stream.Endpoint()
		if first, ok := listenerBinds[bind]; ok {
			return fmt.Errorf("invalid streaming.streams[%d]: duplicate listener bind %q also used by streaming.streams[%d]", i, bind, first)
		}
		listenerBinds[bind] = i
	}
	return nil
}

func normalizeStreamDefaults(stream *types.Stream) {
	if stream.ModeOrDefault() != types.StreamModeListener {
		return
	}
	if strings.TrimSpace(stream.Host) == "" {
		stream.Host = types.DefaultListenerBindHost
	}
}

func (c *Config) validateRecorders() error {
	seen := make(map[string]int, len(c.Recording.Recorders))
	names := make(map[string]int, len(c.Recording.Recorders))
	prefixes := make(map[string]bool, len(c.Recording.Recorders))
	for i := range c.Recording.Recorders {
		recorder := &c.Recording.Recorders[i]
		if strings.TrimSpace(recorder.ID) == "" {
			return fmt.Errorf("invalid recording.recorders[%d].id: is required", i)
		}
		if first, ok := seen[recorder.ID]; ok {
			return fmt.Errorf("invalid recording.recorders[%d].id: duplicate %q also used by recording.recorders[%d]", i, recorder.ID, first)
		}
		seen[recorder.ID] = i
		if err := recorder.Validate(); err != nil {
			return fmt.Errorf("invalid recording.recorders[%d]: %w", i, err)
		}
		// Operators, alerts and the event history tell recorders apart by name.
		name := strings.ToLower(recorder.Name)
		if first, ok := names[name]; ok {
			return fmt.Errorf("invalid recording.recorders[%d].name: %q is already used by recorder %q",
				i, recorder.Name, c.Recording.Recorders[first].Name)
		}
		names[name] = i
		if recorder.FilePrefix == "" {
			base := util.SanitizeFilename(recorder.Name)
			base = base[:min(len(base), 64)] // Keep file names well under 255 bytes.
			recorder.FilePrefix = base
			for n := 2; prefixes[strings.ToLower(recorder.FilePrefix)]; n++ {
				recorder.FilePrefix = fmt.Sprintf("%s-%d", base, n)
			}
		}
		// Case-insensitive filesystems must not merge two recorders' files.
		prefix := strings.ToLower(recorder.FilePrefix)
		if prefixes[prefix] {
			return fmt.Errorf("invalid recording.recorders[%d].file_prefix: %q is used twice", i, recorder.FilePrefix)
		}
		prefixes[prefix] = true
	}
	return nil
}

func validateSilenceThreshold(field string, threshold float64) string {
	if threshold > -1 || threshold < -60 {
		return field + ": must be between -60 and -1 dB"
	}
	return ""
}

// validateChannelImbalanceThreshold enforces 1 <= threshold < 60 dB.
// The upper bound is exclusive because levels clamp at -60 dB and detection
// uses a strict comparison.
func validateChannelImbalanceThreshold(field string, threshold float64) string {
	if threshold < 1 || threshold >= 60 {
		return field + ": must be at least 1 dB and below 60 dB"
	}
	return ""
}

func validatePositiveMilliseconds(field string, value int64) string {
	if value <= 0 {
		return field + ": must be greater than 0"
	}
	return ""
}

func validateNonNegativeDays(field string, value int) string {
	if value < 0 {
		return field + ": cannot be negative"
	}
	return ""
}

func formatWebhookIssue(field string, issue validation.Issue) string {
	switch issue.Code {
	case types.WebhookURLInvalid:
		return field + ": invalid URL format"
	case types.WebhookURLRequired:
		return field + ": is required"
	default:
		return field + ": invalid"
	}
}

func validateOptionalEmail(field, email string) string {
	if email != "" && !util.EmailPattern.MatchString(email) {
		return field + ": invalid email format"
	}
	return ""
}

func validateRecipients(field, recipients string) string {
	if recipients == "" {
		return ""
	}
	for email := range strings.SplitSeq(recipients, ",") {
		if trimmed := strings.TrimSpace(email); trimmed != "" && !util.EmailPattern.MatchString(trimmed) {
			return field + ": contains invalid email address"
		}
	}
	return ""
}

func formatZabbixIssue(field string, issue validation.Issue) string {
	switch issue.Code {
	case types.ZabbixPortRange:
		return field + ": must be between 1 and 65535"
	case types.ZabbixServerRequired:
		return field + ": is required when Zabbix is configured"
	case types.ZabbixHostRequired:
		return field + ": is required when Zabbix is configured"
	case types.ZabbixKeyRequired:
		return field + ": at least one of silence_key, imbalance_key, or upload_key is required"
	default:
		return field + ": invalid Zabbix configuration"
	}
}

func validatePeakHoldMs(field string, value int64) string {
	if value < 500 || value > 10000 {
		return field + ": must be between 500 and 10000 ms"
	}
	return ""
}

func validateMaxDurationMinutes(field string, value int) string {
	if value < 0 || value > 1440 {
		return field + ": must be between 0 and 1440 minutes (0 = no limit)"
	}
	return ""
}

// save writes config to disk using a write-to-temp-then-rename strategy.
//
// On Linux and macOS, os.Rename within the same filesystem is atomic, so a
// crash mid-write leaves either the old or the new config intact - never a
// truncated file. The temp file is fsync'd before the rename, and the parent
// directory is synced after the rename on Unix, so the replacement is
// durable on those filesystems.
//
// On Windows, os.Rename (MoveFileExW) is not guaranteed to be atomic at the
// filesystem level, but it is still significantly safer than direct overwrite
// because the destination is only replaced after the source is fully written.
func (c *Config) save() (retErr error) {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return util.WrapError("marshal config", err)
	}

	dir := filepath.Dir(c.filePath)
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // Config directory needs to be readable
		return util.WrapError("create config directory", err)
	}

	// Write to a temp file in the same directory so the rename stays on the
	// same filesystem (required for atomic rename on Unix).
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return util.WrapError("create temp config", err)
	}

	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		if retErr != nil {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return util.WrapError("write temp config", err)
	}
	if err := tmp.Sync(); err != nil {
		return util.WrapError("sync temp config", err)
	}
	// Chmod while the fd is open so it applies via fchmod, avoiding a
	// symlink race between close and a path-based chmod call.
	if err := tmp.Chmod(0o600); err != nil {
		return util.WrapError("chmod temp config", err)
	}
	if err := tmp.Close(); err != nil {
		return util.WrapError("close temp config", err)
	}
	if err := os.Rename(tmpName, c.filePath); err != nil {
		return util.WrapError("rename config", err)
	}
	if err := syncConfigDir(dir); err != nil {
		return fmt.Errorf("%w: storage did not confirm the write: %w", ErrSaveCommitted, err)
	}

	return nil
}

// cloneDataLocked returns the persisted fields with copies of the stream and
// recorder slices, which updates change in place.
func (c *Config) cloneDataLocked() ConfigData {
	data := c.ConfigData
	data.Streaming.Streams = slices.Clone(data.Streaming.Streams)
	data.Recording.Recorders = slices.Clone(data.Recording.Recorders)
	return data
}

// Committed reports whether a save reached the file, also when storage did not
// confirm it: the change is then in effect and the runtime must follow it.
func Committed(err error) bool { return err == nil || errors.Is(err, ErrSaveCommitted) }

// update applies change to a copy and saves it without holding mu, so readers
// such as the audio path never wait for storage. The copy goes live only if it
// replaced the file.
func (c *Config) update(change func(next *Config) error) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.mu.RLock()
	next := &Config{ConfigData: c.cloneDataLocked(), filePath: c.filePath}
	c.mu.RUnlock()

	if err := change(next); err != nil {
		return err
	}
	err := next.save()
	if Committed(err) {
		c.mu.Lock()
		c.ConfigData = next.ConfigData
		c.mu.Unlock()
	}
	return err
}

// Stream management.

// ConfiguredStreams returns a copy of all streams.
func (c *Config) ConfiguredStreams() []types.Stream {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.Streaming.Streams)
}

// Stream returns a copy of the stream with the given ID, or nil if not found.
func (c *Config) Stream(id string) *types.Stream {
	c.mu.RLock()
	defer c.mu.RUnlock()

	idx := c.findStreamIndex(id)
	if idx == -1 {
		return nil
	}
	s := c.Streaming.Streams[idx]
	return &s
}

func (c *Config) findStreamIndex(id string) int {
	return slices.IndexFunc(c.Streaming.Streams, func(s types.Stream) bool {
		return s.ID == id
	})
}

// AddStream adds a stream to the configuration and persists the change.
func (c *Config) AddStream(stream *types.Stream) error {
	if err := stream.Validate(); err != nil {
		return err
	}

	return c.update(func(next *Config) error {
		// Generate unique ID
		shortID, err := generateShortID()
		if err != nil {
			return fmt.Errorf("failed to generate ID: %w", err)
		}
		stream.ID = fmt.Sprintf("stream-%s", shortID)

		// New streams are enabled by default
		stream.Enabled = true
		stream.CreatedAt = time.Now().UnixMilli()

		next.Streaming.Streams = append(next.Streaming.Streams, *stream)
		if err := next.validateStreams(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidStreamConfig, err)
		}
		return nil
	})
}

// RemoveStream removes a stream from the configuration and persists the change.
func (c *Config) RemoveStream(id string) error {
	return c.update(func(next *Config) error {
		i := next.findStreamIndex(id)
		if i == -1 {
			return fmt.Errorf("%w: %s", ErrStreamNotFound, id)
		}
		next.Streaming.Streams = slices.Delete(next.Streaming.Streams, i, i+1)
		return nil
	})
}

// UpdateStream replaces a stream in the configuration and persists the change.
// It keeps the saved CreatedAt, and the saved password when stream has none
// and clearPassword is false. Once saved, stream is updated to match.
func (c *Config) UpdateStream(stream *types.Stream, clearPassword bool) error {
	resolved := *stream
	err := c.update(func(next *Config) error {
		i := next.findStreamIndex(resolved.ID)
		if i == -1 {
			return fmt.Errorf("%w: %s", ErrStreamNotFound, resolved.ID)
		}
		saved := next.Streaming.Streams[i]
		resolved.CreatedAt = saved.CreatedAt
		if !clearPassword {
			resolved.Password = cmp.Or(resolved.Password, saved.Password)
		}
		if err := resolved.Validate(); err != nil {
			return err
		}
		next.Streaming.Streams[i] = resolved
		if err := next.validateStreams(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidStreamConfig, err)
		}
		return nil
	})
	if Committed(err) {
		*stream = resolved
	}
	return err
}

// Recorder management.

// Recorder returns a copy of the recorder with the given ID, or nil if not found.
func (c *Config) Recorder(id string) *types.Recorder {
	c.mu.RLock()
	defer c.mu.RUnlock()

	idx := c.findRecorderIndex(id)
	if idx == -1 {
		return nil
	}
	r := c.Recording.Recorders[idx]
	return &r
}

func (c *Config) findRecorderIndex(id string) int {
	return slices.IndexFunc(c.Recording.Recorders, func(r types.Recorder) bool {
		return r.ID == id
	})
}

// AddRecorder adds a recorder, with a new ID unless it has one, and persists
// the change.
func (c *Config) AddRecorder(recorder *types.Recorder) error {
	if err := recorder.Validate(); err != nil {
		return err
	}

	if recorder.ID == "" {
		id, err := NewRecorderID()
		if err != nil {
			return err
		}
		recorder.ID = id
	}

	return c.update(func(next *Config) error {
		recorder.FilePrefix = ""

		// Apply retention days default if not specified
		recorder.RetentionDays = cmp.Or(recorder.RetentionDays, types.DefaultRetentionDays)
		// New recorders are enabled by default
		recorder.Enabled = true
		recorder.CreatedAt = time.Now().UnixMilli()

		next.Recording.Recorders = append(next.Recording.Recorders, *recorder)
		if err := next.validateRecorders(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRecorderConfig, err)
		}
		recorder.FilePrefix = next.Recording.Recorders[len(next.Recording.Recorders)-1].FilePrefix
		return nil
	})
}

// NewRecorderID returns a random recorder ID.
func NewRecorderID() (string, error) {
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return "", fmt.Errorf("failed to generate ID: %w", err)
	}
	return "recorder-" + hex.EncodeToString(idBytes), nil
}

// RemoveRecorder removes a recorder from the configuration and persists the change.
func (c *Config) RemoveRecorder(id string) error {
	return c.update(func(next *Config) error {
		i := next.findRecorderIndex(id)
		if i == -1 {
			return fmt.Errorf("%w: %s", ErrRecorderNotFound, id)
		}
		next.Recording.Recorders = slices.Delete(next.Recording.Recorders, i, i+1)
		return nil
	})
}

// UpdateRecorder replaces a recorder in the configuration and persists the
// change. It keeps the saved FilePrefix and CreatedAt, and the saved S3 secret
// when recorder has none and clearS3Secret is false. Once saved, recorder is
// updated to match.
func (c *Config) UpdateRecorder(recorder *types.Recorder, clearS3Secret bool) error {
	resolved := *recorder
	err := c.update(func(next *Config) error {
		i := next.findRecorderIndex(resolved.ID)
		if i == -1 {
			return fmt.Errorf("%w: %s", ErrRecorderNotFound, resolved.ID)
		}
		saved := next.Recording.Recorders[i]
		resolved.FilePrefix, resolved.CreatedAt = saved.FilePrefix, saved.CreatedAt
		if !clearS3Secret {
			resolved.S3SecretAccessKey = cmp.Or(resolved.S3SecretAccessKey, saved.S3SecretAccessKey)
		}
		if err := resolved.Validate(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRecorderConfig, err)
		}
		next.Recording.Recorders[i] = resolved
		if err := next.validateRecorders(); err != nil {
			return fmt.Errorf("%w: %w", ErrInvalidRecorderConfig, err)
		}
		return nil
	})
	if Committed(err) {
		*recorder = resolved
	}
	return err
}

// Getters for individual settings.

// AudioInput returns the configured audio input device.
func (c *Config) AudioInput() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Audio.Input
}

// GraphConfig returns a copy of the current Graph/Email configuration.
func (c *Config) GraphConfig() types.GraphConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return types.GraphConfig{
		TenantID:     c.Notifications.Email.TenantID,
		ClientID:     c.Notifications.Email.ClientID,
		ClientSecret: c.Notifications.Email.ClientSecret,
		FromAddress:  c.Notifications.Email.FromAddress,
		Recipients:   c.Notifications.Email.Recipients,
	}
}

// RecordingAPIKey returns the API key for recording REST endpoints.
func (c *Config) RecordingAPIKey() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.Recording.APIKey
}

// Individual setters.

// SetRecordingAPIKey updates the recording API key and persists the change.
func (c *Config) SetRecordingAPIKey(key string) error {
	return c.update(func(next *Config) error {
		next.Recording.APIKey = key
		return nil
	})
}

// Snapshot for atomic reads.

// Snapshot is a point-in-time copy of configuration values.
type Snapshot struct {
	// WebPort is the HTTP server port to listen on.
	WebPort int
	// WebBindAddress is the HTTP listener's numeric IP, or empty for all interfaces.
	WebBindAddress string
	// TrustedProxies lists explicitly trusted forwarding peers, copied for caller isolation.
	TrustedProxies []string
	// WebUser is the web interface login username.
	WebUser string
	// WebPassword is the web interface login password.
	WebPassword string

	// StationName is the station display name shown in the web UI header.
	StationName string
	// StationColorLight is the accent color for light theme (#RRGGBB).
	StationColorLight string
	// StationColorDark is the accent color for dark theme (#RRGGBB).
	StationColorDark string

	// AudioInput is the audio input device identifier (platform-specific).
	AudioInput string

	// DetectorSettingsSnapshot holds the silence and channel-imbalance detector
	// settings; its fields are promoted onto Snapshot.
	DetectorSettingsSnapshot

	// SilenceDumpEnabled reports whether audio incident dumping is enabled.
	SilenceDumpEnabled bool
	// SilenceDumpRetentionDays is how many days to keep audio incident dump files.
	SilenceDumpRetentionDays int

	// WebhookURL is the endpoint to POST audio alerts to.
	WebhookURL string
	// HeartbeatURL is the push heartbeat endpoint, or empty when disabled.
	HeartbeatURL string
	// WebhookEvents controls which audio events trigger webhook notifications.
	WebhookEvents types.EventSubscriptions
	// EmailEvents controls which audio events trigger email notifications.
	EmailEvents types.EventSubscriptions
	// ZabbixEvents controls which audio events trigger Zabbix notifications.
	// Internally this uses the unified event shape; AudioDump remains false for Zabbix.
	ZabbixEvents types.EventSubscriptions

	// ZabbixServer is the Zabbix trapper server hostname or IP.
	ZabbixServer string
	// ZabbixPort is the Zabbix trapper server port.
	ZabbixPort int
	// ZabbixHost is the host name as registered in Zabbix.
	ZabbixHost string
	// ZabbixSilenceKey is the item key for Zabbix silence trapper values.
	ZabbixSilenceKey string
	// ZabbixImbalanceKey is the item key for Zabbix channel imbalance trapper values.
	ZabbixImbalanceKey string
	// ZabbixUploadKey is the item key for Zabbix upload trapper values.
	ZabbixUploadKey string

	// GraphTenantID is the Azure AD tenant ID for Graph API authentication.
	GraphTenantID string
	// GraphClientID is the Azure app registration client ID.
	GraphClientID string
	// GraphClientSecret is the Azure app registration client secret.
	GraphClientSecret string
	// GraphFromAddress is the shared mailbox address to send emails from.
	GraphFromAddress string
	// GraphRecipients is a comma-separated list of email addresses to notify.
	GraphRecipients string

	// RecordingAPIKey is the secret key for external recording control via REST API.
	RecordingAPIKey string
	// RecordingMaxDurationMinutes is the maximum allowed duration for on-demand recordings.
	RecordingMaxDurationMinutes int

	// Streams lists configured stream destinations.
	Streams []types.Stream
	// Recorders lists configured recording destinations.
	Recorders []types.Recorder
}

// DetectorSettingsSnapshot is the subset of config read on the PCM metering path.
type DetectorSettingsSnapshot struct {
	// SilenceThreshold is the audio level in dB below which silence is detected.
	SilenceThreshold float64
	// SilenceDurationMs is how long audio must be below threshold before alerting.
	SilenceDurationMs int64
	// SilenceRecoveryMs is how long audio must be above threshold before clearing the alert.
	SilenceRecoveryMs int64
	// PeakHoldMs is how long the VU meter holds peak values before decay.
	PeakHoldMs int64

	// ChannelImbalanceThreshold is the strict L/R difference threshold in dB.
	ChannelImbalanceThreshold float64
	// ChannelImbalanceDurationMs is how long the imbalance must persist before alerting.
	ChannelImbalanceDurationMs int64
	// ChannelImbalanceRecoveryMs is how long balance must hold before clearing the alert.
	ChannelImbalanceRecoveryMs int64
}

// DetectorSettings returns a point-in-time copy of audio detector settings.
func (c *Config) DetectorSettings() DetectorSettingsSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.detectorSettings()
}

// detectorSettings copies the detector settings; the caller must hold c.mu.
func (c *Config) detectorSettings() DetectorSettingsSnapshot {
	return DetectorSettingsSnapshot{
		SilenceThreshold:           c.SilenceDetection.ThresholdDB,
		SilenceDurationMs:          c.SilenceDetection.DurationMs,
		SilenceRecoveryMs:          c.SilenceDetection.RecoveryMs,
		PeakHoldMs:                 c.SilenceDetection.PeakHoldMs,
		ChannelImbalanceThreshold:  c.ChannelImbalanceDetection.ThresholdDB,
		ChannelImbalanceDurationMs: c.ChannelImbalanceDetection.DurationMs,
		ChannelImbalanceRecoveryMs: c.ChannelImbalanceDetection.RecoveryMs,
	}
}

// Snapshot returns a point-in-time copy of all configuration values.
func (c *Config) Snapshot() Snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return Snapshot{
		// System
		WebPort:        c.System.Port,
		WebBindAddress: c.System.BindAddress,
		TrustedProxies: slices.Clone(c.System.TrustedProxies),
		WebUser:        c.System.Username,
		WebPassword:    c.System.Password,

		// Web/Branding
		StationName:       c.Web.StationName,
		StationColorLight: c.Web.ColorLight,
		StationColorDark:  c.Web.ColorDark,

		// Audio
		AudioInput: c.Audio.Input,

		// Silence & Channel Imbalance Detection
		DetectorSettingsSnapshot: c.detectorSettings(),

		// Audio incident dumps
		SilenceDumpEnabled:       c.SilenceDump.Enabled,
		SilenceDumpRetentionDays: c.SilenceDump.RetentionDays,

		// Notifications
		WebhookURL:    c.Notifications.Webhook.URL,
		HeartbeatURL:  c.Notifications.Heartbeat.URL,
		WebhookEvents: c.Notifications.Webhook.Events,
		EmailEvents:   c.Notifications.Email.Events,
		ZabbixEvents:  c.Notifications.Zabbix.Events.ToEventSubscriptions(),

		// Zabbix
		ZabbixServer:       c.Notifications.Zabbix.Server,
		ZabbixPort:         c.Notifications.Zabbix.Port,
		ZabbixHost:         c.Notifications.Zabbix.Host,
		ZabbixSilenceKey:   c.Notifications.Zabbix.SilenceKey,
		ZabbixImbalanceKey: c.Notifications.Zabbix.ImbalanceKey,
		ZabbixUploadKey:    c.Notifications.Zabbix.UploadKey,

		// Microsoft Graph
		GraphTenantID:     c.Notifications.Email.TenantID,
		GraphClientID:     c.Notifications.Email.ClientID,
		GraphClientSecret: c.Notifications.Email.ClientSecret,
		GraphFromAddress:  c.Notifications.Email.FromAddress,
		GraphRecipients:   c.Notifications.Email.Recipients,

		// Recording
		RecordingAPIKey:             c.Recording.APIKey,
		RecordingMaxDurationMinutes: c.Recording.MaxDurationMinutes,

		// Entities
		Streams:   slices.Clone(c.Streaming.Streams),
		Recorders: slices.Clone(c.Recording.Recorders),
	}
}

// HasWebhook reports whether a webhook URL is configured.
func (s *Snapshot) HasWebhook() bool {
	return s.WebhookURL != ""
}

// HasGraph reports whether Microsoft Graph email notifications are configured.
func (s *Snapshot) HasGraph() bool {
	return s.GraphTenantID != "" && s.GraphClientID != "" && s.GraphClientSecret != "" &&
		s.GraphFromAddress != "" && s.GraphRecipients != ""
}

// HasZabbixSilence reports whether Zabbix silence alerting is configured.
func (s *Snapshot) HasZabbixSilence() bool {
	return s.ZabbixServer != "" && s.ZabbixHost != "" && s.ZabbixSilenceKey != ""
}

// HasZabbixImbalance reports whether Zabbix channel imbalance alerting is configured.
func (s *Snapshot) HasZabbixImbalance() bool {
	return s.ZabbixServer != "" && s.ZabbixHost != "" && s.ZabbixImbalanceKey != ""
}

// HasZabbixUpload reports whether Zabbix upload alerting is configured.
func (s *Snapshot) HasZabbixUpload() bool {
	return s.ZabbixServer != "" && s.ZabbixHost != "" && s.ZabbixUploadKey != ""
}

// Atomic settings update.

// SettingsUpdate is the JSON payload applied by the settings endpoint in one validated save.
type SettingsUpdate struct {
	// AudioInput is the audio input device identifier (platform-specific).
	AudioInput string `json:"audio_input"`
	// SilenceThreshold is the audio level in dB below which silence is detected.
	SilenceThreshold float64 `json:"silence_threshold"`
	// SilenceDurationMs is how long audio must be below threshold before alerting.
	SilenceDurationMs int64 `json:"silence_duration_ms"`
	// SilenceRecoveryMs is how long audio must be above threshold before clearing the alert.
	SilenceRecoveryMs int64 `json:"silence_recovery_ms"`
	// PeakHoldMs is how long the VU meter holds peak values before decay.
	PeakHoldMs int64 `json:"peak_hold_ms"`
	// ChannelImbalanceThreshold is the strict L/R difference threshold in dB.
	ChannelImbalanceThreshold float64 `json:"channel_imbalance_threshold"`
	// ChannelImbalanceDurationMs is how long the imbalance must persist before alerting.
	ChannelImbalanceDurationMs int64 `json:"channel_imbalance_duration_ms"`
	// ChannelImbalanceRecoveryMs is how long balance must hold before clearing the alert.
	ChannelImbalanceRecoveryMs int64 `json:"channel_imbalance_recovery_ms"`
	// SilenceDumpEnabled reports whether audio incident dumping is enabled.
	SilenceDumpEnabled bool `json:"silence_dump_enabled"`
	// SilenceDumpRetentionDays is how many days to keep audio incident dump files.
	SilenceDumpRetentionDays int `json:"silence_dump_retention_days"`
	// WebhookURL is the endpoint to POST audio alerts to.
	WebhookURL string `json:"webhook_url"`
	// WebhookEvents controls which audio events trigger webhook notifications.
	WebhookEvents types.EventSubscriptions `json:"webhook_events"`
	// EmailEvents controls which audio events trigger email notifications.
	EmailEvents types.EventSubscriptions `json:"email_events"`
	// ZabbixEvents controls which audio events trigger Zabbix notifications.
	// This stays on the public Zabbix-specific shape to avoid exposing audio_dump.
	ZabbixEvents types.ZabbixEventSubscriptions `json:"zabbix_events"`
	// ZabbixServer is the Zabbix trapper server hostname or IP.
	ZabbixServer string `json:"zabbix_server"`
	// ZabbixPort is the Zabbix trapper server port.
	ZabbixPort int `json:"zabbix_port"`
	// ZabbixHost is the host name as registered in Zabbix.
	ZabbixHost string `json:"zabbix_host"`
	// ZabbixSilenceKey is the item key for Zabbix silence trapper values.
	ZabbixSilenceKey string `json:"zabbix_silence_key"`
	// ZabbixImbalanceKey is the item key for Zabbix channel imbalance trapper values.
	ZabbixImbalanceKey string `json:"zabbix_imbalance_key"`
	// ZabbixUploadKey is the item key for Zabbix upload trapper values.
	ZabbixUploadKey string `json:"zabbix_upload_key"`
	// GraphTenantID is the Azure AD tenant ID for Graph API authentication.
	GraphTenantID string `json:"graph_tenant_id"`
	// GraphClientID is the Azure app registration client ID.
	GraphClientID string `json:"graph_client_id"`
	// GraphClientSecret is the Azure app registration client secret.
	GraphClientSecret string `json:"graph_client_secret"`
	// GraphFromAddress is the shared mailbox address to send emails from.
	GraphFromAddress string `json:"graph_from_address"`
	// GraphRecipients is a comma-separated list of email addresses to notify.
	GraphRecipients string `json:"graph_recipients"`
	// RecordingMaxDurationMinutes is the maximum allowed duration for on-demand recordings.
	RecordingMaxDurationMinutes int `json:"recording_max_duration_minutes"`
	// ClearWebhookURL requests removal of the saved webhook URL.
	// Must not be combined with a non-empty WebhookURL value (conflict -> 400).
	ClearWebhookURL bool `json:"clear_webhook_url,omitempty"`
	// ClearGraphClientSecret requests removal of the saved Graph client secret.
	// Must not be combined with a non-empty GraphClientSecret value (conflict -> 400).
	ClearGraphClientSecret bool `json:"clear_graph_client_secret,omitempty"`
}

// Validate checks all settings fields and returns all validation errors.
//
//nolint:gocyclo // Validation functions naturally have many branches - one per field
func (s *SettingsUpdate) Validate() []string {
	var errs []string

	// Silence detection thresholds
	if msg := validateSilenceThreshold("silence_threshold", s.SilenceThreshold); msg != "" {
		errs = append(errs, msg)
	}
	if msg := validatePositiveMilliseconds("silence_duration_ms", s.SilenceDurationMs); msg != "" {
		errs = append(errs, msg)
	}
	if msg := validatePositiveMilliseconds("silence_recovery_ms", s.SilenceRecoveryMs); msg != "" {
		errs = append(errs, msg)
	}
	if msg := validatePeakHoldMs("peak_hold_ms", s.PeakHoldMs); msg != "" {
		errs = append(errs, msg)
	}

	// Channel imbalance detection thresholds
	if msg := validateChannelImbalanceThreshold("channel_imbalance_threshold", s.ChannelImbalanceThreshold); msg != "" {
		errs = append(errs, msg)
	}
	if msg := validatePositiveMilliseconds("channel_imbalance_duration_ms", s.ChannelImbalanceDurationMs); msg != "" {
		errs = append(errs, msg)
	}
	if msg := validatePositiveMilliseconds("channel_imbalance_recovery_ms", s.ChannelImbalanceRecoveryMs); msg != "" {
		errs = append(errs, msg)
	}

	if msg := validateNonNegativeDays("silence_dump_retention_days", s.SilenceDumpRetentionDays); msg != "" {
		errs = append(errs, msg)
	}

	// Webhook URL format
	for _, issue := range types.ValidateWebhookURL(s.WebhookURL, validation.AllowEmpty) {
		errs = append(errs, formatWebhookIssue("webhook_url", issue))
	}

	// Email address validation
	if msg := validateOptionalEmail("graph_from_address", s.GraphFromAddress); msg != "" {
		errs = append(errs, msg)
	}
	if msg := validateRecipients("graph_recipients", s.GraphRecipients); msg != "" {
		errs = append(errs, msg)
	}
	for _, issue := range (&types.ZabbixConfig{Port: s.ZabbixPort}).ValidationIssues() {
		errs = append(errs, formatZabbixIssue("zabbix_"+issue.Field, issue))
	}
	if s.ClearGraphClientSecret && s.GraphClientSecret != "" {
		errs = append(errs, "clear_graph_client_secret: conflicts with non-empty graph_client_secret")
	}
	if msg := validateMaxDurationMinutes("recording_max_duration_minutes", s.RecordingMaxDurationMinutes); msg != "" {
		errs = append(errs, msg)
	}
	if s.ClearWebhookURL && s.WebhookURL != "" {
		errs = append(errs, "clear_webhook_url: conflicts with non-empty webhook_url")
	}

	return errs
}

// ApplySettings validates and updates all settings atomically with a single
// file write, and reports whether it changed the audio input. An empty webhook
// URL or Graph client secret keeps the saved one unless its clear flag is set.
// Switching the audio input fails with ErrAudioInputUnchecked unless
// inputChecked reports that the caller checked s.AudioInput.
func (c *Config) ApplySettings(s *SettingsUpdate, inputChecked bool) (inputChanged bool, err error) {
	if errs := s.Validate(); len(errs) > 0 {
		return false, fmt.Errorf("invalid settings: %s", strings.Join(errs, "; "))
	}

	err = c.update(func(next *Config) error {
		// Audio
		inputChanged = s.AudioInput != next.Audio.Input
		if inputChanged && !inputChecked {
			return ErrAudioInputUnchecked
		}
		next.Audio.Input = s.AudioInput

		// Silence detection
		next.SilenceDetection.ThresholdDB = s.SilenceThreshold
		next.SilenceDetection.DurationMs = s.SilenceDurationMs
		next.SilenceDetection.RecoveryMs = s.SilenceRecoveryMs
		next.SilenceDetection.PeakHoldMs = s.PeakHoldMs

		// Channel imbalance detection
		next.ChannelImbalanceDetection.ThresholdDB = s.ChannelImbalanceThreshold
		next.ChannelImbalanceDetection.DurationMs = s.ChannelImbalanceDurationMs
		next.ChannelImbalanceDetection.RecoveryMs = s.ChannelImbalanceRecoveryMs

		next.SilenceDump.Enabled = s.SilenceDumpEnabled
		next.SilenceDump.RetentionDays = s.SilenceDumpRetentionDays

		// Notifications
		if s.ClearWebhookURL {
			next.Notifications.Webhook.URL = ""
		} else {
			next.Notifications.Webhook.URL = cmp.Or(s.WebhookURL, next.Notifications.Webhook.URL)
		}
		next.Notifications.Webhook.Events = s.WebhookEvents
		next.Notifications.Email.Events = s.EmailEvents
		next.Notifications.Zabbix.Events = s.ZabbixEvents
		next.Notifications.Zabbix.Server = s.ZabbixServer
		next.Notifications.Zabbix.Port = s.ZabbixPort
		next.Notifications.Zabbix.Host = s.ZabbixHost
		next.Notifications.Zabbix.SilenceKey = s.ZabbixSilenceKey
		next.Notifications.Zabbix.ImbalanceKey = s.ZabbixImbalanceKey
		next.Notifications.Zabbix.UploadKey = s.ZabbixUploadKey
		next.Notifications.Email.TenantID = s.GraphTenantID
		next.Notifications.Email.ClientID = s.GraphClientID
		if s.ClearGraphClientSecret {
			next.Notifications.Email.ClientSecret = ""
		} else {
			next.Notifications.Email.ClientSecret = cmp.Or(s.GraphClientSecret, next.Notifications.Email.ClientSecret)
		}
		next.Notifications.Email.FromAddress = s.GraphFromAddress
		next.Notifications.Email.Recipients = s.GraphRecipients

		// Recording
		next.Recording.MaxDurationMinutes = s.RecordingMaxDurationMinutes

		return nil
	})
	return inputChanged && Committed(err), err
}

// Utility functions.

// GenerateAPIKey returns a new random API key.
func GenerateAPIKey() string {
	return rand.Text()
}

func generateShortID() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
