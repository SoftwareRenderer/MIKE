import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { installFakeIndexedDB } from './fake-indexeddb';

let restoreIndexedDB: (() => void) | undefined;

beforeEach(() => {
    vi.resetModules();
    restoreIndexedDB = installFakeIndexedDB();
});

afterEach(() => restoreIndexedDB?.());


describe('offline content cache keys', () => {
    it('produces namespaced keys for messages, full messages, and diffs', async () => {
        const { messagesCacheKey, messageFullCacheKey, diffCacheKey, doneDiffCacheKey, doneStatsCacheKey } = await import('$lib/storage');

        expect(messagesCacheKey('proj-a', 'task-1')).toBe('messages:proj-a:task-1');
        expect(messageFullCacheKey('proj-a', 'task-1', 'msg-9')).toBe('message-full:proj-a:task-1:msg-9');
        expect(diffCacheKey('proj-a', 'task-1')).toBe('diff:proj-a:task-1');
        expect(doneDiffCacheKey('proj-a', 'task-1', 'sha-tip')).toBe('diff:proj-a:task-1:sha-tip');
        expect(doneStatsCacheKey('proj-a', 'task-1')).toBe('done-stats:proj-a:task-1');
    });
});
