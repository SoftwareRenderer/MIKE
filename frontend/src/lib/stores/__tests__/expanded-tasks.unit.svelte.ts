// The collapsed set is this browser's own: what it writes, and what survives a reload.
import { describe, it, expect, vi, beforeEach } from 'vitest';

vi.mock('$lib/storage', () => {
    const loadCollapsedTasks = vi.fn(async () => new Set<string>());
    const saveCollapsedTasks = vi.fn(async (_ids: Set<string>) => {});
    return {
        loadCollapsedTasks,
        saveCollapsedTasks,
        updateCollapsedTasks: vi.fn(async (change: (collapsed: Set<string>) => void) => {
            const collapsed = await loadCollapsedTasks();
            change(collapsed);
            await saveCollapsedTasks(collapsed);
            return collapsed;
        }),
    };
});

import { ExpandedTasksStore } from '$lib/stores/expanded-tasks.svelte';
import * as storage from '$lib/storage';

describe('ExpandedTasksStore', () => {
    let store: ExpandedTasksStore;

    beforeEach(() => {
        vi.clearAllMocks();
        (storage.loadCollapsedTasks as any).mockResolvedValue(new Set<string>());
        store = new ExpandedTasksStore();
    });

    it('starts with nothing expanded', () => {
        expect(store.all.size).toBe(0);
        expect(store.has('t1')).toBe(false);
    });

    it('expands every id it is handed, whichever state it was in', () => {
        store.replace(new Set(['keep']));
        store.setExpanded(['t1', 'keep'], true);
        expect([...store.all].sort()).toEqual(['keep', 't1']);
    });

    it('collapses every id it is handed, including one it never held', () => {
        store.replace(new Set(['keep', 't1']));
        store.setExpanded(['t1', 't2'], false);
        expect([...store.all]).toEqual(['keep']);
    });

    it('writes the parents it does not hold as collapsed', async () => {
        store.replace(new Set(['t1', 't3']));
        await store.persist(new Set(['t1', 't2', 't3', 't4']));
        const saved = (storage.saveCollapsedTasks as any).mock.calls[0][0] as Set<string>;
        expect([...saved].sort()).toEqual(['t2', 't4']);
    });

    it('writes every parent when none are expanded', async () => {
        await store.persist(new Set(['t1', 't2']));
        const saved = (storage.saveCollapsedTasks as any).mock.calls[0][0] as Set<string>;
        expect(saved.size).toBe(2);
    });

    it('preserves collapsed IDs outside the visible parents', async () => {
        (storage.loadCollapsedTasks as any).mockResolvedValue(new Set(['other', 't1']));
        store.replace(new Set(['t1']));

        await store.persist(new Set(['t1', 't2']));

        const saved = (storage.saveCollapsedTasks as any).mock.calls[0][0] as Set<string>;
        expect(saved).toEqual(new Set(['other', 't2']));
    });

    it('expands every parent that is not stored as collapsed', async () => {
        (storage.loadCollapsedTasks as any).mockResolvedValue(new Set(['t2']));
        await store.load(new Set(['t1', 't2', 't3']));
        expect([...store.all].sort()).toEqual(['t1', 't3']);
    });

    it('expands all parents when nothing is stored', async () => {
        await store.load(new Set(['t1', 't2']));
        expect(store.all.size).toBe(2);
    });

    it('leaves nothing expanded when every parent is stored as collapsed', async () => {
        (storage.loadCollapsedTasks as any).mockResolvedValue(new Set(['t1', 't2']));
        await store.load(new Set(['t1', 't2']));
        expect(store.all.size).toBe(0);
    });

    it('does not prune stored IDs against the visible board', async () => {
        (storage.loadCollapsedTasks as any).mockResolvedValue(new Set(['gone', 'other']));

        await store.load(new Set(['t1']));

        expect(store.has('t1')).toBe(true);
        expect(storage.saveCollapsedTasks).not.toHaveBeenCalled();
    });
});
