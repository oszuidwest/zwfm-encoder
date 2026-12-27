import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

// appState runs app.js and returns the Alpine data of the dashboard, the
// sockets it opens, and the waveforms it creates and draws.
function appState(stored) {
    const storage = new Map(stored ? [['vuMode', stored]] : []);
    const sockets = [];
    const waves = [];
    const drawn = [];
    const { app } = loadApp({
        location: { protocol: 'https:', host: 'encoder.example' },
        WebSocket: class {
            constructor() {
                sockets.push(this);
            }
            close() {}
        },
        setTimeout: (fn, ms) => ms === 1000 && fn(), // Only the reconnect delay.
        clearTimeout() {},
        fetch: async () => ({ status: 200 }), // The session check before a reconnect.
        window: {
            liveWaveform: {
                create: () => waves[waves.push({ id: waves.length }) - 1],
                merge() {},
                draw: (wave, _canvas, channel) => drawn.push([wave, channel]),
            },
        },
        localStorage: {
            getItem: (key) => storage.get(key) ?? null,
            setItem: (key, value) => storage.set(key, value),
        },
    });
    return { state: app, storage, sockets, waves, drawn };
}

test('the mode button cycles peak, RMS and the waveform, and remembers the mode', () => {
    const { state, storage } = appState();
    const seen = [state.vuModeLabels[state.vuMode]];
    for (let i = 0; i < 3; i++) {
        state.toggleVuMode();
        seen.push(state.vuModeLabels[state.vuMode]);
    }
    expect(seen).toEqual(['Peak', 'RMS', 'Wave', 'Peak']);
    expect(storage.get('vuMode')).toBe('peak');

    state.toggleVuMode();
    state.toggleVuMode();
    expect(appState(storage.get('vuMode')).state.vuMode).toBe('wave');
});

test('a closed socket clears the waveform, because the server numbers its points again', async () => {
    const { state, sockets, waves, drawn } = appState();
    state.$refs = { vu: { querySelectorAll: () => [{}, {}] } };
    const levels = { data: JSON.stringify({ type: 'levels', levels: {}, end: 0, points: '' }) };

    state.connectWebSocket();
    sockets[0].onmessage(levels);
    sockets[0].onmessage(levels);
    expect(waves).toHaveLength(1);

    sockets[0].onclose();
    await Bun.sleep(0); // The reconnect waits for the session check.
    // Both tracks get the empty waveform, so the old trace is gone.
    expect(drawn.slice(-2)).toEqual([[waves[1], 0], [waves[1], 1]]);
    sockets[1].onmessage(levels);
    expect(waves).toHaveLength(2);
});
