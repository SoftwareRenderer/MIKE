/**
 * Collapsed diff files are keyed by view. `working` retains the legacy `ids` key so existing state
 * remains readable; other views use `ids:<scope>`.
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { createFakeIndexedDB, fakeKeysByStore, installFakeIndexedDB } from './fake-indexeddb';
import type { FakeIDBFactory } from './fake-indexeddb';

let fakeIndexedDB: FakeIDBFactory;
let restoreIndexedDB: (() => void) | undefined;

beforeEach(() => {
    vi.resetModules();
    fakeIndexedDB = createFakeIndexedDB();
    restoreIndexedDB = installFakeIndexedDB(fakeIndexedDB);
});

afterEach(() => restoreIndexedDB?.());

/** Keys one object store holds, whichever database the fake put them in. */
function keysIn(store: string): string[] {
    return Object.entries(fakeKeysByStore(fakeIndexedDB))
        .filter(([name]) => name.endsWith(`/${store}`))
        .flatMap(([, keys]) => keys);
}

describe('collapsed diff files, one record per view', () => {
    it('keeps the collapsed files of the working panel and the checkpoint panel apart', async () => {
        const storage = await import('$lib/storage');
        await storage.saveCollapsedDiffFiles('working', new Set(['a.go']));
        await storage.saveCollapsedDiffFiles('checkpoint', new Set(['b.go']));

        expect(await storage.loadCollapsedDiffFiles('working')).toEqual(new Set(['a.go']));
        expect(await storage.loadCollapsedDiffFiles('checkpoint')).toEqual(new Set(['b.go']));

        await storage.saveCollapsedDiffFiles('working', new Set(['a.go', 'c.go']));
        expect(await storage.loadCollapsedDiffFiles('checkpoint')).toEqual(new Set(['b.go']));
    });

    it('reads the working view from the key the record has always had', async () => {
        const storage = await import('$lib/storage');
        await storage.saveCollapsedDiffFiles('working', new Set(['a.go']));
        await storage.saveCollapsedDiffFiles('checkpoint', new Set(['b.go']));

        expect(keysIn('collapsed-diff-files').sort()).toEqual(['ids', 'ids:checkpoint']);
        expect(await storage.loadCollapsedDiffFiles('working')).toEqual(new Set(['a.go']));
    });
});
