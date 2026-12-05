/**
 * The Create Task modal's Auto start toggle.
 *
 * The board offers it and remembers the choice; the editor offers it and does not remember it; a subtask
 * create has no toggle, because the scheduler starts a subtask. The remembered choice is
 * `uiStore.createTaskAutoStart`, so a second board create opens on the choice the last one used.
 */
import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { render, cleanup, waitFor, fireEvent } from '@testing-library/svelte';

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));

const api = vi.hoisted(() => ({
    createTask: vi.fn(),
    enqueueAction: vi.fn(),
    startTask: vi.fn(),
}));

// Mutable, because the offline branch is one of the cases.
const offline = vi.hoisted((): { value: boolean } => ({ value: false }));

// getTask stays real: the vitest setup does not run onMount, so no parent fetch happens here.
vi.mock('$lib/api', async (importOriginal) => ({
    ...(await importOriginal<typeof import('$lib/api')>()),
    createTask: api.createTask,
    enqueueAction: api.enqueueAction,
    startTask: api.startTask,
    getOfflineStatus: () => offline.value,
}));

import CreateTaskModal from '$lib/components/CreateTaskModal.svelte';
import { appStore, uiStore, dialogStore } from '$lib/stores';

const AUTO_START_ARIA = 'Auto start after creating';

beforeAll(() => {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false, media: query, onchange: null,
        addEventListener: () => {}, removeEventListener: () => {},
        addListener: () => {}, removeListener: () => {},
        dispatchEvent: () => false,
    }));
});

const baseProps = { projectId: 'p1', onClose: () => {} };

function toggle(container: HTMLElement) {
    return container.querySelector(`.toggle-switch[aria-label="${AUTO_START_ARIA}"]`) as HTMLElement | null;
}

/** typeAndCreate fills the description and presses Create. */
async function typeAndCreate(container: HTMLElement, text = 'do the work') {
    const textarea = await waitFor(() => {
        const t = container.querySelector<HTMLTextAreaElement>('#task-description');
        if (t) return t;
        throw new Error('description textarea not rendered');
    });
    await fireEvent.input(textarea, { target: { value: text } });
    await fireEvent.click(container.querySelector('.modal-footer .btn-primary') as HTMLButtonElement);
}

describe('CreateTaskModal — Auto start', () => {
    let toast: ReturnType<typeof vi.spyOn>;

    beforeEach(() => {
        appStore.board = { project_id: 'p1', tasks: [] } as never;
        toast = vi.spyOn(dialogStore, 'showToast').mockImplementation(() => undefined);
        offline.value = false;
        // Every chained call must answer with a promise: isTransientError reads a TypeError as a network
        // failure, and the create's .then sits inside its .catch.
        api.createTask.mockResolvedValue({ id: 'real-1', title: 'do the work' });
        api.startTask.mockResolvedValue({ id: 'real-1', status: 'in_progress' });
        api.enqueueAction.mockResolvedValue({ id: 'q1' } as never);
    });

    afterEach(() => {
        cleanup();
        vi.clearAllMocks();
        appStore.board = null;
        uiStore.createTaskAutoStart = false;
    });

    it('the board create offers Auto start off', async () => {
        const { container } = render(CreateTaskModal, { props: baseProps });

        const t = await waitFor(() => {
            const el = toggle(container);
            if (el) return el;
            throw new Error('auto-start toggle not rendered');
        });
        expect(t.getAttribute('aria-checked')).toBe('false');
    });

    it('a board create with Auto start on starts the task it created', async () => {
        const { container } = render(CreateTaskModal, { props: baseProps });

        (toggle(container) as HTMLElement).click();
        await typeAndCreate(container);

        await waitFor(() => expect(api.startTask).toHaveBeenCalledWith('p1', 'real-1'));
    });

    it('a board create with Auto start off creates without starting', async () => {
        const { container } = render(CreateTaskModal, { props: baseProps });

        await typeAndCreate(container);
        // The optimistic card is swapped for the server row just before a start would run, so waiting on
        // the swap settles the chain before the assertion.
        await waitFor(() => expect(appStore.board?.tasks.some((t) => t.id === 'real-1')).toBe(true));
        expect(api.startTask).not.toHaveBeenCalled();
    });

    it('a second board create opens on the choice the last one used', async () => {
        const first = render(CreateTaskModal, { props: baseProps });
        await waitFor(() => expect(toggle(first.container)).toBeTruthy());
        (toggle(first.container) as HTMLElement).click();
        expect(uiStore.createTaskAutoStart).toBe(true);

        cleanup();
        const second = render(CreateTaskModal, { props: baseProps });
        await waitFor(() => expect(toggle(second.container)?.getAttribute('aria-checked')).toBe('true'));
    });

    it('an offline board create queues the start with the create and says so', async () => {
        offline.value = true;
        const { container } = render(CreateTaskModal, { props: baseProps });

        (toggle(container) as HTMLElement).click();
        await typeAndCreate(container);

        await waitFor(() => expect(api.enqueueAction).toHaveBeenCalledTimes(2));
        const queued = api.enqueueAction.mock.calls.map((c) => (c[0] as { type: string }).type);
        expect(queued).toEqual(['createTask', 'startTask']);
        expect(toast).toHaveBeenCalled();
        expect(api.startTask).not.toHaveBeenCalled();
    });

    it('an offline board create with Auto start off queues the create alone and stays quiet', async () => {
        offline.value = true;
        const { container } = render(CreateTaskModal, { props: baseProps });

        await typeAndCreate(container);

        await waitFor(() => expect(api.enqueueAction).toHaveBeenCalledTimes(1));
        expect((api.enqueueAction.mock.calls[0][0] as { type: string }).type).toBe('createTask');
        expect(toast).not.toHaveBeenCalled();
    });

    it('the editor create opens on, and its flip is not remembered', async () => {
        uiStore.createTaskAutoStart = false;
        const { container } = render(CreateTaskModal, {
            props: { ...baseProps, lineTask: true, initialPrompt: 'lines.txt:4\n4: done()' },
        });

        const t = await waitFor(() => {
            const el = toggle(container);
            if (el) return el;
            throw new Error('auto-start toggle not rendered');
        });
        expect(t.getAttribute('aria-checked')).toBe('true');

        t.click();
        await waitFor(() => expect(t.getAttribute('aria-checked')).toBe('false'));
        expect(uiStore.createTaskAutoStart).toBe(false);
    });

    it('a subtask create offers no Auto start toggle', async () => {
        const { container } = render(CreateTaskModal, {
            props: { ...baseProps, parentId: 'frost-amber-quartz' },
        });
        await waitFor(() => expect(container.querySelector('.parent-label')).toBeTruthy());
        expect(toggle(container)).toBeNull();
    });
});
