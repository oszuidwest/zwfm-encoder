import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

// Saves an edit of a recorder shown as `state` and returns the state the dashboard shows right after.
async function stateAfterSave(state, enabled) {
    const { app } = loadApp({
        document: { querySelector: () => ({ content: 'token' }) },
        fetch: async () => ({ ok: true, json: async () => ({ id: 'rec', enabled }) }),
    });
    Object.assign(app, { loadConfig() {}, showDashboard() {}, showToast() {}, showRequestError(err) { throw err; } });
    app.recorders = [{ id: 'rec', name: 'Studio', enabled: true, recording_mode: 'hourly', storage_mode: 'local', local_path: '/rec' }];
    app.recorderStatuses = { rec: { state } };
    app.showRecorderForm('rec');
    app.recorderForm.enabled = enabled;
    await app.submitRecorderForm();
    return app.recorderStatuses.rec.state;
}

test('saving an enabled recorder keeps its state until the next status push', async () => {
    expect(await stateAfterSave('running', true)).toBe('running');
});

test('disabling a recorder shows it as disabled right away', async () => {
    expect(await stateAfterSave('running', false)).toBe('disabled');
});

test('a save that failed after it was written leaves the form for the reloaded list', async () => {
    // A form opened while the save was in flight stays open, as does a stream draft during an audio input save.
    for (const [committed, during, view] of [[true, null, 'dashboard'], [false, null, 'stream-form'], [true, 'reopen', 'stream-form'], [true, 'audio', 'stream-form']]) {
        let loads = 0;
        const { app } = loadApp({
            document: { querySelector: () => ({ content: 'token' }) },
            fetch: async () => {
                if (during === 'reopen') app.showStreamForm();
                return { ok: false, status: 500, headers: new Headers(committed ? { 'X-Config-Committed': 'true' } : {}), json: async () => ({ error: 'failed' }) };
            },
        });
        Object.assign(app, { loadConfig() { loads++; }, showToast() {} });
        app.showStreamForm();
        Object.assign(app.streamForm, { host: 'srt.example', port: 9000 });
        await (during === 'audio' ? app.updateAudioInput() : app.submitStreamForm());
        expect([app.view, loads]).toEqual([view, committed ? 1 : 0]);
    }
});
