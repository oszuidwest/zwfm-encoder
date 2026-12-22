import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

test('the sidebar asks before it drops edits, and never reloads the open view', async () => {
    const answers = [false, false, true];
    let prompts = 0;
    const { app } = loadApp({ confirm: () => answers[prompts++] });
    let loads = 0;
    app.loadConfig = async () => { loads++; };

    app.showStreamForm();
    app.streamFormDirty = true;
    await app.navigate('settings');
    await app.signOut();
    expect(app.view).toBe('stream-form');
    expect(prompts).toBe(2);

    const opening = app.navigate('settings');
    expect(app.view).toBe('dashboard'); // The discarded form closes at once.
    await opening;
    expect(app.view).toBe('settings');
    expect(app.streamFormDirty).toBe(false);

    app.settingsDirty = true;
    await app.navigate('settings');
    expect(prompts).toBe(3);
    expect(app.settingsDirty).toBe(true);
    expect(loads).toBe(1);
});

test('settings that finish loading late leave a newly opened form alone', async () => {
    const { app } = loadApp();
    app.loadConfig = async () => {};

    const opening = app.navigate('settings');
    app.showStreamForm();
    await opening;
    expect(app.view).toBe('stream-form');
});

test('a finished deletion closes only the form of the deleted stream', async () => {
    const { app } = loadApp({
        document: { querySelector: () => ({ content: 'token' }) },
        confirm: () => true,
        fetch: async () => ({ ok: true, json: async () => null }),
    });
    Object.assign(app, { loadConfig() {}, showToast() {} });
    app.config.streams = [{ id: 'a' }, { id: 'b' }];

    app.showStreamForm('a');
    const deleting = app.deleteStream('a');
    app.showStreamForm('b');
    await deleting;
    expect(app.view).toBe('stream-form');

    await app.deleteStream('b');
    expect(app.view).toBe('dashboard');
});
