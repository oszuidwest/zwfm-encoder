import { expect, test } from 'bun:test';

import '../web/eventHelpers.js';
import { loadApp } from './appHarness.js';

function openEventsPage(answer) {
    const urls = [];
    const { app } = loadApp({
        console: { error() {} },
        setTimeout() {},
        clearTimeout() {},
        window: { eventUIHelpers: globalThis.eventUIHelpers },
        fetch: async (url) => {
            urls.push(url);
            return answer();
        },
    });
    app.loadConfig = () => {};
    return { app, urls };
}

const settled = () => new Promise((resolve) => setTimeout(resolve));

test('the events page asks for the 500 newest events, when it opens and on a new event', async () => {
    const { app, urls } = openEventsPage(() => Response.json({ has_more: true }));

    app.navigate('events');
    await settled();
    app.handleStatus({ encoder: {}, event_seq: 1 });
    await settled();

    expect(urls).toEqual(Array(2).fill('/api/events?limit=500&offset=0'));
});

test('the events page says that there are older events only when there are', async () => {
    let more = true;
    const { app } = openEventsPage(() => Response.json({ has_more: more }));

    await app.loadEvents();
    expect(app.eventsLimitReached).toBe(true);
    expect(app.eventWindowLimitMessage()).toBe('Showing the 500 most recent events');

    more = false;
    await app.loadEvents(false);
    expect(app.eventsLimitReached).toBe(false);
});

test('a refresh keeps the opened rows and the list, also when it fails', async () => {
    const incident = { key: 'incident:ongoing:stream:a:1', events: [{ type: 'stream_error' }, { type: 'stream_retry' }] };
    let answer = () => Response.json({ groups: { attention: [incident] } });
    const { app } = openEventsPage(() => answer());
    await app.loadEvents();
    app.toggleEventRow(incident.key);

    for (answer of [
        () => Response.json({ groups: { attention: [{ ...incident, events: [{ type: 'stream_error' }, ...incident.events] }] } }),
        () => Response.json({ error: 'refused' }, { status: 500 }),
    ]) {
        await app.loadEvents(false);
        expect(app.visibleEventTrail(app.eventHistoryGroups.attention[0])).toHaveLength(3);
    }
    expect(app.eventsError).toContain('refused');

    app.navigate('events');
    expect(app.isEventRowOpen(incident.key)).toBe(false);
});
