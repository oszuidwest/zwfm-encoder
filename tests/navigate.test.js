import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

test('the sidebar asks before it drops edits, and never reloads the open view', async () => {
    const answers = [false, false, true];
    const { app } = loadApp({ confirm: () => answers.shift() });
    let loads = 0;
    app.loadConfig = async () => { loads++; };

    app.showStreamForm();
    app.streamFormDirty = true;
    await app.navigate('settings');
    await app.signOut(); // Without the question this would reach for fetch and fail.
    expect(app.view).toBe('stream-form');
    expect(answers).toEqual([true]);

    const opening = app.navigate('settings');
    expect(app.view).toBe('dashboard'); // The discarded form closes at once.
    await opening;
    expect(app.view).toBe('settings');
    expect(app.streamFormDirty).toBe(false);

    app.settingsDirty = true;
    await app.navigate('settings'); // No answer left: asking would count as a no.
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
    let closed = 0;
    Object.assign(app, { showDashboard() { closed++; }, showToast() {} });
    app.config.streams = [{ id: 'a' }];
    app.view = 'stream-form';

    app.streamForm.id = 'b';
    await app.deleteStream('a');
    expect(closed).toBe(0);

    app.streamForm.id = 'a';
    await app.deleteStream('a');
    expect(closed).toBe(1);
});
