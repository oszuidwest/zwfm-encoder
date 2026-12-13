import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

test('the stream card shows the error of a failed stream or a listener restarting its encoder', () => {
    const { app } = loadApp();
    const stream = { id: 'pull', mode: 'listener', created_at: 1 };
    const error = 'encoder exited';
    for (const [status, shown] of [
        [{ state: 'error', error }, true],
        [{ state: 'running', error }, true],
        [{ state: 'disabled', error }, false],
        [{ state: 'running', encoder_running: true }, false],
    ]) {
        app.streamStatuses = { pull: status };
        expect(Boolean(app.getStreamDisplayData(stream).showError)).toBe(shown);
    }
});
