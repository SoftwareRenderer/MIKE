// @vitest-environment jsdom
import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';

const api = vi.hoisted(() => ({
    createTask: vi.fn(),
    enqueueAction: vi.fn(),
    flushQueueNow: vi.fn(),
    startTask: vi.fn(),
    getDroppedActions: vi.fn(() => []),
}));
const offline = vi.hoisted(() => ({ value: false }));
const storage = vi.hoisted(() => ({
    save: vi.fn(),
    setTaskId: vi.fn(),
    clear: vi.fn(),
}));

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));
vi.mock('$lib/storage', async (importOriginal) => ({
    ...(await importOriginal<typeof import('$lib/storage')>()),
    savePendingCreateFiles: storage.save,
    setPendingCreateTaskId: storage.setTaskId,
    clearPendingCreateFiles: storage.clear,
}));
vi.mock('$lib/api', async (importOriginal) => ({
    ...(await importOriginal<typeof import('$lib/api')>()),
    createTask: api.createTask,
    enqueueAction: api.enqueueAction,
    flushQueueNow: api.flushQueueNow,
    startTask: api.startTask,
    getDroppedActions: api.getDroppedActions,
    getOfflineStatus: () => offline.value,
    getLocalBranches: vi.fn(async () => []),
}));

import CreateTaskModal from '$lib/components/CreateTaskModal.svelte';
import { appStore, dialogStore, uiStore } from '$lib/stores';

beforeAll(() => {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false, media: query, onchange: null,
        addEventListener: () => {}, removeEventListener: () => {},
        addListener: () => {}, removeListener: () => {}, dispatchEvent: () => false,
    }));
});

beforeEach(() => {
    offline.value = false;
    storage.save.mockResolvedValue(true);
    storage.setTaskId.mockResolvedValue(undefined);
    storage.clear.mockResolvedValue(undefined);
    appStore.board = { project_id: 'p1', tasks: [] } as never;
    appStore.config = null;
    uiStore.createTaskAutoStart = false;
    api.createTask.mockResolvedValue({ id: 'real-1', project_id: 'p1', prompt: 'do the work', status: 'backlog' });
    api.enqueueAction.mockResolvedValue({ id: 'q1' } as never);
    api.flushQueueNow.mockResolvedValue(undefined);
    api.startTask.mockResolvedValue({ id: 'real-1', status: 'in_progress' });
    api.getDroppedActions.mockReturnValue([]);
});

afterEach(() => {
    cleanup();
    vi.clearAllMocks();
    appStore.board = null;
    dialogStore.toast = null;
});

async function submitWithArchive(container: HTMLElement) {
    const input = await waitFor(() => {
        const element = container.querySelector('input[type=file]');
        if (element) return element as HTMLInputElement;
        throw new Error('file input missing');
    });
    const file = new File([new Uint8Array([1, 2, 3])], 'bundle.zip', { type: 'application/zip' });
    Object.defineProperty(input, 'files', { value: [file], configurable: true });
    await fireEvent.change(input);
    await waitFor(() => expect(container.textContent).toContain('bundle.zip'));

    const textarea = container.querySelector<HTMLTextAreaElement>('#task-description')!;
    await fireEvent.input(textarea, { target: { value: 'do the work' } });
    await fireEvent.click(container.querySelector('.modal-footer .btn-primary') as HTMLButtonElement);
    return file;
}

describe('Create Task file finalization', () => {
    it('persists the selected file and queues finalization after an online create', async () => {
        const { container } = render(CreateTaskModal, { props: { projectId: 'p1', onClose: () => {} } });
        const file = await submitWithArchive(container);

        await waitFor(() => expect(api.createTask).toHaveBeenCalled());
        await waitFor(() => expect(api.enqueueAction).toHaveBeenCalledTimes(1));
        const action = api.enqueueAction.mock.calls[0][0] as any;
        expect(action.type).toBe('finalizeCreateTask');
        expect(action.params.clientTaskId).toBeTruthy();
        expect(action.params.taskId).toBe('real-1');
        expect(action.params.finalizationId).toBeTruthy();
        expect(action.params.startWhenCreated).toBe(false);
        expect(api.flushQueueNow).toHaveBeenCalled();
        expect(api.startTask).not.toHaveBeenCalled();

        const [clientTaskId, files] = storage.save.mock.calls[0];
        expect(files[0].file).toBe(file);
        expect(storage.setTaskId).toHaveBeenCalledWith(clientTaskId, 'real-1');
    });

    it('queues create and finalization together while offline, without a separate start', async () => {
        offline.value = true;
        const { container } = render(CreateTaskModal, { props: { projectId: 'p1', onClose: () => {} } });
        await submitWithArchive(container);

        await waitFor(() => expect(api.enqueueAction).toHaveBeenCalledTimes(2));
        const actions = api.enqueueAction.mock.calls.map(call => call[0] as any);
        expect(actions.map(action => action.type)).toEqual(['createTask', 'finalizeCreateTask']);
        expect(actions[1].params.startWhenCreated).toBe(false);
        expect(api.createTask).not.toHaveBeenCalled();
        expect(api.startTask).not.toHaveBeenCalled();
    });
});
