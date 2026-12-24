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

test('settings are only saved over the settings they were opened with', async () => {
    const config = { audio_input: 'a', zabbix_host: 'old' };
    const bodies = [];
    const toasts = [];
    let answer = () => Response.json(config);
    const { app } = loadApp({
        console: { error() {} },
        fetch: async (_url, init) => {
            if (!init?.body) return answer();
            bodies.push(JSON.parse(init.body));
            return Response.json({ error: 'refused' }, { status: 500 });
        },
    });
    Object.assign(app, { showToast(text) { toasts.push(text); }, showBanner() {} });
    await app.navigate('settings');
    app.settingsForm.audioInput = 'b';
    for (const _ of [1, 2]) { // A failed save can be tried again.
        await app.saveSettings();
        expect(bodies.pop()).toMatchObject({ audio_input: 'b', zabbix_host: 'old' });
        expect(toasts.pop()).toContain('refused');
    }
    for (answer of [
        () => Response.json({}, { status: 500 }),
        () => new Response('{"audio_in'),
        () => Response.json({ ...config, zabbix_host: 'new' }),
        () => Response.json({ ...config, webhook_has_url: true }),
        () => Response.json({ ...config, graph_has_secret: true }),
    ]) {
        await app.saveSettings();
        await app.saveSettings(); // A second try does not get past a refusal.
        expect([bodies.length, app.saving, app.view, app.settingsForm.audioInput]).toEqual([0, false, 'settings', 'b']);
    }
    expect(toasts).toEqual(Array(6).fill(expect.stringContaining('Press Cancel')));
});

test.each(['Stream', 'Recorder'])('an edit is only saved over the version it was opened with: %s', async (kind) => {
    const type = kind.toLowerCase();
    const item = { id: 'a', enabled: true, codec: 'mp3', name: 'Studio', host: 'old', port: 9999, local_path: '/old' };
    let list = [{ id: 'b' }, item];
    const sent = [];
    const toasts = [];
    const { app } = loadApp({
        console: { error() {} },
        fetch: async (url, init) => {
            if (!init?.body) return Response.json(list && { [`${type}s`]: list });
            sent.push({ url, method: init.method, ...JSON.parse(init.body) });
            return Response.json({ error: 'refused' }, { status: 500 });
        },
    });
    Object.assign(app, { showToast(text) { toasts.push(text); } });
    await app.loadConfig();
    app[`show${kind}Form`]('a');
    app[`${type}Form`].enabled = false;
    app[`mark${kind}FormDirty`]();
    // Another item changed, this one changed, it was deleted, and an answer that was cut off.
    for (list of [[{ id: 'b', enabled: false }, item], [{ id: 'b' }, { ...item, codec: 'opus' }], [{ id: 'b' }], null]) {
        await app[`submit${kind}Form`]();
        await app[`submit${kind}Form`](); // A second try does not get past a refusal.
    }
    expect(sent).toMatchObject(Array(2).fill({ url: `/api/${type}s/a`, method: 'PUT', enabled: false }));
    expect([app.saving, app.view, app[`${type}Form`].enabled]).toEqual([false, `${type}-form`, false]);
    expect(toasts).toEqual([...Array(2).fill('refused'), ...Array(4).fill('Press Cancel')].map((text) => expect.stringContaining(text)));
});
