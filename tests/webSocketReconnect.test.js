import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

const away = async () => { throw new TypeError('Failed to fetch'); };
const status = code => async () => ({ status: code });

// Connects, and lets the test drop the socket and answer the session check that follows.
function dashboard() {
    const page = { sockets: [], visited: [], timers: [], checks: [] };
    page.app = loadApp({
        location: { protocol: 'https:', host: 'encoder.example' },
        window: {
            location: { assign: path => page.visited.push(path) },
            liveWaveform: { create: () => ({}), draw() {} },
        },
        WebSocket: class { constructor() { page.sockets.push(this); } close() { this.closed = true; } },
        AbortSignal: { timeout: ms => `${ms} ms` },
        setTimeout: (callback, ms) => page.timers[page.timers.push({ callback, ms }) - 1],
        clearTimeout: (timer) => { page.timers = page.timers.filter(other => other !== timer); },
        fetch: async (url, options) => {
            page.checks.push({ url, ...options });
            return page.respond();
        },
    }).app;
    page.app.$refs = { vu: { querySelectorAll: () => [] } };
    page.app.encoder.state = 'running';
    page.app.connectWebSocket();
    // Runs the next timer. Its promise rejects when the code under test lets an error escape.
    page.tick = async (ms = 1000) => {
        expect(page.timers.map(timer => timer.ms)).toEqual([ms]);
        await page.timers.shift().callback();
    };
    page.drop = (respond) => {
        page.respond = respond;
        page.sockets.at(-1).onclose();
        return page.tick();
    };
    return page;
}

test('a tab without a session goes to the login page once and stops reconnecting', async () => {
    const page = dashboard();
    await page.drop(status(401));
    expect(page.visited).toEqual(['/login']);
    expect(page.sockets).toHaveLength(1);
    expect(page.timers).toEqual([]);
});

test('a tab reconnects when the server is away, failing or only dropped the socket', async () => {
    for (const respond of [away, status(502), status(200)]) {
        const page = dashboard();
        await page.drop(respond);
        await page.drop(respond);
        expect(page.visited).toEqual([]);
        expect(page.sockets).toHaveLength(3);
        expect(page.app.encoder.state).toBe('connecting');
    }
});

test('the session check is one small request with a time limit', async () => {
    const page = dashboard();
    await page.drop(away);
    expect(page.checks).toEqual([{ url: '/api/streams', method: 'HEAD', signal: '5000 ms' }]);
});

test('the first configuration load has a time limit, and the socket opens after a failed one', async () => {
    const page = dashboard();
    page.respond = away;
    page.app.$watch = () => {};
    const start = page.app.init();
    expect(page.sockets).toHaveLength(1); // From dashboard(). Before the load, the page would say that there are no streams.
    await start;
    expect(page.checks).toEqual([{ url: '/api/config', method: 'GET', signal: '15000 ms' }]);
    expect(page.sockets).toHaveLength(2);
});

test('a slow session check holds back the next one', async () => {
    const page = dashboard();
    const { promise, resolve } = Promise.withResolvers();
    const tick = page.drop(() => promise);
    await Bun.sleep(0);
    expect(page.timers).toEqual([]);
    expect(page.checks).toHaveLength(1);
    expect(page.sockets).toHaveLength(1);
    resolve({ status: 200 });
    await tick;
    expect(page.sockets).toHaveLength(2);
});

// The server queues config_changed on every connection.
test('config_changed reloads the configuration, unless a form holds edits', async () => {
    for (const [view, streams, close] of [['dashboard', [{ id: 'added' }]], ['settings', []], ['settings', [{ id: 'added' }], true]]) {
        const page = dashboard();
        page.respond = async () => ({ status: 200, ok: true, json: async () => ({ streams: [{ id: 'added' }] }) });
        page.app.view = view;
        page.sockets[0].onmessage({ data: '{"type":"config_changed"}' });
        if (close) page.app.showDashboard();
        await Bun.sleep(0);
        expect(page.app.streams).toEqual(streams);
    }
});

test('an older configuration answer cannot replace a newer one', async () => {
    const page = dashboard();
    const answers = [];
    page.respond = () => new Promise((resolve) => answers.push(resolve));
    const config = (id) => ({ status: 200, ok: true, json: async () => ({ streams: [{ id }] }) });
    const older = page.app.loadConfig();
    const newer = page.app.loadConfig();
    answers[1](config('newer'));
    await newer;
    answers[0](config('older'));
    await older;
    expect(page.app.streams).toEqual([{ id: 'newer' }]);
});

test('a socket without a message for 10 s, also a new one, is left for the next, and its late close does nothing', async () => {
    const page = dashboard();
    page.respond = away;
    page.sockets[0].onmessage({ data: JSON.stringify({ type: 'status', encoder: { state: 'running' }, ready: { level: 'ok', label: 'On air' } }) });
    const [first] = page.timers;
    page.sockets[0].onmessage({ data: '{}' }); // Any message counts, not only a status.
    expect([page.timers[0] === first, page.app.ready.label]).toEqual([false, 'On air']);
    await page.tick(10000);
    expect([page.app.encoder.state, page.app.ready, page.sockets[0].closed]).toEqual(['connecting', null, true]);
    await page.tick();
    page.sockets[0].onclose?.();
    await page.tick(10000); // The new socket got no message at all.
    expect([page.sockets.length, page.timers.map(timer => timer.ms)]).toEqual([2, [1000]]);
});

test.each([['error', 'exited', true], ['running', 'exited', true], ['disabled', 'exited', false], ['running', '', false]])('a %s stream card with error "%s" shows it: %p', (state, error, shown) => {
    const { app } = dashboard();
    app.streamStatuses = { pull: { state, error } };
    expect(Boolean(app.getStreamDisplayData({ id: 'pull', mode: 'listener', created_at: 1 }).showError)).toBe(shown);
});

test.each([['running', 'not writable', true], ['stopped', 'not finalized', true], ['starting', 'not writable', false], ['error', 'not writable', false], ['running', '', false]])('a %s recorder card with error "%s" shows it below the state: %p', (state, error, shown) => {
    const { app } = dashboard();
    app.recorderStatuses = { rec: { state, error } };
    expect(Boolean(app.getRecorderDisplayData({ id: 'rec', created_at: 1 }).showError)).toBe(shown);
});

test('a configuration load that succeeds after a failed one hides only that failure banner', async () => {
    const page = dashboard();
    page.respond = away;
    await page.app.loadConfig();
    page.respond = async () => ({ status: 200, ok: true, json: async () => ({}) });
    await page.app.loadConfig();
    expect(page.app.banner.visible).toBe(false);
    page.app.showBanner('Critical silence: 1m', 'danger', true);
    await page.app.loadConfig();
    expect(page.app.banner.visible).toBe(true);
});

test('only the latest configuration load shows or hides the failure banner', async () => {
    const page = dashboard();
    const answers = [];
    page.respond = () => new Promise((resolve) => answers.push(resolve));
    const ok = { status: 200, ok: true, json: async () => ({}) };
    const failed = { status: 502, ok: false, json: async () => ({}) };
    // Each pair answers the newer load first.
    for (const [older, newer, shown] of [[failed, ok, false], [ok, failed, true]]) {
        const loads = [page.app.loadConfig(), page.app.loadConfig()];
        answers.at(-1)(newer);
        await loads[1];
        answers.at(-2)(older);
        await loads[0];
        expect(page.app.banner.visible).toBe(shown);
    }
});
