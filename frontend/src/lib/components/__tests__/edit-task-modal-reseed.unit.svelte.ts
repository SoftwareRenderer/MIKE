/**
 * EditTaskModal seeds its drafts from the task being edited, once per task.
 *
 * A prop change for the task already open (a board refresh, a provider update) must not clobber a
 * title the person is typing; opening a different task must reseed. The old seed effects re-ran on
 * every prop change and reset the drafts, so this suite pins the two halves of the rule.
 */
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';

vi.mock('$lib/api', async (importOriginal) => ({
    ...(await importOriginal<typeof import('$lib/api')>()),
    getLocalBranches: vi.fn(async () => []),
}));

import EditTaskModal from '$lib/components/Card/EditTaskModal.svelte';
import type { EditTaskData } from '$lib/stores/app.svelte';

afterEach(cleanup);

function editData(overrides: Partial<EditTaskData> = {}): EditTaskData {
    return {
        taskId: 'task-1',
        projectId: 'p1',
        taskTitle: 'Original title',
        editProviders: [],
        editModel: 'model-a',
        editUrl: 'http://llm-a',
        editReasoningEffort: '',
        editOperatingMode: 'act',
        editAutoMerge: true,
        editSubtasksAutoMerge: true,
        taskHasParent: true,
        targetBranch: 'main',
        baseRef: '',
        ...overrides,
    };
}

function titleInput(container: HTMLElement): HTMLInputElement {
    const input = container.querySelector<HTMLInputElement>('#edit-task-title-input');
    if (!input) throw new Error('edit title input not rendered');
    return input;
}

describe('EditTaskModal draft seeding', () => {
    it('keeps the typed title when a prop change arrives for the same task', async () => {
        const { container, rerender } = render(EditTaskModal, {
            props: { edit: editData(), onSave: vi.fn(), onCancel: vi.fn() },
        });
        await fireEvent.input(titleInput(container), { target: { value: 'Typed title' } });
        expect(titleInput(container).value).toBe('Typed title');

        await rerender({ edit: editData({ taskTitle: 'Server refresh' }), onSave: vi.fn(), onCancel: vi.fn() });

        expect(titleInput(container).value).toBe('Typed title');
    });

    it('reseeds the title when a different task opens', async () => {
        const { container, rerender } = render(EditTaskModal, {
            props: { edit: editData(), onSave: vi.fn(), onCancel: vi.fn() },
        });
        await fireEvent.input(titleInput(container), { target: { value: 'Typed title' } });

        await rerender({
            edit: editData({ taskId: 'task-2', taskTitle: 'Second task' }),
            onSave: vi.fn(),
            onCancel: vi.fn(),
        });

        expect(titleInput(container).value).toBe('Second task');
    });
});
