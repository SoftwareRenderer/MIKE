/**
 * host-client.js — shared bridge for sandboxed UI extensions.
 *
 * Wraps the postMessage capability protocol into a small API. The extension
 * can only call capabilities granted by the host (manifest ∩ catalog).
 */
(() => {
    'use strict';

    if (window.__extHostReady) return; // idempotent
    window.__extHostReady = true;

    const pending = new Map();   // id -> { resolve, reject }
    const handlers = new Map();  // cap -> Set<handler>
    let idCounter = 0;
    let granted = [];
    let config = null;
    let context = null;
    let initResolvers = [];
    let initialized = false;
    let buffered = [];           // messages received before init (defensive)

    const uid = () => 'c' + Date.now().toString(36) + '-' + (++idCounter);

    const post = (msg) => window.parent.postMessage(msg, '*');

    // A dialog button is two strings, and the host owns the grammar (count, bounds, uniqueness). Built
    // as plain objects here so what crosses the channel is the frame's data and nothing it carries.
    const buttonsArg = (buttons) => (Array.isArray(buttons) ? buttons : []).map((b) => ({
        id: String((b && b.id) || ''),
        label: String((b && b.label) || ''),
    }));

    // ── channel handshake (document identity) ───────────────────────
    // The host mints a one-time token per mount and puts it in this document's
    // URL as `extch`. Only the document the host actually mounted knows it, so
    // echoing it back is what opens the channel: until the host accepts it, no
    // `init` and no pushed events arrive, and calls are refused. Never send a
    // call before `init` — buffer it instead.
    const channelToken = (function () {
        try { return new URLSearchParams(window.location.search).get('extch') || ''; }
        catch (e) { return ''; }
    })();
    let callQueue = [];

    function sendHello() { post({ type: 'exthello', token: channelToken }); }

    function call(cap, args) {
        return new Promise((resolve, reject) => {
            const id = uid();
            pending.set(id, { resolve, reject });
            const msg = { type: 'call', id, cap, args: args || {} };
            if (initialized) post(msg); else callQueue.push(msg);
        });
    }

    function flushCalls() {
        const queued = callQueue;
        callQueue = [];
        for (const m of queued) post(m);
    }

    function handleMessage(msg) {
        if (msg.type === 'response') {
            const p = pending.get(msg.id);
            if (!p) return;
            pending.delete(msg.id);
            if (msg.ok) p.resolve(msg.data);
            else p.reject(new Error(msg.error || 'host call failed'));
        } else if (msg.type === 'bytes') {
            // A file's bytes arrive on their own frame: the host's stringify would have left `{}` where
            // they were. `call()` resolves to the Blob itself, for the extension to read as it likes.
            const p = pending.get(msg.id);
            if (!p) return;
            pending.delete(msg.id);
            if (msg.ok) p.resolve({ blob: msg.blob, byteLength: msg.byteLength });
            else p.reject(new Error(msg.error || 'host call failed'));
        } else if (msg.type === 'event') {
            const set = handlers.get(msg.cap);
            if (!set) return;
            for (const h of set) {
                try { h(msg.data); } catch (e) { console.error('[ext] event handler error:', e); }
            }
        }
    }

    window.addEventListener('message', (ev) => {
        // Only accept messages from our embedding parent (the host app) —
        // never from sibling frames or any other window.
        if (ev.source !== window.parent) return;
        const msg = ev.data;
        if (!msg || typeof msg !== 'object') return;

        if (msg.type === 'exthello-request') {
            // The host is asking who is in this frame. Answer on every load —
            // a reload produces a new document that must re-handshake.
            sendHello();
            return;
        }

        if (msg.type === 'init') {
            granted = Array.isArray(msg.granted) ? msg.granted : [];
            config = msg.config;
            context = msg.context;
            initialized = true;
            // Outbound calls buffered until the channel opened.
            flushCalls();
            // Flush anything buffered before init.
            const flushed = buffered;
            buffered = [];
            for (const m of flushed) handleMessage(m);
            // Reassign to a fresh array (not mutate) — `resolvers` aliases the
            // old array, so mutating it would empty the list we iterate.
            const resolvers = initResolvers;
            initResolvers = [];
            for (const resolve of resolvers) resolve();
        } else {
            if (!initialized) {
                buffered.push(msg);
                return;
            }
            handleMessage(msg);
        }
    });

    const extHost = {
        ready() {
            if (initialized) return Promise.resolve();
            return new Promise((resolve) => initResolvers.push(resolve));
        },

        get granted() { return granted.slice(); },
        get config() { return config; },
        get context() { return context; },

        getConfig: () => call('config.get'),

        proxy: (url, method, body) => call('network.proxy', {
            url,
            method: method || 'GET',
            body: body || '',
        }),

        createTask: {
            description: {
                insertText: (text) => call('createTask.description.insertText', { text: String(text || '') }),
            },
        },

        editor: {
            addFooterButton: (id, label, active) => call('editor.addFooterButton', {
                id: String(id || ''),
                ...(label !== undefined ? { label: String(label) } : {}),
                active: !!active,
            }),
            removeFooterButton: (id) => call('editor.removeFooterButton', { id: String(id || '') }),
            getContent: () => call('editor.getContent', {}),
            setContent: (content) => call('editor.setContent', { content: String(content || '') }),
            setOverlay: (visible) => call('editor.setOverlay', { visible: !!visible }),
            save: () => call('editor.save', {}),
        },

        preview: {
            /**
             * Serve a doc; resolves to { token, url }; supersedes this editor's
             * previous doc. Scripts off always selects the no-script posture,
             * whatever `network` asks for.
             */
            serve: (content, scripts, network) => {
                const cap = !scripts ? 'preview.serve' : network ? 'preview.serveNetwork' : 'preview.serveScripts';
                if (!granted.includes(cap)) {
                    return Promise.reject(new Error(cap + ' is not granted to this extension'));
                }
                return call(cap, { content: String(content || '') });
            },
            /** Free a served doc early (TTL is the backstop). */
            release: (token) => call('preview.release', { token: String(token || '') }),
            /**
             * The token's last document navigation { seq, path, ok, isDoc }
             * — server-side truth for the watchdog's in-tree allow-list
             * decision (the frame's own URL is unreadable: opaque origin).
             * Rejects if the doc is gone (404) — treat as an escape.
             */
            navState: (token) => call('preview.navState', { token: String(token || '') }),
        },

        log: (level, message) => call('log.write', { level: level || 'info', message: String(message || '') }),

        fs: {
            /**
             * The file this frame was mounted on, as the bytes on disk — resolves to
             * { blob, byteLength }. `side` is 'working' (the tree) or 'base' (what the diff compares
             * against); which file is the host's decision, taken from the mount context, so an
             * extension cannot ask for a file the person never opened.
             */
            getBytes: (side) => call('fs.getBytes', { side: String(side || 'working') }),
        },

        chat: {
            /**
             * The conversation of a task this frame was shown, as { rows, hasMore, before }.
             *
             * `opts` is paging: `{ maxRows }` asks for one bounded page, and `before` — the cursor the
             * previous page returned — for the page below it; keep passing it until `hasMore` is false,
             * which is how a conversation longer than the host's ceiling is read whole. With no `opts`
             * the call answers the whole conversation, or fails when it is longer than the ceiling.
             * Pages arrive newest-chunk-first, each one's rows in the order they were written.
             */
            getRows: (taskId, opts) => {
                const o = opts || {};
                return call('chat.getRows', {
                    taskId: String(taskId || ''),
                    ...(o.maxRows !== undefined ? { maxRows: Number(o.maxRows) } : {}),
                    ...(o.before ? { before: String(o.before) } : {}),
                });
            },
        },

        loading: (message) => call('ui.status', { state: 'loading', message: String(message || '') }),

        error: (message) => call('ui.status', { state: 'error', message: String(message || '') }),

        /**
         * Host-rendered app-level modal (the extension's own iframe is
         * invisible/collapsed, so it can't render this itself). Resolves
         * when the user dismisses it.
         *
         * Pass `id` to keep the dialog instead of asking once: the call still resolves on dismissal, but
         * a run that must go on working does not await it — it repaints with `modalUpdate(id, patch)` and
         * hears the person through `extHost.on('ui.modalButtonClick', ...)`, which reports the `id` of the
         * button they pressed, or null when they dismissed the dialog. A dialog with an `id` names its own
         * `buttons` (`[{ id, label }]`); the host renders them and fixes the set at open.
         */
        modal: (opts) => call('ui.modal', {
            message: String((opts && opts.message) || ''),
            ...(opts && opts.title !== undefined ? { title: String(opts.title) } : {}),
            ...(opts && opts.confirmLabel !== undefined ? { confirmLabel: String(opts.confirmLabel) } : {}),
            ...(opts && opts.id !== undefined ? { id: String(opts.id) } : {}),
            ...(opts && opts.buttons !== undefined ? { buttons: buttonsArg(opts.buttons) } : {}),
        }),

        /**
         * Rewrite the text of a dialog this frame opened: `{ title, message, buttons }`, at least one of
         * them. Labels are repainted by the `id` the dialog was opened with — the button set itself is
         * fixed at open. Rejects when the id is not open, which is how a run learns the person already
         * dismissed it.
         */
        modalUpdate: (id, patch) => call('ui.modalUpdate', {
            id: String(id || ''),
            ...(patch && patch.title !== undefined ? { title: String(patch.title) } : {}),
            ...(patch && patch.message !== undefined ? { message: String(patch.message) } : {}),
            ...(patch && patch.buttons !== undefined ? { buttons: buttonsArg(patch.buttons) } : {}),
        }),

        /** Take a dialog away. An id that is not open is a no-op, so a run that lost the race with the
         *  person's Escape still ends cleanly. */
        modalClose: (id) => call('ui.modalClose', { id: String(id || '') }),

        dialog: {
            /**
             * Offer a file for the person to save; resolves { saved, bytes } once the dialog is answered,
             * with `saved` false when it closed without a press. The body is one of `text` (written as
             * UTF-8) or `bytes` (written as posted), and the host decides which. `bytes` is forwarded as
             * given: structured clone carries it, where String() would not.
             */
            save: (opts) => {
                const o = opts || {};
                return call('dialog.save', {
                    message: String(o.message || ''),
                    filename: String(o.filename || ''),
                    ...(o.title !== undefined ? { title: String(o.title) } : {}),
                    ...(o.mime !== undefined ? { mime: String(o.mime) } : {}),
                    ...(o.text !== undefined ? { text: String(o.text) } : {}),
                    ...(o.bytes !== undefined ? { bytes: o.bytes } : {}),
                });
            },
        },

        hide: () => call('ui.status', { state: 'hidden' }),

        setSize: (height) => call('ui.setSize', { height: Number(height) || 0 }),

        storage: {
            get: (key) => call('storage.get', { key: String(key || '') }),
            set: (key, value) => call('storage.set', { key: String(key || ''), value }),
            delete: (key) => call('storage.delete', { key: String(key || '') }),
            list: (prefix) => call('storage.list', { prefix: prefix ? String(prefix) : '' }),
        },

        theme: {
            /** Read the host's current CSS custom properties (see theme.get). */
            get: () => call('theme.get', {}),
        },

        on(cap, handler) {
            if (typeof handler !== 'function') return () => {};
            if (!handlers.has(cap)) handlers.set(cap, new Set());
            handlers.get(cap).add(handler);
            return () => {
                const set = handlers.get(cap);
                if (set) {
                    set.delete(handler);
                    if (set.size === 0) handlers.delete(cap);
                }
            };
        },
    };

    window.extHost = extHost;

    // Announce ourselves immediately; the host also asks on each frame load.
    sendHello();
})();
