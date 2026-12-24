import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { createFakeIndexedDB, installFakeIndexedDB, type FakeIDBFactory } from './fake-indexeddb';

let fake: FakeIDBFactory;
let restore: (() => void) | undefined;

beforeEach(() => {
    vi.resetModules();
    fake = createFakeIndexedDB();
    restore = installFakeIndexedDB(fake);
});

afterEach(() => restore?.());

const pending = (name = 'bundle.zip') => ({
    id: 'file-1',
    name,
    file: new File([new Uint8Array([1, 2, 3])], name, { type: 'application/zip' }),
});

describe('pending create-task files', () => {
    it('keeps File blobs and the server-id alias through IndexedDB', async () => {
        const storage = await import('$lib/storage');
        const file = pending();

        expect(await storage.savePendingCreateFiles('client-1', [file])).toBe(true);
        await storage.setPendingCreateTaskId('client-1', 'real-1');

        const held = await storage.loadPendingCreateFileBatch('client-1');
        expect(held?.clientTaskId).toBe('client-1');
        expect(held?.taskId).toBe('real-1');
        expect(held?.files[0].file).toBeInstanceOf(File);
        expect(new Uint8Array(await held!.files[0].file.arrayBuffer())).toEqual(new Uint8Array([1, 2, 3]));

        await storage.clearPendingCreateFilesForTask('real-1');
        expect(await storage.loadPendingCreateFiles('client-1')).toEqual([]);
    });

    it('clears an empty selection and an optimistic-id deletion', async () => {
        const storage = await import('$lib/storage');
        await storage.savePendingCreateFiles('client-2', [pending('data.db')]);
        await storage.clearPendingCreateFilesForTask('client-2');
        expect(await storage.loadPendingCreateFiles('client-2')).toEqual([]);

        await storage.savePendingCreateFiles('client-3', [pending()]);
        await storage.savePendingCreateFiles('client-3', []);
        expect(await storage.loadPendingCreateFileBatch('client-3')).toBeNull();
    });
});
