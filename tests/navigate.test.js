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

test('settings that finish loading late leave a later choice alone', async () => {
    const { app } = loadApp();
    const loads = [];
    app.loadConfig = () => new Promise((resolve) => loads.push(resolve));

    const first = app.navigate('settings');
    app.navigate('dashboard');
    loads[0]();
    await first;
    expect(app.view).toBe('dashboard');

    const second = app.navigate('settings');
    const third = app.navigate('settings');
    loads[1]();
    await second;
    expect(app.view).toBe('dashboard');

    app.showStreamForm();
    loads[2]();
    await third;
    expect(app.view).toBe('stream-form');
});

test.each(['Stream', 'Recorder'])('a finished deletion closes only the form of the deleted item: %s', async (kind) => {
    const { app } = loadApp({
        document: { querySelector: () => ({ content: 'token' }) },
        confirm: () => true,
        fetch: async () => ({ ok: true, json: async () => null }),
    });
    Object.assign(app, { loadConfig() {}, showToast() {} });
    app.config.streams = app.config.recorders = [{ id: 'a' }, { id: 'b' }];

    for (const open of ['Stream', 'Recorder']) {
        app[`show${kind}Form`]('a');
        const deleting = app[`delete${kind}`]('a');
        app[`show${open}Form`]('b');
        await deleting;
        const type = open.toLowerCase();
        expect(app.view).toBe(`${type}-form`);
        expect(app[`${type}Form`].id).toBe('b');
    }

    app[`show${kind}Form`]('b');
    await app[`delete${kind}`]('b');
    expect(app.view).toBe('dashboard');
});
