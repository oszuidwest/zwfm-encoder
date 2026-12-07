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
