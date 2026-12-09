/**
 * The column header row an extension button joins. The button is DOM the host injects outside this
 * component (`$lib/extensions/handlers/board.ts`), so the component owes the one class the stylesheet
 * hangs the hiding of it on — the same condition that hides the column's clear icon.
 */
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));
vi.mock('$lib/components/Card.svelte', () => ({ default: () => {} }));

import Column from '$lib/components/Column.svelte';

function renderColumn(tasks: any[]) {
    return render(Column, {
        columnId: 'done',
        label: 'Done',
        color: 'blue',
        tasks,
        projectId: 'p1',
        childrenMap: new Map(),
        expandedTasks: new Set<string>(),
        onToggleExpanded: vi.fn(),
        onCreateChildTask: vi.fn(),
        onRefreshBoard: vi.fn(),
        onDrop: vi.fn(),
    });
}

const columnEl = (container: HTMLElement) => container.querySelector('.column');

afterEach(() => cleanup());

describe('the column header row', () => {
    it('marks an empty column, where an extension button has nothing to act on', () => {
        const { container } = renderColumn([]);
        expect(columnEl(container)?.classList.contains('is-empty')).toBe(true);
    });

    it('stops marking the column as soon as it holds a task', () => {
        const { container } = renderColumn([{ id: 't1', title: 'Shipped', status: 'done', execution_state: 'completed' }]);
        expect(columnEl(container)?.classList.contains('is-empty')).toBe(false);
    });
});
