import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

test('the status bar links each problem once to the block it is about', () => {
    const { app } = loadApp();
    const imbalance = { name: 'channel_imbalance', severity: 'warning', message: 'Channel imbalance' };
    const targets = () => app.statusIssues().map(issue => `${issue.message}: ${issue.target}`);

    expect(targets()).toEqual([]);
    app.ready = { label: 'Off air', components: [
        { name: 'process', severity: 'ok', message: '' },
        imbalance,
        { name: 'streams', severity: 'critical', message: 'All streams down' },
        { name: 'recording_storage', severity: 'warning', message: 'Storage low' },
        { name: 'uploads', severity: 'warning', message: 'Uploads overdue' },
    ] };
    expect(targets()).toEqual(['Channel imbalance: audio-source', 'All streams down: streams', 'Storage low: recorders', 'Uploads overdue: events']);
    app.ready.label = 'Channel imbalance';
    expect(app.statusIssues().map(issue => issue.isLabel)).toEqual([true, false, false, false]);
});
