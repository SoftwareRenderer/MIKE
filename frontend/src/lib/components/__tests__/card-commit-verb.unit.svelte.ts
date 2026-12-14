// @vitest-environment jsdom
// The card's move control is the same click as the review bar's commit button, so it has to say the same
// sentence: the branch the work lands on, or the branch this project publishes for a review to take.
import { describe, it, expect, vi, beforeAll, afterEach, beforeEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));
vi.mock('$lib/assets/icons/commit-push.svg?raw', () => ({ default: '' }));
vi.mock('$lib/components/Icon.svelte', () => ({ default: () => '' }));

const { appStore } = vi.hoisted(() => ({
    appStore: {
        selectedTask: null as unknown,
        board: null as { tasks: unknown[] } | null,
        projects: [] as unknown[],
        config: { providers: [] },
        editTaskData: null,
        showEditTask: false,
        selectedProject: null,
    },
}));

vi.mock('$lib/stores', () => ({
    appStore,
    uiStore: {},
    dialogStore: { showToast: vi.fn(), showConfirm: vi.fn(), showCommitDialog: vi.fn() },
    updateTaskInBoard: vi.fn(),
    removeTaskFromBoard: vi.fn(),
}));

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

import Card from '$lib/components/Card.svelte';
import { diffStatsStore } from '$lib/stores/diff-stats.svelte';
import type { Project, Task } from '$lib/types';
import { t } from '$lib/i18n';

const PROJECT_ID = 'test-project';

function makeTask(overrides: Partial<Task> = {}): Task {
    return {
        id: 'top-1',
        project_id: PROJECT_ID,
        title: 'A task ready to be finished',
        prompt: 'do something',
        status: 'review',
        execution_state: 'completed',
        has_merge_conflict: false,
        max_consecutive_failed_turns: 0,
        auto_commit: true,
        auto_merge: true,
        subtasks_auto_merge: true,
        operating_mode: 'act',
        title_generating: false,
        summarizing: false,
        parent_task_id: undefined,
        base_ref: undefined,
        created_at: new Date().toISOString(),
        updated_at: new Date().toISOString(),
        moved_at: new Date().toISOString(),
        ...overrides,
    } as Task;
}

/** The board the card reads the project's answer and the parent's branch from. */
function board(tasks: Task[], project?: Partial<Project>) {
    appStore.board = { tasks };
    appStore.projects = [{ id: PROJECT_ID, origin_branch: 'trunk', ...project } as Project];
}

function renderCard(task: Task) {
    const { container } = render(Card, {
        task,
        columnId: 'review',
        projectId: PROJECT_ID,
        childrenMap: new Map<string, Task[]>(),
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
    return (container.querySelector('.action-move') as HTMLButtonElement | null);
}

const stats = { hash: 'abc123', staged_paths: ['a.txt'], files: 1, additions: 1, deletions: 0 };

beforeEach(() => {
    // Entering Done commits first only when there is something to commit.
    diffStatsStore.set('top-1', stats);
    diffStatsStore.set('sub-1', stats);
});

afterEach(() => {
    cleanup();
    diffStatsStore.remove('top-1');
    diffStatsStore.remove('sub-1');
    appStore.board = null;
    appStore.projects = [];
});

describe('Card move control', () => {
    it('names the project branch it merges into', () => {
        board([makeTask()]);
        expect(renderCard(makeTask())?.ariaLabel).toBe(
            t('board.card.mergeIntoAndDone', { branch: 'trunk' }));
    });

    it('names the task branch it publishes when the project publishes instead of merging', () => {
        board([makeTask()], { push_instead_of_merge: true });
        expect(renderCard(makeTask())?.ariaLabel).toBe(t('board.card.pushBranchAndDone'));
    });

    it('names the parent branch for a subtask of a project that publishes branches', () => {
        const parent = makeTask({ id: 'parent-1', branch: 'feature/parent' });
        board([parent, makeTask({ id: 'sub-1', parent_task_id: 'parent-1' })], { push_instead_of_merge: true });
        expect(renderCard(makeTask({ id: 'sub-1', parent_task_id: 'parent-1', branch: 'task/sub' }))?.ariaLabel)
            .toBe(t('board.card.mergeIntoAndDone', { branch: 'feature/parent' }));
    });

    it('asks for the plain move when there is nothing to commit', () => {
        diffStatsStore.remove('top-1');
        board([makeTask()], { push_instead_of_merge: true });
        expect(renderCard(makeTask())?.ariaLabel).toBe(t('board.card.moveToAria', { status: t('board.column.done') }));
    });
});
