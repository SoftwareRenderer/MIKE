// The unit lane's setup preload, named by `bunfig.toml`. Every patch here exists because the DOM the
// lane runs in is not a browser, and each one says what the app asks of the missing piece.
//
// It runs after the jsdom environment exists and after `svelte-loader.ts` has registered, so `$lib`
// imports reach compiled Svelte.

import { afterEach } from 'bun:test';

import { fileClipboard } from '$lib/services/file-clipboard.svelte';

// Components are compiled for the client and their mount callbacks run, which is what a browser does,
// so the lane measures mount work rather than skipping it. Where a test needs a component that does
// nothing on mount, it says so itself — `file-browser-folder-url.unit.svelte.ts` mocks `svelte`'s
// `onMount` — instead of the runner stilling it for all 406 files. Bun made the old silencing
// unavailable by design: a module namespace object's exports cannot be rebound.

// Node's `BroadcastChannel` reaches every worker of the process, so a queue notice posted in one test
// file would land in another file's queue module, whose storage is a different mock. Each file gets its
// own; `api/__tests__/queue-two-windows.unit.ts` installs a channel shared by its own windows.
if (typeof globalThis.BroadcastChannel === 'function') {
    class SameFileChannel {
        constructor(readonly name: string) {}
        addEventListener(): void {}
        removeEventListener(): void {}
        postMessage(): void {}
        close(): void {}
        dispatchEvent(): boolean { return false; }
    }
    Object.defineProperty(globalThis, 'BroadcastChannel', {
        value: SameFileChannel,
        configurable: true,
        writable: true,
    });
}

// jsdom decodes no image and draws no canvas, so an intake that measures its own picture would fail
// before the tray sees it. Every file is pictured at these dimensions; a test that measures a resample
// passes its own decoder.
if (typeof globalThis.createImageBitmap !== 'function') {
    Object.defineProperty(globalThis, 'createImageBitmap', {
        value: async () => ({ width: 800, height: 600, close: () => {} }),
        writable: true,
        configurable: true,
    });
}

// jsdom's HTMLDialogElement declares `open` and nothing else, so showModal()/close() throw and a
// component that opens its own <dialog> never reaches the markup the test is reading. What the app asks
// of them: showModal makes it open, close makes it closed and says so. These are written out rather than
// copied from another jsdom, because jsdom has never had them — there is nothing to copy.
const dialogPrototype = Object.getPrototypeOf(document.createElement('dialog')) as HTMLDialogElement;
if (typeof dialogPrototype.showModal !== 'function') {
    Object.defineProperty(dialogPrototype, 'showModal', {
        value: function (this: HTMLDialogElement) { this.open = true; },
        writable: true,
        configurable: true,
    });
    Object.defineProperty(dialogPrototype, 'close', {
        value: function (this: HTMLDialogElement) {
            if (!this.open) return;
            this.open = false;
            this.dispatchEvent(new Event('close'));
        },
        writable: true,
        configurable: true,
    });
}

// The clipboard is app state, so one file's rows would be visible to the next. Every test starts empty.
afterEach(() => {
    fileClipboard.clear();
});
