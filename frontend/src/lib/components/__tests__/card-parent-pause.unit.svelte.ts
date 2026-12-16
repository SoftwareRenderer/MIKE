import { describe, it, expect, vi, beforeAll, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';
import { t } from '$lib/i18n';

// THE PARENT CARD'S PAUSE — judged on the whole branch
//
// The control stops every row under the card, so it has to appear while any of them runs, however deep it
// sits.

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));
vi.mock('$lib/assets/icons/commit-push.svg?raw', () => ({ default: '' }));
vi.mock('$lib/components/Icon.svelte', () => ({ default: () => '' }));

vi.mock('$lib/stores', () => ({
    appStore: {
        selectedTask: null,
        board: null,
        projects: [],
        config: { providers: [] },
        editTaskData: null,
        showEditTask: false,
        selectedProject: null,
    },
    uiStore: {},
    dialogStore: { showToast: vi.fn(), showConfirm: vi.fn() },
    updateTaskInBoard: vi.fn(),
    removeTaskFromBoard: vi.fn(),
}));

import Card from '$lib/components/Card.svelte';
import type { Task } from '$lib/types';

beforeAll(() => {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }));
});

afterEach(cleanup);

function row(id: string, parentId: string, state: string): Task {
    return {
        id,
        project_id: 'test-project',
        title: id,
        prompt: 'p',
        status: 'in_progress',
        execution_state: state,
        has_merge_conflict: false,
        max_consecutive_failed_turns: 0,
        auto_commit: true,
        auto_merge: true,
        subtasks_auto_merge: true,
        operating_mode: 'act',
        title_generating: false,
        summarizing: false,
        parent_task_id: parentId,
        created_at: new Date().toISOString(),
        updated_at: new Date().toISOString(),
        moved_at: new Date().toISOString(),
    } as Task;
}

/** chain answers the root card and the childrenMap of a root → child → … branch, shallowest state first. */
function chain(states: string[]): { root: Task; childrenMap: Map<string, Task[]> } {
    const childrenMap = new Map<string, Task[]>();
    const rows = states.map((state, i) => row(`n${i}`, i === 0 ? '' : `n${i - 1}`, state));
    for (let i = 1; i < rows.length; i++) {
        const parent = rows[i].parent_task_id!;
        childrenMap.set(parent, [...(childrenMap.get(parent) ?? []), rows[i]]);
    }
    return { root: rows[0], childrenMap };
}

/** What the card's own action row holds: its pause control, its resume control, and its IDLE word. */
function thirdSlot(root: Task, childrenMap: Map<string, Task[]>) {
    const { container } = render(Card, {
        task: root,
        columnId: 'in_progress',
        projectId: 'test-project',
        childrenMap,
        expandedTasks: new Set<string>(),
        onToggleExpanded: vi.fn(),
        onCreateChildTask: vi.fn(),
        columnColor: '#888888',
        inline: false,
        onSelect: vi.fn(),
        parentSelected: false,
        showSubtaskBorder: false,
        onRefreshBoard: vi.fn(),
        multiSelect: null,
    });
    // The card's own actions sit in its title line; the rows of its outline hold cards of their own.
    const actions = container.querySelector('.card > .card-title .card-actions')!;
    return {
        pause: actions.querySelectorAll(`[aria-label="${t('board.card.pauseTaskAria')}"]`).length,
        resume: actions.querySelectorAll(`[aria-label="${t('board.card.resumeTaskAria')}"]`).length,
        idle: actions.querySelectorAll('.action-idle').length,
    };
}

describe('a parent card offers pause while its branch runs', () => {
    for (const depth of [1, 2, 3, 4]) {
        it(`draws it while the run sits ${depth} row(s) below the card`, () => {
            const states = Array.from({ length: depth + 1 }, (_, i) => (i === depth ? 'running' : 'idle'));
            const { root, childrenMap } = chain(states);
            expect(thirdSlot(root, childrenMap)).toEqual({ pause: 1, resume: 0, idle: 0 });
        });
    }

    it('draws it while a deep row is still building its container', () => {
        const { root, childrenMap } = chain(['idle', 'idle', 'pulling_image', 'idle']);
        expect(thirdSlot(root, childrenMap)).toEqual({ pause: 1, resume: 0, idle: 0 });
    });

    it('leaves the IDLE word alone when nothing in the branch runs', () => {
        const { root, childrenMap } = chain(['idle', 'idle', 'paused', 'completed']);
        expect(thirdSlot(root, childrenMap)).toEqual({ pause: 0, resume: 0, idle: 1 });
    });
});
