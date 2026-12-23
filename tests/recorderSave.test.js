import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

// Saves an edit of a running recorder with an error and returns the status the dashboard shows right after, and the request body.
// The request only succeeds while the form is saving (inert), and the form must be editable again after.
async function saveRecorder(edit, stored = {}) {
    let body;
    const { app } = loadApp({
        document: { querySelector: () => ({ content: 'token' }) },
        fetch: async (_url, init) => { body = JSON.parse(init.body); return { ok: app.saving, json: async () => ({ id: 'rec', enabled: body.enabled }) }; },
    });
    Object.assign(app, { loadConfig: () => true, showDashboard() {}, showToast() {}, showRequestError(err) { throw err; } });
    app.config.recorders = [{ id: 'rec', name: 'Studio', enabled: true, recording_mode: 'hourly', storage_mode: 'local', local_path: '/rec', ...stored }];
    app.recorderStatuses = { rec: { state: 'running', error: 'not writable' } };
    app.showRecorderForm('rec');
    Object.assign(app.recorderForm, edit);
    await app.submitRecorderForm();
    return { status: app.saving || app.recorderStatuses.rec, body };
}

test('saving an enabled recorder keeps its state until the next status push', async () => {
    expect((await saveRecorder({ enabled: true })).status).toEqual({ state: 'running', error: 'not writable' });
});

test('disabling a recorder shows it as disabled right away', async () => {
    expect((await saveRecorder({ enabled: false })).status).toEqual({ state: 'disabled' });
});

test('the recorder form keeps retention 0 and sends a cleared field as the default', async () => {
    // A stored 0 (keep forever) is opened and saved as 0; Alpine makes a cleared number field null.
    expect((await saveRecorder({}, { retention_days: 0 })).body.retention_days).toBe(0);
    expect((await saveRecorder({ retention_days: null }, { retention_days: 30 })).body.retention_days).toBe(90);
});

test('a save that failed after it was written leaves the form for the reloaded list', async () => {
    // A form opened while the save was in flight stays open. The form is saving (inert, deaf to Escape) while its request is in flight.
    for (const [committed, reopen, view] of [[true, false, 'dashboard'], [false, false, 'stream-form'], [true, true, 'stream-form']]) {
        let loads = 0;
        const { app } = loadApp({
            document: { querySelector: () => ({ content: 'token' }) },
            fetch: async () => Response.json({ error: 'failed' }, { status: 500, headers: committed ? { 'X-Config-Committed': 'true' } : {} }),
        });
        Object.assign(app, { loadConfig() { loads++; }, showToast() {} });
        app.showStreamForm();
        app.streamForm.host = 'srt.example';
        const save = app.submitStreamForm();
        expect(app.saving).toBe(true);
        app.handleGlobalKeydown({ key: 'Escape', target: {}, preventDefault() {} });
        if (reopen) app.showStreamForm();
        await save;
        expect([app.view, loads, app.saving]).toEqual([view, committed ? 1 : 0, false]);
    }
});

test('switching the stream mode and back keeps what was filled in', () => {
    const { app } = loadApp();
    const push = { mode: 'caller', host: 'srt.example', port: 9999, stream_id: 'studio', codec: 'mp3', bitrate: 320 };
    app.config.streams = [{ id: 'a', ...push }];
    app.showStreamForm('a');
    app.setStreamMode('listener');
    expect(app.streamForm).toMatchObject({ mode: 'listener', host: '', stream_id: '', codec: 'opus', bitrate: 0 });
    app.streamForm.port = 9001;
    app.setStreamMode('caller');
    expect(app.streamForm).toMatchObject(push);
    app.setStreamMode('listener');
    expect(app.streamForm.port).toBe(9001);

    // A bind address is no server to push to.
    app.config.streams = [{ id: 'b', mode: 'listener', host: '0.0.0.0', port: 9000 }];
    app.showStreamForm('b');
    app.setStreamMode('caller');
    expect(app.streamForm.host).toBe('');
});

test('the bitrate list shows a saved bitrate that is no preset', () => {
    const { app } = loadApp();
    expect([...app.bitrateOptions({ codec: 'opus', bitrate: 160 })]).toEqual([64, 96, 128, 160, 192, 256]);
    expect([...app.bitrateOptions({ codec: 'opus', bitrate: 0 })]).toEqual([64, 96, 128, 192, 256]);
});
