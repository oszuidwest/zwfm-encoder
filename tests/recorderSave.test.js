import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

// Saves an edit of a running recorder with an error and returns the status the dashboard shows right after.
// The request only succeeds while the form is saving (inert), and the form must be editable again after.
async function statusAfterSave(enabled) {
    const { app } = loadApp({
        document: { querySelector: () => ({ content: 'token' }) },
        fetch: async () => ({ ok: app.saving, json: async () => ({ id: 'rec', enabled }) }),
    });
    Object.assign(app, { loadConfig() {}, showDashboard() {}, showToast() {}, showRequestError(err) { throw err; } });
    app.recorders = [{ id: 'rec', name: 'Studio', enabled: true, recording_mode: 'hourly', storage_mode: 'local', local_path: '/rec' }];
    app.recorderStatuses = { rec: { state: 'running', error: 'not writable' } };
    app.showRecorderForm('rec');
    app.recorderForm.enabled = enabled;
    await app.submitRecorderForm();
    return app.saving || app.recorderStatuses.rec;
}

test('saving an enabled recorder keeps its state until the next status push', async () => {
    expect(await statusAfterSave(true)).toEqual({ state: 'running', error: 'not writable' });
});

test('disabling a recorder shows it as disabled right away', async () => {
    expect(await statusAfterSave(false)).toEqual({ state: 'disabled' });
});

test('the recorder form keeps retention 0 and sends a cleared field as the default', async () => {
    // A stored 0 (keep forever) is opened and saved as 0; Alpine makes a cleared number field null.
    for (const [stored, cleared, sent] of [[0, false, 0], [30, true, 90]]) {
        let body;
        const { app } = loadApp({
            document: { querySelector: () => ({ content: 'token' }) },
            fetch: async (_url, init) => { body = JSON.parse(init.body); return Response.json({ id: 'rec' }); },
        });
        Object.assign(app, { loadConfig() {}, showDashboard() {}, showToast() {}, showRequestError(err) { throw err; } });
        app.recorders = [{ id: 'rec', name: 'Studio', storage_mode: 'local', local_path: '/rec', retention_days: stored }];
        app.showRecorderForm('rec');
        if (cleared) app.recorderForm.retention_days = null;
        await app.submitRecorderForm();
        expect(body.retention_days).toBe(sent);
    }
});

test('a save that failed after it was written leaves the form for the reloaded list', async () => {
    // A form opened while the save was in flight stays open, as does a stream draft during an audio input save.
    // The stream form is saving (inert, deaf to Escape) only while its own request is in flight.
    for (const [committed, during, view] of [[true, null, 'dashboard'], [false, null, 'stream-form'], [true, 'reopen', 'stream-form'], [true, 'audio', 'stream-form']]) {
        let loads = 0;
        const { app } = loadApp({
            document: { querySelector: () => ({ content: 'token' }) },
            fetch: async () => Response.json({ error: 'failed' }, { status: 500, headers: committed ? { 'X-Config-Committed': 'true' } : {} }),
        });
        Object.assign(app, { loadConfig() { loads++; }, showToast() {} });
        app.showStreamForm();
        app.streamForm.host = 'srt.example';
        const save = during === 'audio' ? app.updateAudioInput() : app.submitStreamForm();
        expect(app.saving).toBe(during !== 'audio');
        if (app.saving) app.handleGlobalKeydown({ key: 'Escape', target: {}, preventDefault() {} });
        if (during === 'reopen') app.showStreamForm();
        await save;
        expect([app.view, loads, app.saving]).toEqual([view, committed ? 1 : 0, false]);
    }
});
