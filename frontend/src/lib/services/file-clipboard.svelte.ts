/**
 * The Explorer's clipboard: one clip for the app, because a person copies in one project's listing and
 * pastes in another's, and the two are never on screen together.
 *
 * It holds paths and their tree, never bytes; the server jails each side to its own scope
 * (`docs/api-contract.md → The Explorer's file routes act on the host bytes`). Nothing is persisted — a
 * path outlives neither its task's worktree nor its project's folder.
 */
import type { FsOpsScope } from '$lib/api/fs-ops';

interface FileClipboardEntry {
    mode: 'copy' | 'cut';
    paths: string[];
    scope: FsOpsScope;
}

class FileClipboard {
    private entry = $state.raw<FileClipboardEntry | null>(null);

    get empty(): boolean {
        return this.entry === null;
    }
    get mode(): 'copy' | 'cut' | null {
        return this.entry?.mode ?? null;
    }
    get paths(): string[] {
        return this.entry?.paths ?? [];
    }
    get scope(): FsOpsScope | null {
        return this.entry?.scope ?? null;
    }

    set(mode: 'copy' | 'cut', paths: string[], scope: FsOpsScope): void {
        this.entry = paths.length === 0 ? null : { mode, paths: [...paths], scope };
    }

    clear(): void {
        this.entry = null;
    }

    /** belongsTo says whether the rows came from `scope`: cut rows are greyed only in the tree they were
     * taken from. */
    belongsTo(scope: FsOpsScope): boolean {
        const entry = this.entry;
        if (!entry) return false;
        return entry.scope.projectId === scope.projectId && !!entry.scope.taskId === !!scope.taskId
            && (!scope.taskId || entry.scope.taskId === scope.taskId);
    }
}

export const fileClipboard = new FileClipboard();
