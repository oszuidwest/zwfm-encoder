import { expect, test } from 'bun:test';

import '../web/eventHelpers.js';
import { loadApp } from './appHarness.js';

const push = { id: 'push', host: 'stream.example.com', port: 9000, stream_id: 'studio', mode: 'caller', enabled: true };
const backup = { ...push, id: 'backup', stream_id: 'backup' };
const listener = { id: 'pull', host: '0.0.0.0', port: 9001, mode: 'listener', enabled: true };
const hourly = { id: 'rec', name: 'Archive', recording_mode: 'hourly', enabled: true };
const onDemand = { id: 'show', name: 'Show', recording_mode: 'ondemand', enabled: true };

// The server includes listener_drops even when it is zero.
const running = (extra = {}) => ({ state: 'running', listener_drops: 0, ...extra });
const failed = (extra = {}) => ({ state: 'error', listener_drops: 0, ...extra });
const stopped = (extra = {}) => ({ state: 'stopped', listener_drops: 0, ...extra });

function dashboard({ streams = [], recorders = [], audioInput = 'hw:0' } = {}) {
    const { app } = loadApp({
        window: { eventUIHelpers: globalThis.eventUIHelpers },
        setTimeout: () => 0,
        clearTimeout() {},
    });
    app.configLoaded = true;
    app.config.audio_input = audioInput;
    app.streams = streams;
    app.recorders = recorders;
    return app;
}

function status(app, { encoder = {}, streams = {}, recorders = {}, ...rest } = {}) {
    app.handleStatus({
        type: 'status',
        mp3_available: true,
        recording_available: true,
        encoder: { state: 'running', uptime_seconds: 60, input_ready: true, input_started: true, stream_count: app.streams.length, ...encoder },
        stream_status: streams,
        recorder_statuses: recorders,
        event_seq: 0,
        uploads: { pending: 0, overdue: 0, failed: 0, lost: 0 },
        recording_storage: null,
        ...rest,
    });
    return app.stationStatus;
}

function levels(app, message) {
    app.handleLevels({ left: -20, right: -20, peak_left: -12, peak_right: -12, balance_db: 0, imbalance_db: 0, ...message });
    return app.stationStatus;
}

const pill = (s) => [s.level, s.label];

test('connected streams put the station on air', () => {
    const app = dashboard({ streams: [push, listener] });
    const s = status(app, { streams: { push: running({ stable: true }), pull: running({ encoder_running: true }) } });
    expect(pill(s)).toEqual(['ok', 'On air']);
    expect(s.issues).toEqual([]);
});

test('the station waits for the first audio, and loses the air when audio stops', () => {
    const app = dashboard({ streams: [push] });
    const streams = { push: running({ stable: true }) };
    expect(pill(status(app, { encoder: { input_ready: false, input_started: false }, streams }))).toEqual(['pending', 'Waiting for audio']);
    expect(pill(status(app, { streams }))).toEqual(['ok', 'On air']);

    const stalled = status(app, { encoder: { input_ready: false }, streams });
    expect(pill(stalled)).toEqual(['danger', 'Off air']);
    expect(stalled.issues[0]).toMatchObject({ title: 'Input lost', detail: 'The input stopped delivering audio' });

    // A restart starts a new run that has not delivered audio yet.
    expect(pill(status(app, { encoder: { input_ready: false, input_started: false }, streams }))).toEqual(['pending', 'Waiting for audio']);
});

test('an input that keeps failing to reopen is off air, not starting', () => {
    const app = dashboard({ streams: [push] });
    const s = status(app, {
        encoder: { state: 'starting', input_ready: false, source_retry_count: 3, last_error: 'open hw:0: no such device' },
    });
    expect(pill(s)).toEqual(['danger', 'Off air']);
    expect(s.issues[0]).toMatchObject({ key: 'input', title: 'Input lost', detail: 'Reconnecting, attempt 3 · No such device' });

    expect(pill(status(dashboard(), { encoder: { state: 'starting', input_ready: false } }))).toEqual(['pending', 'Starting...']);
    // An outage that is still open after a restart stays reported while the input opens.
    expect(pill(status(dashboard(), { encoder: { state: 'starting', input_ready: false, input_lost: true } }))).toEqual(['danger', 'Off air']);
});

test('a restart that hangs while stopping is reported', () => {
    const s = status(dashboard(), {
        encoder: { state: 'stopping', input_ready: false, restart_stalled: true, last_error: 'audio input restart is still waiting for the previous input and streams to stop' },
    });
    expect(pill(s)).toEqual(['danger', 'Off air']);
    expect(s.issues[0].title).toBe('Input restart stalled');

    // An input error kept through a normal stop is not a stalled restart.
    const lost = status(dashboard(), { encoder: { state: 'stopping', input_ready: false, last_error: 'open hw:0: no such device' } });
    expect(pill(lost)).toEqual(['danger', 'Off air']);
    expect(lost.issues[0]).toMatchObject({ title: 'Input lost', detail: 'No such device' });
    expect(pill(status(dashboard(), { encoder: { state: 'stopping', input_ready: false, input_lost: true } }))).toEqual(['danger', 'Off air']);
    expect(pill(status(dashboard(), { encoder: { state: 'stopping', input_ready: false } }))).toEqual(['pending', 'Stopping...']);
});

test('a failing stream is counted in the pill and explained in an alert', () => {
    const app = dashboard({ streams: [push, backup] });
    const s = status(app, {
        streams: {
            push: failed({ retry_count: 3, error: 'connect to stream.example.com:9000: dial udp: connection refused' }),
            backup: running({ stable: true }),
        },
    });
    expect(pill(s)).toEqual(['danger', '1 problem']);
    expect(s.issues).toEqual([{
        key: 'stream:push',
        severity: 'danger',
        title: 'Stream down: stream.example.com:9000 #studio',
        detail: 'Connection refused · retry 3',
    }]);
});

test('two failing streams to one server keep an alert each', () => {
    const app = dashboard({ streams: [push, backup, listener] });
    const s = status(app, {
        streams: { push: failed({ error: 'x' }), backup: failed({ error: 'y' }), pull: running({ encoder_running: true }) },
    });
    expect(s.issues.map(i => i.key)).toEqual(['stream:push', 'stream:backup']);
    expect(s.issues.map(i => i.title)).toEqual([
        'Stream down: stream.example.com:9000 #studio',
        'Stream down: stream.example.com:9000 #backup',
    ]);
});

test('a stream that stays stopped counts as down after a short grace', () => {
    const app = dashboard({ streams: [push] });
    const stoppedPush = { push: stopped() };
    expect(pill(status(app, { streams: stoppedPush }))).toEqual(['pending', 'Connecting...']);

    app.stoppedSince['stream:push'] -= 11_000;
    const s = status(app, { streams: stoppedPush });
    expect(pill(s)).toEqual(['danger', 'Off air']);
    expect(s.issues[0].detail).toBe('Not running');

    status(app, { streams: { push: running({ stable: true }) } });
    expect(pill(status(app, { streams: stoppedPush }))).toEqual(['pending', 'Connecting...']);
});

test('a listener whose encoder failed after a long run counts as down', () => {
    // A long listener encoder run resets retry_count to zero on failure, so the server omits it.
    const app = dashboard({ streams: [listener] });
    const s = status(app, { streams: { pull: running({ error: 'listener encoder: write: broken pipe' }) } });
    expect(pill(s)).toEqual(['danger', 'Off air']);
    expect(s.issues[0].detail).toBe('Broken pipe');
});

test('silence escalates with its duration and keeps it while audio returns', () => {
    const app = dashboard();
    status(app);
    let s = levels(app, { silence: true, silence_level: 'active', silence_duration_ms: 16_000 });
    expect(pill(s)).toEqual(['warning', '1 problem']);
    expect(s.issues[0].detail).toBe('No audio for 16s');

    expect(levels(app, { silence: true, silence_level: 'active', silence_duration_ms: 61_000 }).level).toBe('danger');

    // During recovery the server omits the duration.
    s = levels(app, { silence: true, silence_level: 'active' });
    expect(pill(s)).toEqual(['danger', '1 problem']);
    expect(s.issues[0].detail).toBe('Audio returning after 1m 1s');

    expect(levels(app, {}).issues).toEqual([]);
});

test('channel imbalance shows the difference, then that it is recovering', () => {
    const app = dashboard();
    status(app);
    const active = { channel_imbalance: true, channel_imbalance_level: 'active', balance_db: -14.2, imbalance_db: 14.2 };
    expect(levels(app, { ...active, channel_imbalance_duration_ms: 20_000 }).issues[0].detail).toBe('Left and right differ by 14.2 dB');
    expect(levels(app, { ...active, balance_db: 0, imbalance_db: 0 }).issues[0].detail).toBe('Channels returning to balance');
});

test('a failed recorder is a problem; disabled streams and idle on-demand recorders are not', () => {
    const app = dashboard({ streams: [push, { ...listener, enabled: false }], recorders: [hourly, onDemand] });
    const streams = { push: running({ stable: true }), pull: { state: 'disabled', listener_drops: 0 } };
    expect(pill(status(app, { streams, recorders: { rec: running(), show: stopped() } })))
        .toEqual(['ok', 'On air']);

    const s = status(app, { streams, recorders: { rec: failed({ error: 'write /rec/a.mp3: no space left on device' }) } });
    expect(s.issues).toEqual([
        { key: 'recorder:rec', severity: 'danger', title: 'Recorder failed: Archive', detail: 'No space left on device' },
    ]);
});

test('error causes keep codes, identifiers and joined errors readable', () => {
    const app = dashboard({ streams: [push, listener] });
    const detail = (error) => status(app, {
        streams: { push: failed({ error }), pull: running({ encoder_running: true }) },
    }).issues[0].detail;
    expect(detail('start encoder: lame_init_params failed: -1')).toBe('lame_init_params failed: -1');
    expect(detail('finalize a.mp3: disk full\nsync b.mp3: i/o error')).toBe('Disk full; i/o error');
});

test('without streams the pill says what the encoder does', () => {
    const app = dashboard({ recorders: [hourly] });
    expect(status(app, { recorders: { rec: running() } }).label).toBe('Recording');
    expect(status(dashboard()).label).toBe('Running');
});

test('before the configuration and the first status arrive, the pill does not guess', () => {
    const app = dashboard();
    app.configLoaded = false;
    expect(pill(app.stationStatus)).toEqual(['pending', 'Loading...']);
    app.configLoaded = true;
    expect(pill(app.stationStatus)).toEqual(['pending', 'Reconnecting...']);
    expect(pill(status(dashboard({ audioInput: '' })))).toEqual(['pending', 'No input']);
});

test('ending silence does not hide another banner', () => {
    const app = dashboard();
    status(app);
    app.showBanner('Failed to load configuration', 'danger', true);
    levels(app, { silence: true, silence_level: 'active', silence_duration_ms: 16_000 });
    levels(app, {});
    expect(app.banner).toMatchObject({ visible: true, message: 'Failed to load configuration', source: '' });
});

test('push streams decide whether the station is on air; a listener alone does not', () => {
    const app = dashboard({ streams: [push, listener] });
    const s = status(app, { streams: { push: failed({ error: 'x' }), pull: running({ encoder_running: true }) } });
    expect(pill(s)).toEqual(['danger', 'Off air']);

    const pullOnly = dashboard({ streams: [listener] });
    expect(pill(status(pullOnly, { streams: { pull: running({ encoder_running: true }) } }))).toEqual(['ok', 'On air']);
});

test('a recorder that writes with an error, or an hourly one that stopped, is degraded', () => {
    const app = dashboard({ streams: [push], recorders: [hourly, onDemand] });
    const streams = { push: running({ stable: true }) };
    let s = status(app, { streams, recorders: { rec: running({ error: 'rotate: sync /rec/a.mp3: input/output error' }) } });
    expect(pill(s)).toEqual(['warning', '1 problem']);
    expect(s.issues[0]).toMatchObject({ key: 'recorder:rec', title: 'Recording degraded: Archive', detail: 'input/output error' });

    expect(status(app, { streams, recorders: { rec: stopped() } }).issues).toEqual([]);
    app.stoppedSince['recorder:rec'] -= 11_000;
    s = status(app, { streams, recorders: { rec: stopped() } });
    expect(s.issues[0]).toMatchObject({ title: 'Recording degraded: Archive', detail: 'Not recording' });
    expect(s.label).toBe('1 problem');

    s = status(app, { streams, recorders: { rec: running(), show: stopped({ error: 'finalize b.mp3: disk full' }) } });
    expect(s.issues[0]).toMatchObject({ title: 'Recording degraded: Show', detail: 'Disk full' });
});

test('upload problems and low disks warn without taking the station off air', () => {
    const app = dashboard({ streams: [push], recorders: [hourly] });
    const base = { streams: { push: running({ stable: true }) }, recorders: { rec: running() } };
    expect(status(app, { ...base, uploads: { pending: 5, overdue: 0, failed: 0, lost: 0 } }).issues).toEqual([]);

    let s = status(app, { ...base, uploads: { pending: 5, overdue: 2, failed: 1, lost: 0 } });
    expect(pill(s)).toEqual(['warning', '1 problem']);
    expect(s.issues[0]).toMatchObject({ key: 'uploads', detail: '2 waiting more than 2 hours · 1 failed, kept on disk' });

    s = status(app, {
        ...base,
        recording_storage: [
            { path: '/rec', available_bytes: 1_400_000_000, total_bytes: 64e9, low: true, checked_at: '2026-12-07T21:00:00Z' },
            { path: '/mnt/usb', available_bytes: 0, total_bytes: 0, low: false, error: 'statfs /mnt/usb: no such file or directory', checked_at: '2026-12-07T21:00:00Z' },
        ],
    });
    expect(s.issues.map(i => [i.title, i.detail])).toEqual([
        ['Recording disk low: /rec', '1.4 GB free'],
        ['Recording disk unavailable: /mnt/usb', 'No such file or directory'],
    ]);
    expect(s.level).toBe('warning');

    expect(status(app, { ...base, recording_available: false }).issues[0].title).toBe('Recording unavailable');

    s = status(app, { encoder: { state: 'starting', input_ready: false }, uploads: { lost: 1 } });
    expect(pill(s)).toEqual(['warning', 'Starting...']);
    expect(s.issues.map(i => i.key)).toEqual(['uploads']);

    app.config.audio_input = '';
    s = status(app, { encoder: { state: 'stopped' }, uploads: { lost: 1 }, recording_storage: [{ path: '/rec', low: true }] });
    expect(pill(s)).toEqual(['warning', 'No input']);
    expect(s.issues.map(i => i.key)).toEqual(['uploads', 'storage:/rec']);
});

test('rising drop counters warn, also after a restart; an old total does not', () => {
    const app = dashboard({ streams: [push, listener], recorders: [hourly] });
    const at = (pushDrops, pullDrops, recDrops) => status(app, {
        streams: {
            push: running({ stable: true, audio_drops: pushDrops }),
            pull: running({ encoder_running: true, listener_drops: pullDrops }),
        },
        recorders: { rec: running({ audio_drops: recDrops }) },
    });
    expect(at(40, 7, 3).issues).toEqual([]);

    const s = at(52, 19, 8);
    expect(pill(s)).toEqual(['warning', '3 problems']);
    expect(s.issues.map(i => [i.title, i.detail])).toEqual([
        ['Gaps in stream: stream.example.com:9000 #studio', '12 audio chunks dropped in the last minute'],
        ['Clients missing audio: 0.0.0.0:9001', '12 chunks dropped for slow clients in the last minute'],
        ['Gaps in recording: Archive', '5 audio chunks dropped in the last minute'],
    ]);

    for (const samples of Object.values(app.dropSamples)) for (const sample of samples) sample.t -= 61_000;
    expect(at(52, 19, 8).issues).toEqual([]);

    // A restarted counter starts from zero: what it reports after the restart is
    // new, and the drops from before the restart stay in the window.
    expect(at(undefined, 19, 8).issues).toEqual([]);
    expect(at(12, 19, 8).issues.map(i => i.detail)).toEqual(['12 audio chunks dropped in the last minute']);
    expect(at(5, 19, 8).issues.map(i => i.detail)).toEqual(['17 audio chunks dropped in the last minute']);
});
