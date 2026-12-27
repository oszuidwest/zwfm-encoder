import { readFileSync } from 'node:fs';
import { runInNewContext } from 'node:vm';

const source = readFileSync(new URL('../web/app.js', import.meta.url), 'utf8');

// loadApp runs app.js with the stubs loading and saving need, plus `context` (its window and document are
// merged one level deep), and returns requestJSON and the dashboard's Alpine data. Alpine comes
// after the script, as on the page, where it is deferred and fires alpine:init once it loads.
export function loadApp({ window, document, ...context } = {}) {
    let init;
    let factory;
    const page = {
        URL,
        AbortSignal,
        getComputedStyle: () => ({ getPropertyValue: () => '' }),
        ...context,
        window: { location: { href: 'https://encoder.example/', origin: 'https://encoder.example' }, ...window },
        document: {
            documentElement: {},
            querySelector: () => ({ content: 'token' }), // The CSRF token
            addEventListener: (type, listener) => { if (type === 'alpine:init') init = listener; },
            ...document
        },
    };
    const requestJSON = runInNewContext(`${source}\nrequestJSON;`, page);
    page.Alpine = { data: (_name, create) => { factory = create; } };
    init();
    return { requestJSON, app: factory() };
}
