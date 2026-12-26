# Event Log Reference

This document describes all events emitted by the encoder to the event log (`encoder.jsonl`).

## Log File Location

| Platform | Path |
|----------|------|
| Linux | `/var/log/encoder/{port}/encoder.jsonl` |
| macOS | `~/Library/Application Support/encoder/logs/{port}/encoder.jsonl` |
| Windows | `%PROGRAMDATA%\encoder\logs\{port}\encoder.jsonl` |

The active log rotates at 50 MiB and keeps one previous file at the same path
with a `.1` suffix. Recent event reads include both the active file and that
previous file.

## Common Event Structure

All events share this base structure:

```json
{
  "ts": "2024-01-15T14:30:00.123Z",
  "type": "event_type",
  "run": "H4KD7QZA",
  "stream_id": "stream-abc123",
  "msg": "Optional message",
  "details": { }
}
```

| Field | Type | Description |
|-------|------|-------------|
| `ts` | string | ISO 8601 timestamp |
| `type` | string | Event type identifier |
| `run` | string | Differs per encoder process |
| `stream_id` | string | Stream identifier (stream events only) |
| `msg` | string | Optional human-readable message |
| `details` | object | Type-specific details (see below) |

## Severity Levels

Events are categorized by severity for UI display:

| Severity | Color | Description |
|----------|-------|-------------|
| `error` | Red | Critical failures requiring attention |
| `warning` | Orange | Temporary issues or degraded state |
| `success` | Green | Positive state changes or completions |
| `info` | Gray | Neutral informational events |

---

## Stream Events

Stream events track the lifecycle and health of audio output streams. Local SRT
listener streams reuse the same event types: fan-out startup and successful
listener encoder restarts are logged as `stream_started`, listener encoder
failures are logged as `stream_error`/`stream_retry`, and listeners do not emit
`stream_stable` because a running listener is waiting for clients rather than a
confirmed remote output.

### Details Structure

```json
{
  "stream_name": "srt.example.com:9000",
  "mode": "caller",
  "retry": 3
}
```

| Field | Type | Description |
|-------|------|-------------|
| `stream_name` | string | Address of the stream: the remote `host:port` for a caller, the local bind address for a listener |
| `mode` | string | Stream mode at emit time; always present on stream events: `caller` or `listener` |
| `error` | string | Failure reason, only on `stream_error` |
| `retry` | int | Retry count, only on `stream_retry` and omitted when zero |

---

### `stream_started`

- **Severity:** `info`
- **UI Label:** Started
- **Triggered:** When a stream begins connecting to its destination, when a local SRT listener fan-out starts, or when a listener encoder successfully restarts after retry.

```json
{
  "ts": "2024-01-15T14:30:00.000Z",
  "type": "stream_started",
  "stream_id": "stream-4ce838a5",
  "details": {
    "stream_name": "srt.example.com:9000",
    "mode": "caller"
  }
}
```

---

### `stream_stable`

- **Severity:** `success`
- **UI Label:** Connected
- **Triggered:** When a caller stream's SRT dial has succeeded and the run is at least 10 seconds old. Local SRT listeners do not emit this event.

```json
{
  "ts": "2024-01-15T14:30:10.000Z",
  "type": "stream_stable",
  "stream_id": "stream-4ce838a5",
  "details": {
    "stream_name": "srt.example.com:9000",
    "mode": "caller"
  }
}
```

---

### `stream_error`

- **Severity:** `error`
- **UI Label:** Error
- **Triggered:** When a caller's encoder fails or its SRT connection fails or closes, or when a local SRT listener cannot bind or stops with an error, or its encoder fails. When a running listener encoder exits, the listener stays bound and only the encoder is retried. Without clients a listener encodes only the first second of each run and one second a minute, so an encoder fault can take up to a minute to show. Subscriber disconnects are not stream errors.

```json
{
  "ts": "2024-01-15T14:30:20.000Z",
  "type": "stream_error",
  "stream_id": "stream-4ce838a5",
  "details": {
    "stream_name": "srt.example.com:9000",
    "mode": "caller",
    "error": "connection to srt.example.com:9000 closed: srt: peer idle timeout"
  }
}
```

---

### `stream_retry`

- **Severity:** `warning`
- **UI Label:** Retry
- **Triggered:** When the reconnect of a caller, the rebind of a local SRT listener or the restart of its encoder is scheduled, before the backoff wait. There is no retry limit: the wait doubles from 3 seconds to at most 60, or at most 10 for the first 60 failed tries of a caller, plus up to 50% jitter. Retrying continues until the stream is stopped, disabled or removed.

```json
{
  "ts": "2024-01-15T14:30:20.001Z",
  "type": "stream_retry",
  "stream_id": "stream-4ce838a5",
  "details": {
    "stream_name": "srt.example.com:9000",
    "mode": "caller",
    "retry": 1
  }
}
```

---

### `stream_stopped`

- **Severity:** `info`
- **UI Label:** Stopped
- **Triggered:** When a stream is intentionally stopped (user action, stream update or deletion, or encoder shutdown), once per stop; a pending retry is cancelled. A caller that exits cleanly on its own also writes this event with the message `Stream ended normally` and is then retried. When the retry monitor itself removes a stream whose retries ended, it writes this event with the message `Stream stopped`.

```json
{
  "ts": "2024-01-15T15:00:00.000Z",
  "type": "stream_stopped",
  "stream_id": "stream-4ce838a5",
  "details": {
    "stream_name": "srt.example.com:9000",
    "mode": "caller"
  }
}
```

---

## Audio Events

Audio events track periods when audio levels drop below the configured threshold
(silence), periods when the left and right channels differ by too much (channel
imbalance), and periods when the audio input itself is unavailable. All of them
are returned by the `audio` type filter.

### Silence Details Structure

```json
{
  "incident_id": 42,
  "level_left_db": -48.5,
  "level_right_db": -52.3,
  "threshold_db": -40.0
}
```

| Field | Type | Description |
|-------|------|-------------|
| `incident_id` | int | Process-local identity shared by an incident's start, recovery, and dump events |
| `level_left_db` | float | Left channel RMS level in dB |
| `level_right_db` | float | Right channel RMS level in dB |
| `threshold_db` | float | Configured silence threshold in dB |
| `duration_ms` | int | Silence duration in milliseconds (`silence_end` and its `audio_dump_ready` event) |
| `reason` | string | `stopped` on a `silence_end` written because capture stopped (see below) |

---

### `silence_start`

- **Severity:** `warning`
- **UI Label:** Silence
- **Triggered:** When audio levels drop below threshold for the configured duration (hysteresis).

```json
{
  "ts": "2024-01-15T14:31:00.000Z",
  "type": "silence_start",
  "details": {
    "incident_id": 42,
    "level_left_db": -48.5,
    "level_right_db": -52.3,
    "threshold_db": -40.0
  }
}
```

---

### `silence_end`

- **Severity:** `success`
- **UI Label:** Recovered
- **Triggered:** When audio levels return above threshold after a silence period.

```json
{
  "ts": "2024-01-15T14:32:05.000Z",
  "type": "silence_end",
  "details": {
    "incident_id": 42,
    "level_left_db": -12.3,
    "level_right_db": -14.1,
    "threshold_db": -40.0,
    "duration_ms": 65000
  }
}
```

When the encoder stops capture during a silence (an audio input change, a stop from the tray, or a shutdown), it writes a `silence_end` with the marker `"reason": "stopped"`. The audio did not recover, so this event has only `incident_id` and `reason`. It has no levels, threshold or duration, so a consumer of the log must not expect those fields. It is shown with the label `Stopped`, severity `info` and reason `lifecycle`. No alert is sent for it. If the silence continues, a later `silence_start` opens a new incident. IDs differ within a process and can repeat after a restart. A source failure that the encoder retries does not end an open incident. A full log queue can drop this event.

```json
{
  "ts": "2024-01-15T14:32:05.000Z",
  "type": "silence_end",
  "details": {
    "incident_id": 42,
    "reason": "stopped"
  }
}
```

---

### `audio_dump_ready`

- **Severity:** `info`
- **UI Label:** Audio Dump
- **Triggered:** When an MP3 audio context file (15s before + after a silence or channel imbalance) has finished encoding. Fired as a separate event after the matching recovery because MP3 encoding takes additional time.

```json
{
  "ts": "2024-01-15T14:34:16.000Z",
  "type": "audio_dump_ready",
  "details": {
    "trigger": "channel_imbalance",
    "incident_id": 43,
    "level_left_db": -8.0,
    "level_right_db": -9.5,
    "balance_db": 1.5,
    "imbalance_db": 1.5,
    "threshold_db": 12.0,
    "duration_ms": 180000,
    "dump_path": "/var/log/encoder/8080/dumps",
    "dump_filename": "channel-imbalance-2024-01-15_14-31-00-43.mp3",
    "dump_size_bytes": 245760,
    "dump_error": ""
  }
}
```

| Field | Type | Description |
|-------|------|-------------|
| `trigger` | string | Incident source: `silence` or `channel_imbalance` |
| `incident_id` | int | Process-local identity shared with the matching incident events |
| `level_left_db` | float | Final left channel RMS level in dB |
| `level_right_db` | float | Final right channel RMS level in dB |
| `balance_db` | float | Final signed L/R difference; present for channel imbalance dumps |
| `imbalance_db` | float | Final absolute L/R difference; present for channel imbalance dumps |
| `threshold_db` | float | Configured threshold for the incident source |
| `duration_ms` | int | Incident duration in milliseconds |
| `dump_path` | string | Directory where the dump file is saved |
| `dump_filename` | string | Name of the audio dump file |
| `dump_size_bytes` | int | Size of the dump file in bytes |
| `dump_error` | string | Encoding or capture error, when present |

If encoding fails, `dump_size_bytes` is omitted and `dump_error` contains the error message. Webhook payloads use the same `audio_dump_ready` event and `trigger` field. The existing `audio_dump` subscription controls delivery for both incident sources.

---

### Channel Imbalance Details Structure

Channel imbalance events carry the live levels plus the signed and absolute L/R
difference. Imbalance is only evaluated while at least one channel is above the
silence threshold (the presence floor), so the *instantaneous* silence and
imbalance conditions are mutually exclusive. The *confirmed* states can still
briefly overlap during their recovery windows: an imbalance that is still
counting down its recovery time can coexist with a silence that has already been
confirmed (and vice versa), depending on the two detectors' relative duration
and recovery settings.

```json
{
  "incident_id": 43,
  "level_left_db": -6.2,
  "level_right_db": -56.0,
  "balance_db": 49.8,
  "imbalance_db": 49.8,
  "threshold_db": 12.0
}
```

| Field | Type | Description |
|-------|------|-------------|
| `incident_id` | int | Process-local identity shared by an incident's start, recovery, and dump events |
| `level_left_db` | float | Left channel RMS level in dB |
| `level_right_db` | float | Right channel RMS level in dB |
| `balance_db` | float | Signed L/R difference in dB (positive = left louder) |
| `imbalance_db` | float | Absolute L/R difference in dB (the alarm magnitude) |
| `threshold_db` | float | Configured channel imbalance threshold in dB |
| `duration_ms` | int | Imbalance duration in milliseconds (`channel_imbalance_end` and its `audio_dump_ready` event) |
| `reason` | string | `stopped` on a `channel_imbalance_end` written because capture stopped (see below) |

---

### `channel_imbalance_start`

- **Severity:** `warning`
- **UI Label:** Imbalance
- **Triggered:** When the absolute L/R level difference stays above the threshold for the configured duration (hysteresis), while audio is present.

```json
{
  "ts": "2024-01-15T14:31:00.000Z",
  "type": "channel_imbalance_start",
  "details": {
    "incident_id": 43,
    "level_left_db": -6.2,
    "level_right_db": -56.0,
    "balance_db": 49.8,
    "imbalance_db": 49.8,
    "threshold_db": 12.0
  }
}
```

---

### `channel_imbalance_end`

- **Severity:** `success`
- **UI Label:** Balanced
- **Triggered:** When the channels are balanced again (or audio drops away) for the configured recovery time after an imbalance period.

```json
{
  "ts": "2024-01-15T14:34:00.000Z",
  "type": "channel_imbalance_end",
  "details": {
    "incident_id": 43,
    "level_left_db": -8.0,
    "level_right_db": -9.5,
    "balance_db": 1.5,
    "imbalance_db": 1.5,
    "threshold_db": 12.0,
    "duration_ms": 180000
  }
}
```

When the encoder stops capture during an imbalance, it writes a `channel_imbalance_end` with only `incident_id` and `"reason": "stopped"`, in the same way and with the same display as a stopped `silence_end`.

---

### Input Details Structure

```json
{
  "input": "default:CARD=sndrpihifiberry",
  "error": "capture device disconnected: no such device"
}
```

| Field | Type | Description |
|-------|------|-------------|
| `input` | string | Configured audio input (device name or `dante://` URI) |
| `error` | string | Why the first failed attempt of the outage ended: the capture error, or `no audio from input within 30s` / `no audio from input for 10s` (`input_lost` only) |
| `duration_ms` | int | How long the input was unavailable: from when the encoder declared it lost (for an input that stopped sending audio, about 10 seconds after its last audio) until the start of the steady audio that confirmed it, excluding the 10-second confirmation itself (`input_restored` only) |

---

### `input_lost`

- **Severity:** `error`
- **UI Label:** Input Lost
- **Triggered:** Once per outage, when audio capture from the configured input stops: an error, an unexpected exit, no audio within 30 seconds of opening the input, or no audio for 10 seconds after it started. The encoder keeps reopening the input (waiting 3 seconds doubling up to 10 seconds, plus up to 50% jitter, after each failed attempt) and never gives up; further failed attempts in the same outage do not log new events. This event also alerts every channel configured for audio alerts at that moment (webhook, email, Zabbix), regardless of per-event toggles.

```json
{
  "ts": "2024-01-15T03:00:00.000Z",
  "type": "input_lost",
  "details": {
    "input": "default:CARD=sndrpihifiberry",
    "error": "capture device disconnected: no such device"
  }
}
```

---

### `input_restored`

- **Severity:** `success`
- **UI Label:** Input Restored
- **Triggered:** When the input has delivered steady audio (no pause over 2 seconds) for 10 seconds again after an `input_lost`. An outage stays open across stopping and starting the encoder, so the first confirmed input after the encoder is started again, also from a newly selected device, closes it. After a process restart, the latest input event in the retained active and rotated logs restores an open outage; its duration includes the restart. If that event is already `input_restored`, no extra recovery is sent. Sent to every channel configured for audio alerts at that moment, each in the order the events happened. When a channel is backed up, its oldest queued input alerts are dropped, so the latest state is never the one dropped.

```json
{
  "ts": "2024-01-15T03:06:40.000Z",
  "type": "input_restored",
  "details": {
    "input": "default:CARD=sndrpihifiberry",
    "duration_ms": 390000
  }
}
```

Webhook payloads use `event` `input_lost` or `input_restored` with `input`,
`last_error` (lost) and `duration_ms` (restored). Zabbix receives
`event=INPUT_LOST` and `event=INPUT_RESTORED duration_ms=...` on the silence
key, without the input name or error: the template matches substrings of that
item, so free text could fire or clear the silence triggers.

---

### Channel Imbalance Notifications

When enabled per channel, `channel_imbalance_start` and
`channel_imbalance_end` also dispatch notifications. Webhook payloads include
`event`, `level_left_db`, `level_right_db`, `balance_db`, `imbalance_db`, the
existing `threshold` field, and `duration_ms` on `channel_imbalance_end`.
Microsoft Graph email notifications include the same measurements in human
readable form. Zabbix uses the dedicated imbalance trapper key with
`event=CHANNEL_IMBALANCE` on start and `event=CHANNEL_BALANCED` on recovery.
When audio incident dumps are enabled, the recovery also starts the 15-second
post-incident capture; the resulting `audio_dump_ready` webhook or email uses
the existing `audio_dump` subscription. Zabbix does not receive dump files.

---

## Recorder Events

Recorder events track the lifecycle of audio recording, file uploads, and cleanup operations.

### Details Structure

```json
{
  "recorder_name": "Archive",
  "filename": "Archive-2024-01-15-14-00.mp3",
  "codec": "mp3",
  "storage_mode": "both",
  "s3_key": "recordings/Archive/Archive-2024-01-15-14-00.mp3",
  "error": "",
  "retry": 0,
  "files_deleted": 5,
  "storage_type": "local"
}
```

| Field | Type | Description |
|-------|------|-------------|
| `recorder_name` | string | Human-readable recorder name |
| `filename` | string | Recording filename |
| `codec` | string | Audio codec: `mp3`, `opus`, `pcm` |
| `storage_mode` | string | Storage mode: `local`, `s3`, `both` |
| `s3_key` | string | S3 object key (for upload events) |
| `error` | string | Error message (if applicable) |
| `retry` | int | Retry attempt number (upload events only) |
| `files_deleted` | int | Number of files deleted (cleanup only) |
| `storage_type` | string | Storage cleaned: `local` or `s3` |

---

### `recorder_started`

- **Severity:** `info`
- **UI Label:** Started
- **Triggered:** When a recorder begins recording audio.

```json
{
  "ts": "2024-01-15T14:00:00.000Z",
  "type": "recorder_started",
  "details": {
    "recorder_name": "Archive",
    "codec": "mp3",
    "storage_mode": "both"
  }
}
```

---

### `recorder_stopped`

- **Severity:** `info`
- **UI Label:** Stopped
- **Triggered:** When a recorder stops recording (user action, encoder shutdown, or max duration reached).

```json
{
  "ts": "2024-01-15T15:00:00.000Z",
  "type": "recorder_stopped",
  "details": {
    "recorder_name": "Archive",
    "codec": "mp3",
    "storage_mode": "both"
  }
}
```

---

### `recorder_error`

- **Severity:** `error`
- **UI Label:** Error
- **Triggered:** When a recorder encounters an error (path not writable, output reservation or upload-queue failure, encoder write or finalize failure, writer-drain timeout, failure to start the next hourly file, a recording recovered after a crash, etc.). Each failed finalization emits exactly one event, including when the encoder is killed to release a blocked writer. File-specific failures include `filename` and the error. Failed outputs are retained for inspection and never uploaded; retention does not remove them. Delete the file and restart the service once it has been handled. A failed hourly finalize can leave the next file `running`: `status.error` then carries the last warning until the next successful rotation, Stop or successful start. The recorder card follows the process state, while `/ready` and the dashboard station status warn about the recorder until the warning clears. Output names are reserved exclusively before the encoder starts; an unrelated replacement detected at finalization is left untouched and is not uploaded.

```json
{
  "ts": "2024-01-15T14:00:05.000Z",
  "type": "recorder_error",
  "details": {
    "recorder_name": "Archive",
    "codec": "mp3",
    "storage_mode": "local",
    "error": "local path is not writable"
  }
}
```

---

### `recorder_file`

- **Severity:** `info`
- **UI Label:** New File
- **Triggered:** When a new recording file is created (at start or hourly boundary). At an hourly boundary this is logged when the next file starts, before the previous one is finalized, so there is no gap between files.

```json
{
  "ts": "2024-01-15T14:00:00.000Z",
  "type": "recorder_file",
  "details": {
    "recorder_name": "Archive",
    "filename": "Archive-2024-01-15-14-00.mp3",
    "codec": "mp3",
    "storage_mode": "both"
  }
}
```

---

### `upload_queued`

- **Severity:** `info`
- **UI Label:** Upload Queued
- **Triggered:** When a finished recording is handed to the upload queue.

```json
{
  "ts": "2024-01-15T15:00:00.000Z",
  "type": "upload_queued",
  "details": {
    "recorder_name": "Archive",
    "filename": "Archive-2024-01-15-14-00.mp3",
    "codec": "mp3",
    "storage_mode": "both",
    "s3_key": "recordings/Archive/Archive-2024-01-15-14-00.mp3"
  }
}
```

---

### `upload_completed`

- **Severity:** `success`
- **UI Label:** Uploaded
- **Triggered:** When a file has been successfully uploaded to S3.

```json
{
  "ts": "2024-01-15T15:00:30.000Z",
  "type": "upload_completed",
  "details": {
    "recorder_name": "Archive",
    "filename": "Archive-2024-01-15-14-00.mp3",
    "codec": "mp3",
    "storage_mode": "both",
    "s3_key": "recordings/Archive/Archive-2024-01-15-14-00.mp3"
  }
}
```

---

### `upload_failed`

- **Severity:** `error`
- **UI Label:** Upload Failed
- **Triggered:** When an S3 upload attempt fails. The recording stays queued; `retry` is the number of earlier failed attempts.

```json
{
  "ts": "2024-01-15T15:00:30.000Z",
  "type": "upload_failed",
  "details": {
    "recorder_name": "Archive",
    "filename": "Archive-2024-01-15-14-00.mp3",
    "codec": "mp3",
    "storage_mode": "s3",
    "s3_key": "recordings/Archive/Archive-2024-01-15-14-00.mp3",
    "error": "AccessDenied: Access Denied",
    "retry": 0
  }
}
```

---

### `upload_retry`

- **Severity:** `warning`
- **UI Label:** Retry
- **Triggered:** When a failed upload is attempted again: a minute after the first failure, doubling up to an hour between attempts, or sooner once another upload from the same recorder to the same bucket succeeds. Uploads are retried until they succeed; a stop or restart does not reset the count.

```json
{
  "ts": "2024-01-15T16:00:00.000Z",
  "type": "upload_retry",
  "details": {
    "recorder_name": "Archive",
    "filename": "Archive-2024-01-15-14-00.mp3",
    "codec": "mp3",
    "storage_mode": "s3",
    "s3_key": "recordings/Archive/Archive-2024-01-15-14-00.mp3",
    "retry": 1
  }
}
```

---

### `upload_overdue` / `upload_overdue_cleared`

- **Severity:** `error` / `success`
- **UI Label:** Uploads Overdue / Uploads Delivered
- **Triggered:** `upload_overdue` when at least one finished recording has waited two hours for S3; `upload_overdue_cleared` once none is overdue any longer. One incident covers all recorders. Both also alert every configured notification channel (webhook, email, Zabbix) and an open incident survives a restart while its opening event is still in the retained logs, so a later delivery still clears it.

```json
{
  "ts": "2024-01-15T17:00:00.000Z",
  "type": "upload_overdue",
  "msg": "Recording uploads overdue",
  "details": {
    "count": 2,
    "oldest": "2024-01-15T15:00:00Z",
    "recorders": ["Archive"],
    "error": "RequestTimeout: request timed out"
  }
}
```

---

### `recording_storage_low` / `recording_storage_restored`

Recording storage warnings have category `recorder`, severity `warning`, reason `problem`;
recovery has severity `success`, reason `recovery`. Incidents are grouped by path, independently
of recorder names and upload incidents. Checks run on manager start and every minute, outside
capture/status locks. All paths are checked at once. Warnings fire below 1 GiB or 5% available,
or when a probe fails or takes over 10 seconds; a path whose earlier probe still hangs is
reported unavailable without a new probe. Only transitions produce alerts. A path that switches between low and unavailable logs another
`recording_storage_low` in the same incident and notifies email and webhook again, since freeing
space and fixing a mount are different jobs; Zabbix keeps its open problem. A low or unavailable path recovers only once it has the threshold plus
max(1 GiB, 2.5%) available, also across a restart; on volumes under 3 GiB the margin is capped at
half the space above the threshold, and a volume smaller than the threshold stays low. Free space
that swings by more than the margin can still alert repeatedly. These checks never delete
recordings.

Details: `path`, `available_bytes` (including zero), `total_bytes` (on Linux and macOS used plus
available to the process, leaving out free blocks reserved for root), `threshold_bytes`,
`recovery_bytes`, `low`, `error` (when a check failed), and `checked_at`. A failed probe is not
a recovery.
Webhook events use the same two event names and carry the aggregate snapshot in `storage_paths`;
email and the separate Zabbix `<upload key>.storage` item also report aggregate recovery only
when no monitored path remains unhealthy. `/ready` judges the cached observations, rejects
observations older than three minutes, and keeps a low path not ready until it reaches
`recovery_bytes`.

---

### `cleanup_completed`

- **Severity:** `success`
- **UI Label:** Cleanup
- **Triggered:** When retention cleanup deletes old files (runs hourly).

```json
{
  "ts": "2024-01-15T15:00:00.000Z",
  "type": "cleanup_completed",
  "details": {
    "recorder_name": "Archive",
    "files_deleted": 24,
    "storage_type": "local"
  }
}
```

---

## API Access

Events can be retrieved via the REST API:

```
GET /api/events?limit=50&offset=0&type=recorder
```

| Parameter | Type | Description |
|-----------|------|-------------|
| `limit` | int | Maximum events to return (default: 50, max: 500) |
| `offset` | int | Number of events to skip for pagination (default: 0) |
| `type` | string | Filter: `stream`, `audio`, `recorder`, or omit for all |

### Response

`severity`, `category`, `reason`, `label`, `detail`, and `groups` are added by
the API when events are read. They are not stored in the JSON Lines file
described above.

```json
{
  "events": [
    {
      "ts": "2026-06-21T10:02:00Z",
      "type": "upload_completed",
      "severity": "success",
      "category": "recorder",
      "reason": "routine",
      "label": "Uploaded",
      "detail": "hourly.mp3 - MP3",
      "details": {
        "filename": "hourly.mp3",
        "codec": "mp3"
      }
    }
  ],
  "groups": {
    "attention": [],
    "resolved": [],
    "activity": [],
    "routine": [
      {
        "key": "routine:1:2026-06-21T10:02:00Z",
        "category": "recorder",
        "severity": "success",
        "title": "Hourly recording",
        "statusText": "Normal",
        "events": [
          {
            "ts": "2026-06-21T10:02:00Z",
            "type": "upload_completed",
            "label": "Uploaded",
            "detail": "hourly.mp3 - MP3"
          }
        ]
      }
    ],
    "routineCount": 1
  },
  "has_more": false
}
```

| Field | Values | Description |
|-------|--------|-------------|
| `severity` | `error`, `warning`, `success`, `info`, `unknown` | Display severity derived from `type` |
| `category` | `stream`, `audio`, `recorder`, `unknown` | Emitting subsystem derived from `type` |
| `reason` | `problem`, `recovery`, `lifecycle`, `routine`, `unknown` | Why the event matters in the UI |
| `label` | string | Short event label derived from `type` |
| `detail` | string | Display detail derived from `details`, omitted when empty |
| `groups` | object | Historical grouping for the events UI: `attention`, `resolved`, `activity`, `routine`, and `routineCount` |

Grouping is computed over the returned event window only. If an API client uses
small `limit` values or non-zero `offset` pagination, an incident can be split
across pages and therefore grouped differently on each page. An open incident
that began before the window seems to start at its first problem event inside it,
and is missing from `attention` if there is none. The embedded UI therefore
always asks for the 500 newest events.

A successful response is compressed with gzip when `Accept-Encoding` lists `gzip`
with a weight above 0.

A stream incident starts with `stream_error` or `stream_retry` and is listed
under `attention` with status `Ongoing` until it ends:

- `stream_stable` (callers) or `stream_started` (listeners) moves it to
  `resolved` with status `Resolved`.
- `stream_stopped` moves it to `resolved` with status `Stopped` and severity
  `info`: the stream was stopped or deleted rather than recovered. A
  `stream_stopped` with the message `Stream ended normally` is followed by a
  retry and leaves the incident open.
- An ongoing incident for a stream ID that is no longer configured is also shown
  as `Stopped`, for example when its `stream_stopped` falls outside the
  returned window.

Events and stops are not ordered across a concurrent stop or restart of the same
stream. An event already in flight can be written after the stop, which shows a
stopped stream as ongoing, and an old stop can be written after a replacement's
first failure, which shows that failure as stopped until its next retry event.

A silence or channel imbalance incident ends the same way: a normal end shows it
as `Resolved`, and an end with `"reason": "stopped"` shows it as `Stopped` with
severity `info`, without a duration chip or an audio dump.

---

## Event Summary Table

| Event Type | Category | Severity | Reason | UI Label | Trigger |
|------------|----------|----------|--------|----------|---------|
| `stream_started` | stream | info | lifecycle | Started | Stream begins connecting or listener fan-out starts |
| `stream_stable` | stream | success | recovery | Connected | Caller stream connected, run at least 10s old |
| `stream_error` | stream | error | problem | Error | Stream encounters error |
| `stream_retry` | stream | warning | problem | Retry | Caller, listener or listener encoder retry scheduled |
| `stream_stopped` | stream | info | lifecycle | Stopped | Stream stopped, updated, or deleted |
| `silence_start` | audio | warning | problem | Silence | Audio below threshold |
| `silence_end` | audio | success | recovery | Recovered | Audio returns above threshold; `info`, `lifecycle`, `Stopped` when capture stopped |
| `audio_dump_ready` | audio | info | lifecycle | Audio Dump | MP3 context file ready after silence or channel imbalance |
| `channel_imbalance_start` | audio | warning | problem | Imbalance | L/R level difference above threshold |
| `channel_imbalance_end` | audio | success | recovery | Balanced | L/R channels balanced again; `info`, `lifecycle`, `Stopped` when capture stopped |
| `input_lost` | audio | error | problem | Input Lost | Audio capture from the input stopped |
| `input_restored` | audio | success | recovery | Input Restored | Input delivered audio for 10s again after a loss |
| `recorder_started` | recorder | info | lifecycle | Started | Recorder begins recording |
| `recorder_stopped` | recorder | info | lifecycle | Stopped | Recorder stops recording |
| `recorder_error` | recorder | error | problem | Error | Recorder encounters error |
| `recorder_file` | recorder | info | routine | New File | New recording file created |
| `upload_queued` | recorder | info | routine | Upload Queued | File queued for S3 upload |
| `upload_completed` | recorder | success | routine | Uploaded | S3 upload successful |
| `upload_failed` | recorder | error | problem | Upload Failed | S3 upload failed |
| `upload_retry` | recorder | warning | problem | Retry | Failed upload being retried |
| `upload_overdue` | recorder | error | problem | Uploads Overdue | Recordings waiting two hours for S3 |
| `upload_overdue_cleared` | recorder | success | recovery | Uploads Delivered | No recording overdue any longer |
| `recording_storage_low` | recorder | warning | problem | Storage Low | Recording path low or unavailable |
| `recording_storage_restored` | recorder | success | recovery | Storage Restored | Recording path recovered |
| `cleanup_completed` | recorder | success | routine | Cleanup | Retention cleanup completed |
