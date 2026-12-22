import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

test('the sidebar asks before it drops edits, and never reloads the open view', () => {
    const answers = [];
    const { app } = loadApp({
        localStorage: { getItem: () => null, setItem() {} },
        confirm: () => answers.shift(),
    });
    const shown = [];
    app.showDashboard = () => { shown.push('dashboard'); app.streamFormDirty = false; };
    app.showSettings = () => shown.push('settings');

    app.view = 'stream-form';
    app.streamFormDirty = true;
    answers.push(false);
    app.navigate('settings');
    expect(shown).toEqual([]);

    answers.push(true);
    app.navigate('settings');
    expect(shown).toEqual(['dashboard', 'settings']);

    app.view = 'settings';
    app.settingsDirty = true;
    app.navigate('settings'); // No answer left: asking would count as a no.
    expect(shown).toHaveLength(2);
    expect(answers).toHaveLength(0);
});
