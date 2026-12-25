// @vitest-environment jsdom
// The recursive expand/collapse: what one press of a card's subtask bar does to the branch below it.
// (.svelte.ts extension: the composable under test holds $state and $effect.)
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, fireEvent, cleanup } from '@testing-library/svelte';
import { tick } from 'svelte';

// The collapsed record is `stores/__tests__/expanded-tasks.unit.svelte.ts`'s subject. Nothing is ever
// found here, so a mount starts with every parent expanded and `persist` is only watched, not read.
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
        loadAppSetting: vi.fn(async () => undefined),
        saveAppSetting: vi.fn(async () => {}),
    };
});

import Probe from './SubtaskHierarchyProbe.svelte';
import { expandedTasksStore } from '$lib/stores/expanded-tasks.svelte';
import * as storage from '$lib/storage';
import type { Task } from '$lib/types';

function makeTask(id: string, parent?: string): Task {
    const at = new Date(0).toISOString();
    return {
        id,
        project_id: 'proj-1',
        title: id,
        prompt: '',
        status: 'backlog',
        execution_state: 'idle',
        has_merge_conflict: false,
        max_consecutive_failed_turns: 5,
        auto_commit: false,
        auto_merge: false,
        subtasks_auto_merge: false,
        operating_mode: 'act',
        title_generating: false,
        summarizing: false,
        created_at: at,
        updated_at: at,
        moved_at: at,
        ...(parent ? { parent_task_id: parent } : {}),
    };
}

/** The fixture: root holds a and b; a holds a1 and a2; a1 holds a1a; b holds b1. */
function plan(): Task[] {
    return [
        makeTask('root'),
        makeTask('a', 'root'),
        makeTask('a1', 'a'),
        makeTask('a1a', 'a1'),
        makeTask('a2', 'a'),
        makeTask('b', 'root'),
        makeTask('b1', 'b'),
    ];
}

const PARENTS = ['root', 'a', 'a1', 'b'];

/** The store reads IndexedDB once per mount, and `persist` writes it back unawaited. */
async function settle() {
    await tick();
    await tick();
    await tick();
}

async function mount(tasks: Task[] = plan(), target = 'a') {
    const utils = render(Probe, { props: { tasks, target } });
    await settle();
    return {
        /** A board frame: the same tasks arriving as a new array, which recomputes the tree. */
        refresh: async (next: Task[] = tasks) => {
            await utils.rerender({ tasks: [...next] });
            await settle();
        },
        pressToggle: async () => {
            await fireEvent.click(utils.container.querySelector('.toggle')!);
            await settle();
        },
    };
}

const expanded = (...ids: string[]) => ids.map(id => [id, expandedTasksStore.has(id)] as const);

afterEach(cleanup);

beforeEach(() => {
    vi.clearAllMocks();
    (storage.loadCollapsedTasks as any).mockResolvedValue(new Set<string>());
});

describe('useSubtaskHierarchy recursive expand/collapse', () => {
    it('opens every parent to start with, whatever the press does next', async () => {
        await mount();
        expect([...expandedTasksStore.all].sort()).toEqual([...PARENTS].sort());
    });

    it('folds the whole branch below the pressed card, however deep it sits', async () => {
        const { pressToggle } = await mount();

        await pressToggle();

        expect(expanded('a', 'a1')).toEqual([['a', false], ['a1', false]]);
    });

    it('leaves a sibling branch and the card above it where they were', async () => {
        const { pressToggle } = await mount();

        await pressToggle();

        expect(expanded('root', 'b')).toEqual([['root', true], ['b', true]]);
    });

    it('unfolds the whole branch again on the next press', async () => {
        const { pressToggle } = await mount(plan(), 'root');

        await pressToggle();
        expect(expandedTasksStore.all.size).toBe(0);

        await pressToggle();
        expect([...expandedTasksStore.all].sort()).toEqual([...PARENTS].sort());
    });

    it('holds the folded branch across a board update', async () => {
        const { pressToggle, refresh } = await mount();

        await pressToggle();
        await refresh();

        expect(expanded('a', 'a1')).toEqual([['a', false], ['a1', false]]);
    });

    it('opens a parent that arrives while the branch is folded, and leaves the fold alone', async () => {
        const { pressToggle, refresh } = await mount();
        await pressToggle();

        await refresh([...plan(), makeTask('c', 'root'), makeTask('c1', 'c')]);

        expect(expanded('c', 'a', 'a1')).toEqual([['c', true], ['a', false], ['a1', false]]);
    });

    it('hands the whole branch to the collapsed record, and only the branch', async () => {
        const { pressToggle } = await mount();

        await pressToggle();

        const saved = (storage.saveCollapsedTasks as any).mock.calls.at(-1)[0] as Set<string>;
        expect([...saved].sort()).toEqual(['a', 'a1']);
    });
});
