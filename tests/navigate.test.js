import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

test('the sidebar asks before it drops edits, and never reloads the open view', async () => {
    let prompts = 0;
    const { app } = loadApp({ confirm: () => ++prompts > 2 });
    let loads = 0;
    app.loadConfig = async () => { loads++; return true; };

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

    for (const dirty of ['settingsDirty', 'streamFormDirty', 'recorderFormDirty']) {
        app.view = 'settings';
        app[dirty] = true;
        app.navigate('dashboard');
        expect(app[dirty]).toBe(false);
    }
    expect(prompts).toBe(6);
});

test('the events view asks before it drops edits and reloads on a new event', () => {
    let answer = false;
    const { app } = loadApp({ confirm: () => answer, setTimeout() {}, clearTimeout() {} });
    let loads = 0;
    Object.assign(app, { loadConfig() {}, resetVuMeter() {}, loadEvents() { loads++; } });

    app.showStreamForm();
    app.streamFormDirty = true;
    app.navigate('events');
    expect(app.view).toBe('stream-form');
    answer = true;
    app.navigate('events');
    expect([app.view, app.streamFormDirty, loads]).toEqual(['events', false, 1]);

    app.handleStatus({ encoder: {}, event_seq: 1 });
    expect(loads).toBe(2);
    app.view = 'dashboard';
    app.handleStatus({ encoder: {}, event_seq: 2 });
    expect(loads).toBe(2);
});

test('settings that finish loading late leave a later choice alone', async () => {
    const { app } = loadApp();
    const loads = [];
    app.loadConfig = () => new Promise((resolve) => loads.push(resolve));

    const first = app.navigate('settings');
    app.navigate('dashboard');
    loads[0](true);
    await first;
    expect(app.view).toBe('dashboard');

    const second = app.navigate('settings');
    const third = app.navigate('settings');
    loads[1](true);
    await second;
    expect(app.view).toBe('dashboard');

    app.showStreamForm();
    loads[2](true);
    await third;
    expect(app.view).toBe('stream-form');
});

test('settings open only on a configuration loaded since the click', async () => {
    const answers = [];
    const { app } = loadApp({ fetch: () => new Promise((resolve, reject) => answers.push({ resolve, reject })) });

    const initial = app.loadConfig();
    answers[0].resolve(Response.json({}));
    await initial;
    const failing = app.navigate('settings');
    answers[1].reject(new TypeError('Failed to fetch'));
    await failing;
    expect(app.view).toBe('dashboard');

    const overtaken = app.navigate('settings');
    const refresh = app.loadConfig(); // A config_changed answered before the click's own load.
    answers[3].resolve(Response.json({}));
    await refresh;
    answers[2].resolve(Response.json({}));
    await overtaken;
    expect(app.view).toBe('settings');

    app.showDashboard();
    const opening = app.navigate('settings');
    app.loadConfig(); // A config_changed that is still waiting for its answer.
    answers[5].resolve(Response.json({}));
    await opening;
    expect(app.view).toBe('settings');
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

test('saving settings keeps what someone else saved since they were opened', async () => {
    const config = { audio_input: 'a', zabbix_host: 'old', zabbix_port: 10051 };
    const bodies = [];
    let online = true;
    const { app } = loadApp({
        console: { error() {} },
        document: { querySelector: () => ({ content: 'token' }) },
        fetch: async (_url, init) => {
            if (!init?.body) return Response.json(config, { status: online ? 200 : 500 });
            bodies.push(JSON.parse(init.body));
            return Response.json({ error: 'failed' }, { status: 500 });
        },
    });
    Object.assign(app, { showToast() {}, showBanner() {} });
    await app.navigate('settings');
    app.settingsForm.audioInput = 'b';
    app.settingsForm.zabbix.port = 10052;
    for (const host of ['new', 'newer']) { // A failed save can be tried again.
        config.zabbix_host = host;
        await app.saveSettings();
        expect(bodies.pop()).toMatchObject({ audio_input: 'b', zabbix_host: host, zabbix_port: 10052 });
    }
    online = false;
    await app.saveSettings();
    expect([bodies.length, app.saving, app.view]).toEqual([0, false, 'settings']);
});
