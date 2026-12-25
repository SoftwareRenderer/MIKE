import type { CommitQueueEntry, CommitQueueStatus } from '$lib/types';

/**
 * CommitQueueStore holds the server's commit queue, one slot per project: project id → the task occupying
 * it. `report` applies a `commit_status` frame. The frame names no project, so `App.svelte` decides which
 * board owns the task before writing. `TaskChat` releases the slot of its own click, which covers a socket
 * that was down when the server sent the release.
 *
 * @knipignore The tests build their own instance.
 */
export class CommitQueueStore {
    private slots = $state.raw<Record<string, CommitQueueEntry>>({});

    get(projectId: string): CommitQueueEntry | null {
        return this.slots[projectId] ?? null;
    }

    set(projectId: string, entry: CommitQueueEntry): void {
        this.slots = { ...this.slots, [projectId]: entry };
    }

    remove(projectId: string): void {
        if (!(projectId in this.slots)) return;
        const next = { ...this.slots };
        delete next[projectId];
        this.slots = next;
    }

    /** report applies one `commit_status` frame: `queued` and `processing` fill the project's slot,
     * `released` empties it. */
    report(projectId: string, taskID: string, status: CommitQueueStatus): void {
        if (status === 'released') {
            this.release(projectId, taskID);
            return;
        }
        this.set(projectId, { taskID, status });
    }

    /** release empties the project's slot while that task holds it. A release naming another task belongs
     * to a commit that ended elsewhere, and it does not change this badge. */
    release(projectId: string, taskID: string): void {
        if (this.slots[projectId]?.taskID !== taskID) return;
        this.remove(projectId);
    }

    /** The queue badge for one task: a status only while that task holds its project's slot. */
    statusOf(projectId: string, taskId: string): CommitQueueEntry['status'] | null {
        const entry = this.slots[projectId];
        return entry && entry.taskID === taskId ? entry.status : null;
    }
}

export const commitQueueStore = new CommitQueueStore();
