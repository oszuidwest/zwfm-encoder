import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

test('the status bar names each problem once, next to the label', () => {
    const { app } = loadApp({ localStorage: { getItem: () => null, setItem() {} } });
    const streams = { severity: 'critical', message: '1 of 2 streams down' };
    const imbalance = { severity: 'warning', message: 'Channel imbalance' };

    expect(app.statusDetails()).toBe('');
    app.ready = { label: 'Off air', components: [{ severity: 'ok', message: '' }, streams, imbalance] };
    expect(app.statusDetails()).toBe('1 of 2 streams down, Channel imbalance');
    app.ready = { label: 'Channel imbalance', components: [imbalance] };
    expect(app.statusDetails()).toBe('');
});
