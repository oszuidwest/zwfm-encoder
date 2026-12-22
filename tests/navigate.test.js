import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

test('the sidebar asks before it drops edits, and never reloads the open view', async () => {
    const answers = [];
    const { app } = loadApp({ confirm: () => answers.shift() });
    const shown = [];
    app.showDashboard = () => { shown.push('dashboard'); app.streamFormDirty = false; };
    app.showSettings = () => shown.push('settings');

    app.view = 'stream-form';
    app.streamFormDirty = true;
    answers.push(false, false);
    app.navigate('settings');
    await app.signOut(); // Without the question this would reach for fetch and fail.
    expect(shown).toEqual([]);
    expect(answers).toHaveLength(0);

    answers.push(true);
    app.navigate('settings');
    expect(shown).toEqual(['dashboard', 'settings']);

    app.view = 'settings';
    app.settingsDirty = true;
    app.navigate('settings'); // No answer left: asking would count as a no.
    expect(shown).toHaveLength(2);
    expect(answers).toHaveLength(0);
});

test('settings opened from the dashboard load the configuration once', () => {
    const { app } = loadApp();
    const shown = [];
    app.showDashboard = () => shown.push('dashboard');
    app.showSettings = () => shown.push('settings');

    app.navigate('settings');
    expect(shown).toEqual(['settings']);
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
