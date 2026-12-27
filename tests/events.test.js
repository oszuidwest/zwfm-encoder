import { expect, test } from 'bun:test';

import { loadApp } from './appHarness.js';

test('the events page shows the 500 newest events and keeps opened rows when it refreshes', async () => {
    const page = (events, more) => () => Response.json({ has_more: more, groups: { attention: [{ key: 'a', events }] } });
    const urls = [];
    let answer = page([{ type: 'stream_error' }, { type: 'stream_retry' }], true);
    const { app } = loadApp({
        console: { error() {} },
        setTimeout() {},
        clearTimeout() {},
        fetch: async (url) => {
            urls.push(url);
            return answer();
        },
    });
    app.loadConfig = () => {};
    const settled = () => new Promise((resolve) => setTimeout(resolve));
    const newEvent = async () => {
        app.handleStatus({ encoder: {}, event_seq: app.eventSeq + 1 });
        await settled();
    };

    app.navigate('events');
    await settled();
    expect(app.eventsLimitMessage).toBe('Showing the 500 most recent events');
    app.toggleEventRow('a');

    answer = page([{ type: 'stream_error' }, { type: 'stream_retry' }, { type: 'stream_error' }], false);
    await newEvent();
    expect(app.eventsLimitMessage).toBe('');
    expect(app.visibleEventTrail(app.eventHistoryGroups.attention[0])).toHaveLength(3);

    answer = () => Response.json({ error: 'refused' }, { status: 500 });
    await newEvent();
    expect(app.eventsError).toContain('refused');
    expect(app.visibleEventTrail(app.eventHistoryGroups.attention[0])).toHaveLength(3);

    answer = page([{ type: 'stream_retry' }], true);
    const retry = newEvent();
    expect(app.eventsError).toBe('');
    await retry;
    const item = app.eventHistoryGroups.attention[0];
    expect(app.visibleEventTrail(item)).toHaveLength(1);
    expect(app.eventItemHasTrail(item)).toBe(true);

    // Leaving and coming back during a request does not start a second one.
    const refresh = newEvent();
    app.navigate('dashboard');
    app.navigate('events');
    const status = { encoder: {}, event_seq: app.eventSeq + 1 };
    app.handleStatus(status);
    await refresh;
    expect(app.isEventRowOpen('a')).toBe(false);
    expect(urls).toEqual(Array(5).fill('/api/events?limit=500'));

    app.handleStatus(status);
    await settled();
    expect(urls).toHaveLength(6);

    // Reopening clears the list, so a failed load is retried without a new event.
    answer = () => Response.json({ error: 'refused' }, { status: 500 });
    app.navigate('dashboard');
    app.navigate('events');
    await settled();
    expect(app.eventsError).toContain('refused');
    expect(app.eventHistoryGroups.attention).toHaveLength(0);

    answer = page([{ type: 'stream_retry' }], false);
    app.handleStatus(status);
    await settled();
    expect(app.eventHistoryGroups.attention).toHaveLength(1);
    app.handleStatus(status);
    expect(urls).toHaveLength(8);
});

test('similar recorder names get distinct trail ids without spaces', () => {
    const { app } = loadApp();
    const ids = ['Studio A', 'Studio-A'].map((key) => app.eventTrailId({ key }));
    expect(ids[0]).not.toBe(ids[1]);
    expect(ids.join('')).not.toMatch(/\s/);
});
