/**
 * Forget explorer state when a live board reading moves a task into Done. The board observes moves made
 * by any client; deletion reconciliation lives in `task-deletion`. `docs/reconnection.md` owns the rules.
 */
import type { Task } from '$lib/types';
import { forgetTaskExplorer } from '$lib/storage';
import { openExplorerPaths } from '$lib/services/explorer-core.svelte';
import { appStore } from '$lib/stores';

const DONE = 'done';

/** Two readings of one project's board that say the same tasks hold the same statuses. */
function sameReading(held: Map<string, string> | undefined, next: Map<string, string>): boolean {
    return held !== undefined
        && held.size === next.size
        && [...next].every(([taskId, status]) => held.get(taskId) === status);
}

class ExplorerRecords {
    /** Per project, the status every task held at the last judgement: a board that says the same thing asks
     *  nothing of IndexedDB again. */
    private seen = new Map<string, Map<string, string>>();

    observeBoard(projectId: string, tasks: readonly Task[]): void {
        const statuses = new Map(tasks.map(t => [t.id, t.status]));
        const previous = this.seen.get(projectId);
        if (sameReading(previous, statuses)) return;
        this.seen.set(projectId, statuses);

        // A buffer under a mounted editor is being typed in, whoever the task is.
        const options = { workspaceDir: appStore.config?.workspace_dir || '', heldPaths: openExplorerPaths() };
        // The first reading only seeds the ledger. Later moves into Done forget, so files opened while Done
        // survive later board readings.
        if (previous) {
            for (const [taskId, status] of statuses) {
                if (status === DONE && previous.get(taskId) !== DONE) {
                    void forgetTaskExplorer(projectId, taskId, options);
                }
            }
        }
    }

    /** reset forgets every ledger, for the tests, which boot the module more than once per instance. */
    reset(): void {
        this.seen.clear();
    }
}

export const explorerRecords = new ExplorerRecords();
