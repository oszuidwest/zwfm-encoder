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

    app.navigate('dashboard');
    app.navigate('events');
    await settled();
    expect(app.isEventRowOpen('a')).toBe(false);
    expect(urls).toEqual(Array(4).fill('/api/events?limit=500'));
});

test('leaving the events page and coming back does not request the events twice', async () => {
    const answers = [];
    const { app } = loadApp({
        console: { error() {} },
        setTimeout() {},
        clearTimeout() {},
        fetch: () => new Promise((resolve) => answers.push(resolve)),
    });
    app.loadConfig = () => {};

    app.navigate('events');
    app.navigate('dashboard');
    app.navigate('events');
    app.handleStatus({ encoder: {}, event_seq: 1 });
    expect(answers).toHaveLength(1);

    answers[0](Response.json({ error: 'refused' }, { status: 500 }));
    await new Promise((resolve) => setTimeout(resolve));
    expect(app.eventsError).toContain('refused');

    app.handleStatus({ encoder: {}, event_seq: 1 });
    expect(app.eventsError).toBe('');
    expect(answers).toHaveLength(2);
});
