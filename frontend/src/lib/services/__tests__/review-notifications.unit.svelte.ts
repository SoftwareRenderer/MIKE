import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import type { Project, Task } from '$lib/types';
import { appStore, uiStore } from '$lib/stores';

const { getBoard, show, dismiss } = vi.hoisted(() => ({ getBoard: vi.fn(), show: vi.fn(), dismiss: vi.fn() }));
vi.mock('$lib/api/projects', () => ({ getBoard: (projectId: string) => getBoard(projectId) }));
vi.mock('$lib/utils/notifications', () => ({
    showBrowserNotification: (spec: unknown) => show(spec),
    dismissBrowserNotification: (tag: string) => dismiss(tag),
}));

import { reviewNotifier } from '$lib/services/review-notifications.svelte';
import { t } from '$lib/i18n';

function task(id: string, status: string, movedAt = '2026-01-01T00:00:00Z'): Task {
    return {
        id,
        project_id: 'p',
        title: id,
        prompt: 'p',
        status,
        execution_state: 'idle',
        has_merge_conflict: false,
        max_consecutive_failed_turns: 0,
        auto_commit: false,
        auto_merge: false,
        subtasks_auto_merge: false,
        operating_mode: 'act',
        title_generating: false,
        summarizing: false,
        created_at: '2026-01-01T00:00:00Z',
        updated_at: '2026-01-01T00:00:00Z',
        moved_at: movedAt,
    };
}

const reviewOf = (id: string, movedAt?: string) => task(id, 'review', movedAt);

/** One project in a `project_counts` frame — the shape the server sends for every project. */
function counts(projectId: string, review: number) {
    return { [projectId]: { backlog: 0, in_progress: 0, review } };
}

/** The choice belongs to this browser, so the notifier reads it from `uiStore`. */
function setPreference(on: boolean) {
    uiStore.notifyOnReview = on;
}

let projectSeq = 0;
/** A project per case: the notifier's ledger is per project, so cases cannot leak into each other. */
function freshProject(name = 'Payments') {
    const id = `proj-${++projectSeq}`;
    appStore.projects = [{ id, name } as Project];
    return id;
}

/** Several projects at once, for the cases where one burst crosses project lines. */
function freshProjects(...names: string[]): string[] {
    const made = names.map(name => ({ id: `proj-${++projectSeq}`, name }) as Project);
    appStore.projects = [...appStore.projects, ...made];
    return made.map(p => p.id);
}

/** A macrotask: long enough for a board read in flight to have settled and its burst to have flushed. */
function settled(): Promise<void> {
    return new Promise(resolve => { setTimeout(resolve, 0); });
}

function setVisibility({ visible = true, focused = true }: { visible?: boolean; focused?: boolean } = {}) {
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => (visible ? 'visible' : 'hidden') });
    vi.spyOn(document, 'hasFocus').mockReturnValue(focused);
}

beforeEach(() => {
    getBoard.mockReset();
    show.mockReset();
    show.mockReturnValue(true);
    dismiss.mockReset();
    setPreference(true);
    setVisibility();
    uiStore.reviewColumnInViewOf = null;
    uiStore.floatingTask = null;
    appStore.selectedTask = null;
    reviewNotifier.clearBoard();
});

afterEach(() => {
    vi.restoreAllMocks();
    delete (document as unknown as { visibilityState?: string }).visibilityState;
});

describe('reviewNotifier while the preference is off', () => {
    it('reads nothing and notifies nothing', () => {
        setPreference(false);
        const projectId = freshProject();
        reviewNotifier.observeCounts(counts(projectId, 0));
        reviewNotifier.observeCounts(counts(projectId, 3));
        expect(getBoard).not.toHaveBeenCalled();
        expect(show).not.toHaveBeenCalled();
    });

    it('does not spend the change it missed when the preference is switched on later', async () => {
        setPreference(false);
        const projectId = freshProject();
        reviewNotifier.observeCounts(counts(projectId, 0));
        reviewNotifier.observeCounts(counts(projectId, 3));
        getBoard.mockResolvedValue({ tasks: [
            reviewOf('one'), reviewOf('two'), reviewOf('three'),
            reviewOf('four', '2026-09-16T09:00:00Z'),
        ] });
        setPreference(true);
        reviewNotifier.observeCounts(counts(projectId, 3));
        expect(show).not.toHaveBeenCalled();
        reviewNotifier.observeCounts(counts(projectId, 4));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        expect(show.mock.calls[0][0].title).toBe('four');
    });
});

describe('reviewNotifier arrivals in another project', () => {
    it('counts the first frame without telling anyone about it', () => {
        const projectId = freshProject();
        reviewNotifier.observeCounts(counts(projectId, 2));
        expect(getBoard).not.toHaveBeenCalled();
        expect(show).not.toHaveBeenCalled();
    });

    it('names the task that arrived and the project it arrived in', async () => {
        const projectId = freshProject('Ingest');
        getBoard.mockResolvedValue({ tasks: [reviewOf('resident', '2026-01-01T00:00:00Z'), reviewOf('just-landed', '2026-09-16T09:00:00Z')] });
        reviewNotifier.observeCounts(counts(projectId, 1));
        reviewNotifier.observeCounts(counts(projectId, 2));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        const spec = show.mock.calls[0][0];
        expect(spec.title).toBe('just-landed');
        expect(spec.body).toContain('Ingest');
        expect(spec.tag).toBe('mike-task-just-landed');
        expect(spec.url).toContain(`project=${projectId}`);
        expect(spec.url).toContain('task=just-landed');
    });

    it('says how many arrived when several landed at once, and opens the board rather than one of them', async () => {
        const projectId = freshProject();
        getBoard.mockResolvedValue({ tasks: [reviewOf('a', '2026-09-16T09:00:00Z'), reviewOf('b', '2026-09-16T09:01:00Z')] });
        reviewNotifier.observeCounts(counts(projectId, 0));
        reviewNotifier.observeCounts(counts(projectId, 2));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        const spec = show.mock.calls[0][0];
        expect(spec.title).toBe(t('notify.review.many', { count: 2 }));
        expect(spec.body).toContain('Payments');
        expect(spec.tag).toBe('mike-review-batch');
        expect(spec.url).toContain(`project=${projectId}`);
        expect(spec.url).not.toContain('task=');
    });

    it('is one notification for arrivals in two projects, naming the fuller Review column', async () => {
        const [ingest, payments] = freshProjects('Ingest', 'Payments');
        const boards: Record<string, Task[]> = {
            [ingest]: [reviewOf('i1', '2026-09-16T09:00:00Z'), reviewOf('i2', '2026-09-16T09:01:00Z')],
            [payments]: [reviewOf('p1', '2026-09-16T09:02:00Z')],
        };
        getBoard.mockImplementation((projectId: string) => Promise.resolve({ tasks: boards[projectId] || [] }));
        reviewNotifier.observeCounts({ [ingest]: { review: 0 }, [payments]: { review: 0 } });
        reviewNotifier.observeCounts({ [ingest]: { review: 2 }, [payments]: { review: 9 } });
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        const spec = show.mock.calls[0][0];
        expect(spec.title).toBe(t('notify.review.many', { count: 3 }));
        expect(spec.body).toContain('Payments');
        expect(spec.url).toContain(`project=${payments}`);
        expect(getBoard).toHaveBeenCalledTimes(2);
    });

    it('announces what the surviving read found when the other project’s board cannot be had', async () => {
        const [gone, live] = freshProjects('Gone', 'Live');
        getBoard.mockImplementation((projectId: string) => projectId === gone
            ? Promise.reject(new Error('the project is gone'))
            : Promise.resolve({ tasks: [reviewOf('survivor', '2026-09-16T09:00:00Z')] }));
        reviewNotifier.observeCounts({ [gone]: { review: 0 }, [live]: { review: 0 } });
        reviewNotifier.observeCounts({ [gone]: { review: 3 }, [live]: { review: 1 } });
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        expect(show.mock.calls[0][0].title).toBe('survivor');
    });

    it('announces one arrival once, whichever signal reports it first', async () => {
        const projectId = freshProject();
        getBoard.mockResolvedValue({ tasks: [reviewOf('resident'), reviewOf('new-comer', '2026-09-16T09:00:00Z')] });
        reviewNotifier.observeCounts(counts(projectId, 1));
        reviewNotifier.observeCounts(counts(projectId, 2));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        // The counts frame for the same state arrives again (another client, another write).
        reviewNotifier.observeCounts(counts(projectId, 2));
        reviewNotifier.observeCounts(counts(projectId, 2));
        expect(show).toHaveBeenCalledTimes(1);
    });

    it('asks again once the announced task has left Review', async () => {
        const projectId = freshProject();
        getBoard.mockResolvedValue({ tasks: [reviewOf('round-one')] });
        reviewNotifier.observeCounts(counts(projectId, 0));
        reviewNotifier.observeCounts(counts(projectId, 1));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));

        getBoard.mockResolvedValue({ tasks: [] });
        reviewNotifier.observeCounts(counts(projectId, 0));
        getBoard.mockResolvedValue({ tasks: [reviewOf('round-one', '2026-09-16T10:00:00Z')] });
        reviewNotifier.observeCounts(counts(projectId, 1));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(2));
    });

    it('says nothing when the board says nothing changed', async () => {
        const projectId = freshProject();
        getBoard.mockResolvedValue({ tasks: [reviewOf('resident')] });
        reviewNotifier.observeCounts(counts(projectId, 1));
        reviewNotifier.observeCounts(counts(projectId, 2));
        await vi.waitFor(() => expect(getBoard).toHaveBeenCalled());
        expect(show).not.toHaveBeenCalled();
    });

    it('survives a board read that fails, and asks again on the next rise', async () => {
        const projectId = freshProject();
        getBoard.mockRejectedValue(new Error('offline'));
        reviewNotifier.observeCounts(counts(projectId, 0));
        reviewNotifier.observeCounts(counts(projectId, 1));
        await vi.waitFor(() => expect(getBoard).toHaveBeenCalledTimes(1));
        expect(show).not.toHaveBeenCalled();

        getBoard.mockResolvedValue({ tasks: [reviewOf('resident'), reviewOf('kept-going', '2026-09-16T09:00:00Z')] });
        reviewNotifier.observeCounts(counts(projectId, 2));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        expect(show.mock.calls[0][0].title).toBe('kept-going');
    });
});

describe('reviewNotifier with the board on screen', () => {
    it('reads its Review column off the board instead of fetching it', () => {
        const projectId = freshProject();
        reviewNotifier.observeBoard(projectId, [task('a', 'backlog'), reviewOf('first')]);
        reviewNotifier.observeBoard(projectId, [reviewOf('first'), reviewOf('second', '2026-09-16T09:00:00Z')]);
        expect(getBoard).not.toHaveBeenCalled();
        expect(show).toHaveBeenCalledTimes(1);
        expect(show.mock.calls[0][0].title).toBe('second');
    });

    it('treats the first board for a project as what is, not as what arrived', () => {
        const projectId = freshProject();
        reviewNotifier.observeBoard(projectId, [reviewOf('already-there'), reviewOf('also-there')]);
        expect(show).not.toHaveBeenCalled();
    });

    it('treats returning to a project as a fresh look, not as arrivals', () => {
        const projectId = freshProject();
        reviewNotifier.observeBoard(projectId, [reviewOf('one')]);
        // Switching projects clears the board, and the next project's board is a first look.
        reviewNotifier.clearBoard();
        reviewNotifier.observeBoard('other-project', [reviewOf('x')]);
        reviewNotifier.clearBoard();
        reviewNotifier.observeBoard(projectId, [reviewOf('one'), reviewOf('two', '2026-09-16T09:00:00Z')]);
        expect(show).not.toHaveBeenCalled();
    });

    it('drops a project whose board was replaced by another project’s', async () => {
        const projectId = freshProject();
        reviewNotifier.observeBoard(projectId, [reviewOf('one')]);
        reviewNotifier.observeBoard('other-project', []);
        // The counts rise for the project that is no longer on screen, so the notifier fetches it.
        getBoard.mockResolvedValue({ tasks: [reviewOf('one'), reviewOf('two', '2026-09-16T09:00:00Z')] });
        reviewNotifier.observeCounts(counts(projectId, 1));
        reviewNotifier.observeCounts(counts(projectId, 2));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
    });
});

describe('reviewNotifier while the user is looking', () => {
    async function rise(projectId: string, before: number, after: number, arrived: string) {
        getBoard.mockResolvedValue({ tasks: [reviewOf('resident'), reviewOf(arrived, '2026-09-16T09:00:00Z')] });
        reviewNotifier.observeCounts(counts(projectId, before));
        reviewNotifier.observeCounts(counts(projectId, after));
        await vi.waitFor(() => expect(getBoard).toHaveBeenCalled());
        // The burst flushes when the read settles, so a case that expects silence has to wait for it.
        await settled();
    }

    it('stays quiet while the Review column of the project in view is the one that grew', async () => {
        const projectId = freshProject();
        uiStore.reviewColumnInViewOf = projectId;
        await rise(projectId, 1, 2, 'arrived');
        expect(show).not.toHaveBeenCalled();
    });

    it('reports an arrival elsewhere while the Review column of another project is in view', async () => {
        const lookedAt = freshProject('Being watched');
        const elsewhere = freshProject('Elsewhere');
        uiStore.reviewColumnInViewOf = lookedAt;
        await rise(elsewhere, 1, 2, 'arrived');
        expect(show).toHaveBeenCalledTimes(1);
    });

    it('notifies when that same board is only in a background tab', async () => {
        const projectId = freshProject();
        uiStore.reviewColumnInViewOf = projectId;
        setVisibility({ focused: false });
        await rise(projectId, 1, 2, 'arrived');
        expect(show).toHaveBeenCalledTimes(1);
    });

    it('notifies when the tab is hidden', async () => {
        const projectId = freshProject();
        uiStore.reviewColumnInViewOf = projectId;
        setVisibility({ visible: false });
        await rise(projectId, 1, 2, 'arrived');
        expect(show).toHaveBeenCalledTimes(1);
    });

    it('stays quiet about the task the user already has open', async () => {
        const projectId = freshProject();
        appStore.selectedTask = task('arrived', 'review');
        await rise(projectId, 1, 2, 'arrived');
        expect(show).not.toHaveBeenCalled();
    });

    it('stays quiet about the task open in the floating chat', async () => {
        const projectId = freshProject();
        uiStore.floatingTask = { projectId, taskId: 'arrived', task: task('arrived', 'review') };
        await rise(projectId, 1, 2, 'arrived');
        expect(show).not.toHaveBeenCalled();
    });

    it('notifies about another task while one is open', async () => {
        const projectId = freshProject();
        appStore.selectedTask = task('something-else', 'in_progress');
        await rise(projectId, 1, 2, 'arrived');
        expect(show).toHaveBeenCalledTimes(1);
    });
});

describe('reviewNotifier and moves this tab made itself', () => {
    it('does not report a card the user dragged into Review', async () => {
        const projectId = freshProject();
        getBoard.mockResolvedValue({ tasks: [reviewOf('resident'), reviewOf('my-card', '2026-09-16T09:00:00Z')] });
        reviewNotifier.noteSelfMove('my-card');
        reviewNotifier.observeCounts(counts(projectId, 1));
        reviewNotifier.observeCounts(counts(projectId, 2));
        await vi.waitFor(() => expect(getBoard).toHaveBeenCalled());
        expect(show).not.toHaveBeenCalled();
    });

    it('reports the same task when someone else moves it in much later', async () => {
        // Only the clock is faked: the board read still resolves on real microtasks.
        vi.useFakeTimers({ toFake: ['Date'] });
        try {
            const projectId = freshProject();
            getBoard.mockResolvedValue({ tasks: [reviewOf('resident'), reviewOf('my-card', '2026-09-16T09:00:00Z')] });
            reviewNotifier.noteSelfMove('my-card');
            vi.setSystemTime(Date.now() + 5 * 60_000);
            reviewNotifier.observeCounts(counts(projectId, 1));
            reviewNotifier.observeCounts(counts(projectId, 2));
            await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        } finally {
            vi.useRealTimers();
        }
    });
});

describe('reviewNotifier taking a notification back', () => {
    /** One arrival, announced, in a project of its own. Ids are unique per case: the notifier is a
     *  singleton, so a name shared with another case could answer for that case's notification. */
    async function announceOne(caseName: string) {
        const projectId = freshProject();
        getBoard.mockResolvedValue({ tasks: [reviewOf(`${caseName}-resident`), reviewOf(`${caseName}-arrived`, '2026-09-16T09:00:00Z')] });
        reviewNotifier.observeCounts(counts(projectId, 1));
        reviewNotifier.observeCounts(counts(projectId, 2));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        return { projectId, taskId: `${caseName}-arrived` };
    }

    /** Two arrivals at once: one notification standing for both tasks. */
    async function announceBatch(caseName: string) {
        const projectId = freshProject();
        getBoard.mockResolvedValue({ tasks: [reviewOf(`${caseName}-one`, '2026-09-16T09:00:00Z'), reviewOf(`${caseName}-two`, '2026-09-16T09:01:00Z')] });
        reviewNotifier.observeCounts(counts(projectId, 0));
        reviewNotifier.observeCounts(counts(projectId, 2));
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        return `${caseName}-one`;
    }

    /** Arrivals in two projects: one notification, pointing at one of the two boards. */
    async function announceAcrossProjects(caseName: string) {
        const [full, sparse] = freshProjects(`${caseName} Full`, `${caseName} Sparse`);
        const boards: Record<string, Task[]> = {
            [full]: [reviewOf(`${caseName}-f1`, '2026-09-16T09:00:00Z')],
            [sparse]: [reviewOf(`${caseName}-s1`, '2026-09-16T09:01:00Z')],
        };
        getBoard.mockImplementation((projectId: string) => Promise.resolve({ tasks: boards[projectId] || [] }));
        reviewNotifier.observeCounts({ [full]: { review: 0 }, [sparse]: { review: 0 } });
        reviewNotifier.observeCounts({ [full]: { review: 12 }, [sparse]: { review: 2 } });
        await vi.waitFor(() => expect(show).toHaveBeenCalledTimes(1));
        return { full, sparse };
    }

    it('retires the notification when the task it names is opened', async () => {
        const { taskId } = await announceOne('open');
        reviewNotifier.observeAttention(taskId, null);
        expect(dismiss).toHaveBeenCalledWith(`mike-task-${taskId}`);
    });

    it('retires the notification when its project’s Review column comes into view', async () => {
        const { projectId, taskId } = await announceOne('column');
        reviewNotifier.observeAttention(null, projectId);
        expect(dismiss).toHaveBeenCalledWith(`mike-task-${taskId}`);
    });

    it('leaves a batch alone while one of the tasks it speaks for is opened', async () => {
        const first = await announceBatch('batchopen');
        reviewNotifier.observeAttention(first, null);
        expect(dismiss).not.toHaveBeenCalled();
    });

    it('retires a batch when the board it points at comes into view', async () => {
        const { full } = await announceAcrossProjects('batchcolumn');
        reviewNotifier.observeAttention(null, full);
        expect(dismiss).toHaveBeenCalledWith('mike-review-batch');
    });

    it('leaves the batch alone while the other board it spoke for is the one in view', async () => {
        const { sparse } = await announceAcrossProjects('batchother');
        reviewNotifier.observeAttention(null, sparse);
        expect(dismiss).not.toHaveBeenCalled();
    });

    it('retires nothing in a background tab', async () => {
        const { projectId, taskId } = await announceOne('bg');
        setVisibility({ focused: false });
        reviewNotifier.observeAttention(taskId, projectId);
        expect(dismiss).not.toHaveBeenCalled();
    });

    it('retires nothing in a hidden tab', async () => {
        const { projectId, taskId } = await announceOne('hidden');
        setVisibility({ visible: false });
        reviewNotifier.observeAttention(taskId, projectId);
        expect(dismiss).not.toHaveBeenCalled();
    });

    it('comes back for what the tab never actually showed', async () => {
        show.mockReturnValue(false);
        const { projectId, taskId } = await announceOne('noshow');
        show.mockReturnValue(true);
        reviewNotifier.observeAttention(taskId, projectId);
        expect(dismiss).not.toHaveBeenCalled();
    });

    it('retires each notification once, however long the user sits on it', async () => {
        const { projectId, taskId } = await announceOne('twice');
        reviewNotifier.observeAttention(taskId, projectId);
        reviewNotifier.observeAttention(taskId, projectId);
        expect(dismiss).toHaveBeenCalledTimes(1);
    });

    it('leaves another project’s notification alone', async () => {
        const { projectId, taskId } = await announceOne('neighbour');
        reviewNotifier.observeAttention('someone-else', 'another-project');
        expect(dismiss).not.toHaveBeenCalled();
        reviewNotifier.observeAttention(taskId, projectId);
        expect(dismiss).toHaveBeenCalledTimes(1);
    });
});
