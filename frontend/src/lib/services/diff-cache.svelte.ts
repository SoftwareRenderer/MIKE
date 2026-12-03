import type { ApiDiffRow, DiffFile, DiffRow } from '$lib/types/diff';
import type { DiffStatsEntry } from '$lib/types';
import { toDiffFiles, type GitBatchResult, type TaskDiff, type TaskDiffOptions } from '$lib/api';
import { isVimSwapFile } from '$lib/utils/file-suffix';
import type { DiffFileResponse } from '$lib/types/diff';
import { isAborted } from '$lib/api/helpers';

/** UntrackedMeta holds what the manifest said about one untracked file. */
export interface UntrackedMeta {
    fileSize?: number;
    isBinary?: boolean;
    truncated?: boolean;
    origAdded?: number;
    loading?: boolean;
}

/** DiffCacheApis are the endpoint calls the cache makes, typed with the endpoint's own response types. */
interface DiffCacheApis {
    getTaskDiff: (projectId: string, taskId: string, options?: TaskDiffOptions) => Promise<TaskDiff>;
    getDiffFile: (projectId: string, taskId: string, path: string, options?: { signal?: AbortSignal; full?: boolean }) => Promise<DiffFileResponse>;
    stageTaskPaths: (projectId: string, taskId: string, paths: string[], stage: boolean) => Promise<GitBatchResult>;
    enrichRows: (rows: ApiDiffRow[]) => DiffRow[];
}

/**
 * DiffCache holds the diff panel's rows, the content hash each was fetched at, and the load
 * generation, so a stats frame re-fetches only the files whose hash moved.
 */
export class DiffCache {
    state = $state({
        files: {} as Record<string, DiffFile>,
        untracked: {} as Record<string, UntrackedMeta>,
        loading: false,
        baseRef: '' as string,
        /** Paths whose stage write has not been answered yet. */
        pending: [] as string[],
    });

    /** fileHashes records the content hash each cached file had at its last fetch, which is what a
     * stats frame is compared against. */
    fileHashes: Record<string, string> = {};

    /** loadGen counts full loadDiff() calls. A fetch that finds the generation moved writes nothing.
     */
    loadGen = 0;

    /** abortControllers holds one controller per path, so a fetch cancels the fetch it replaces. */
    abortControllers: Record<string, AbortController> = {};

    /** tracker remembers the last stats frame the panel processed, so a repeated frame changes nothing. */
    tracker = { hash: null as string | null, stagedPathsKey: '', untrackedN: 0 };

    /** refDiff is true while the panel shows a ref comparison — a done task's pinned
     * `BaseCommit..BranchTip` diff. The working-tree stats the board stream pushes describe a different
     * comparison, and `/diff/file` answers that one for these paths, so they cannot reconcile this
     * view. See processStats(). */
    private refDiff = false;

    private _apis: DiffCacheApis;
    private _getProjectId: () => string;
    private _getTaskId: () => string;

    constructor(apis: DiffCacheApis, getProjectId: () => string, getTaskId: () => string) {
        this._apis = apis;
        this._getProjectId = getProjectId;
        this._getTaskId = getTaskId;
    }

    setFile(path: string, file: DiffFile) {
        this.state.files = { ...this.state.files, [path]: file };
    }

    patchFile(path: string, patch: Partial<DiffFile>) {
        this.setFile(path, { ...(this.state.files[path] || { path }), ...patch });
    }

    async expandFile(path: string): Promise<boolean> {
        const existing = this.state.files[path];
        if (!existing) return false;
        const data = await this._apis.getDiffFile(this._getProjectId(), this._getTaskId(), path, { full: true });
        if (!data.rows?.length) return false;
        const rows = this._apis.enrichRows(data.rows);
        this.patchFile(path, {
            rows,
            added: rows.filter((r: DiffRow) => r.variant === 'added').length,
            removed: rows.filter((r: DiffRow) => r.variant === 'removed').length,
            committedRows: this.committedHalf(data),
            truncated: !!data.truncated,
            origAdded: data.origAdded ?? existing.origAdded,
            origRemoved: data.origRemoved ?? existing.origRemoved,
        });
        return true;
    }

    setUntrackedMeta(path: string, meta: UntrackedMeta) {
        this.state.untracked = { ...this.state.untracked, [path]: meta };
    }

    /**
     * reconcileDeletion answers one fs_event: a delete naming a row this panel holds means the manifest
     * on screen is one file behind, so it is re-read. Any other event, or one about a path with no row
     * here, is not this panel's business.
     *
     * A deleted file can arrive with no `task_diff_stats` behind it: a create and its delete inside one
     * worktree-watcher throttle compute as no change against the watcher's last compute, and a watcher
     * that sees no change sends nothing. The row on screen came from a manifest read, so the fs_event is
     * the only frame that says the file went away.
     */
    async reconcileDeletion(
        event: { op: 'create' | 'delete'; path: string } | null,
        options?: { headRef?: string; baseRef?: string },
    ): Promise<void> {
        if (!event || event.op !== 'delete') return;
        if (!(event.path in this.state.files || event.path in this.state.untracked)) return;
        await this.refreshManifest(options);
    }

    /** stagedPathsKey serializes a staged_paths list into one comparable string. */
    static stagedPathsKey(paths: string[] | null | undefined): string {
        return paths ? [...paths].sort().join('\n') : '';
    }

    /** applyStagedPaths writes the staged flag of every cached file, including the paths the list
     * omits. */
    applyStagedPaths(paths: string[] | null | undefined) {
        if (Object.keys(this.state.files).length === 0) return;
        const stagedSet = paths ? new Set(paths) : new Set();
        const updated: Record<string, DiffFile> = {};
        for (const [path, file] of Object.entries(this.state.files)) {
            updated[path] = { ...file, staged: stagedSet.has(path) };
        }
        this.state.files = updated;
    }

    /**
     * committedHalf returns the committed half of a fetched file, absent when the response carries none.
     *
     * "No committed half" and "a committed half with no rows" are different answers, and only the second
     * is an empty array: the committed section prefers `committedRows` to `rows`, and `[]` satisfies that
     * preference. `toDiffFiles` leaves the key out for the same reason.
     */
    private committedHalf(data: DiffFileResponse): DiffRow[] | undefined {
        return data.committedRows?.length ? this._apis.enrichRows(data.committedRows) : undefined;
    }

    /**
     * sidesOf reads the flags a `/diff/file` answer carries. The server leaves a false one out, so an
     * answer that names neither half is the comparison this call is about.
     */
    private sidesOf(data: DiffFileResponse, half: 'working' | 'committed'): Pick<DiffFile, 'hasWorking' | 'hasCommitted'> {
        if (data.hasWorking === undefined && data.hasCommitted === undefined) {
            return { hasWorking: half === 'working', hasCommitted: half === 'committed' };
        }
        return { hasWorking: !!data.hasWorking, hasCommitted: !!data.hasCommitted };
    }

    /** processStats reconciles the cache against one `diff_stats` frame from the app stream. */
    processStats(stat: DiffStatsEntry | undefined, diffLoading: boolean) {
        // A ref comparison is immutable, so the only thing a working-tree stat could reconcile here is
        // the wrong diff: the hash tracker holds path stand-ins for these files, every path would read
        // as changed, and each `/diff/file` answer is the worktree against the baseline rather than the
        // pair on screen. CardDetail reloads when the base moves, which is the only change this view
        // follows.
        if (this.refDiff) return;
        const currentHash = stat?.hash || null;
        const stagedPaths = stat?.staged_paths;
        const stagedKey = DiffCache.stagedPathsKey(stagedPaths);
        const hashChanged = currentHash !== this.tracker.hash;
        const stagedChanged = stagedKey !== this.tracker.stagedPathsKey;
        const untrackedN = stat?.untracked_n ?? 0;
        const untrackedChanged = untrackedN !== this.tracker.untrackedN;

        if (diffLoading) return;

        if (hashChanged) {
            this.tracker.hash = currentHash;
            this.tracker.untrackedN = untrackedN;
            const fileHashes = stat?.file_hashes;
            const removedFiles = stat?.removed_files || [];

            if (removedFiles.length > 0) {
                const newFiles = { ...this.state.files };
                const newUntracked = { ...this.state.untracked };
                const newHashes = { ...this.fileHashes };
                for (const path of removedFiles) {
                    delete newFiles[path];
                    delete newUntracked[path];
                    delete newHashes[path];
                }
                this.state.files = newFiles;
                this.state.untracked = newUntracked;
                this.fileHashes = newHashes;
            }

            if (!currentHash) {
                this.state.files = {};
                this.state.untracked = {};
                this.fileHashes = {};
                this.tracker.stagedPathsKey = '';
                return;
            }

            this.applyStagedPaths(stagedPaths);
            this.tracker.stagedPathsKey = stagedKey;

            // Hashes move before any fetch, so a delta that arrives later reads the same values and
            // does not fetch again.
            const oldHashes = { ...this.fileHashes };
            this.fileHashes = { ...this.fileHashes, ...fileHashes };

            if (!fileHashes || Object.keys(fileHashes).length === 0) {
                // A frame with no per-file hashes (a staging-only change, or a missed delta) says a
                // manifest moved without saying which. Only a manifest read can tell, and a panel that
                // skipped it stays stale.
                this.fetchFullManifest(oldHashes);
                return;
            }

            if (untrackedChanged) {
                this.fetchFullManifest(oldHashes);
            } else if (!diffLoading) {
                const stagedSet = stagedPaths ? new Set(stagedPaths) : undefined;
                this.fetchDeltaFiles(fileHashes, oldHashes, stagedSet);
            }
        } else if (stagedChanged) {
            this.applyStagedPaths(stagedPaths);
            this.tracker.stagedPathsKey = stagedKey;
        }
    }

    /**
     * refreshManifest reconciles with the server's current manifest, keeping the open file, the
     * checkpoint overlay and the from/to comparison. A full loadDiff() closes those, and a failed
     * refresh leaves the panel as it was.
     */
    async refreshManifest(options?: { headRef?: string; baseRef?: string }): Promise<void> {
        if (this.state.loading) return; // a full load is already under way and answers the same question
        this.refDiff = !!(options?.headRef || options?.baseRef);
        const gen = this.loadGen;
        const oldHashes = { ...this.fileHashes };
        this.state.loading = true;
        try {
            const result = await this._apis.getTaskDiff(this._getProjectId(), this._getTaskId(), { ...options, parsed: true });
            if (gen !== this.loadGen) return; // a full load started underneath this one and owns the state now
            if (result.diff) {
                this.updateDiffFromFiles(toDiffFiles(result.parsed_files ?? []));
                return;
            }
            this.updateDiff(result);
            if (result.files) await this.fetchChangedFiles(result.files, oldHashes);
        } finally {
            if (gen === this.loadGen) this.state.loading = false;
        }
    }

    /**
     * updateDiff fills the cache from a manifest response or from a raw diff string. When data.diff is
     * present — a commit-to-commit diff — the rows are already parsed and arrive in `data.files`; when
     * data.files is a manifest, the rows of each file are fetched on demand.
     */
    updateDiff(data: TaskDiff) {
        if (data.base_ref !== undefined) {
            this.state.baseRef = data.base_ref;
        }
        if (!data.files || Object.keys(data.files).length === 0) {
            this.state.files = {};
            this.state.untracked = {};
            this.fileHashes = {};
            return;
        }
        const newCache: Record<string, DiffFile> = {};
        const newUntracked: Record<string, UntrackedMeta> = {};

        for (const [path, entry] of Object.entries(data.files)) {
            if (isVimSwapFile(path) && entry.type === 'untracked') continue;
            if (entry.type === 'tracked') {
                const existing = this.state.files[path];
                newCache[path] = {
                    path,
                    rows: existing?.rows || [],
                    added: entry.added ?? 0,
                    removed: entry.removed ?? 0,
                    fileSize: entry.file_size,
                    isBinary: entry.is_binary,
                    isNewFile: entry.isNew,
                    isDeleted: entry.isDeleted,
                    truncated: !!entry.truncated,
                    origAdded: entry.origAdded,
                    origRemoved: entry.origRemoved,
                    staged: entry.staged,
                    hasWorking: entry.hasWorking,
                    hasCommitted: entry.hasCommitted,
                };
            } else if (entry.type === 'untracked') {
                const existing = this.state.files[path];
                newUntracked[path] = {
                    fileSize: entry.file_size,
                    isBinary: entry.is_binary,
                    truncated: !!entry.truncated,
                    origAdded: entry.origAdded ?? entry.line_count,
                    loading: false,
                };
                newCache[path] = {
                    path,
                    rows: existing?.rows || [],
                    added: entry.line_count ?? 0,
                    removed: 0,
                    staged: false,
                };
            }
        }
        this.state.files = newCache;
        this.state.untracked = newUntracked;
        this.tracker.untrackedN = Object.keys(newUntracked).length;
        const newHashes: Record<string, string> = {};
        for (const [path, entry] of Object.entries(data.files)) {
            newHashes[path] = entry.hash;
        }
        this.fileHashes = newHashes;
    }

    /**
     * updateDiffFromFiles fills the cache from rows the caller already parsed, which is how a done task's
     * branch-tip diff arrives.
     */
    updateDiffFromFiles(files: DiffFile[]) {
        const newCache: Record<string, DiffFile> = {};
        for (const file of files) {
            if (isVimSwapFile(file.path)) continue;
            newCache[file.path] = { ...file, staged: false };
        }
        this.state.files = newCache;
        this.state.untracked = {};
        this.tracker.untrackedN = 0;
        // The path is its own hash: a ref comparison never changes, so every later hash comparison
        // against these files reads unchanged.
        const newHashes: Record<string, string> = {};
        for (const file of Object.values(newCache)) {
            newHashes[file.path] = file.path;
        }
        this.fileHashes = newHashes;
    }

    /** loadDiff re-reads the whole diff, aborting the fetches in flight and dropping the cached rows. */
    async loadDiff(onResetState: () => void, options?: { headRef?: string; baseRef?: string }) {
        for (const controller of Object.values(this.abortControllers)) {
            controller.abort();
        }
        this.abortControllers = {};
        this.state.files = {};
        this.state.untracked = {};
        this.fileHashes = {};
        this.refDiff = !!(options?.headRef || options?.baseRef);
        this.loadGen++;
        this.tracker.hash = null;
        this.tracker.stagedPathsKey = '';
        this.tracker.untrackedN = 0;
        onResetState();
        this.state.loading = true;

        try {
            const result = await this._apis.getTaskDiff(this._getProjectId(), this._getTaskId(), { ...options, parsed: true });
            // With headRef set the answer is a commit-to-commit diff. The server already parsed it to
            // compute hashes and truncation, so that structure rides along rather than being parsed a
            // second time in the browser; toDiffFiles adds the word-level row enrichment.
            if (result.diff) {
                const files = toDiffFiles(result.parsed_files ?? []);
                this.updateDiffFromFiles(files);
            } else {
                const oldHashes = { ...this.fileHashes };
                this.updateDiff(result);
                if (result.files) {
                    await this.fetchChangedFiles(result.files, oldHashes);
                }
            }
        } catch (e) {
            this.state.files = {};
            this.state.untracked = {};
            this.fileHashes = {};
        } finally {
            this.state.loading = false;
        }
    }

    private async fetchChangedFiles(
        manifest: Record<string, { hash: string; type: string; added?: number; removed?: number; line_count?: number; file_size?: number; is_binary?: boolean; isNew?: boolean; isDeleted?: boolean; staged?: boolean; truncated?: boolean; origAdded?: number; origRemoved?: number; hasWorking?: boolean; hasCommitted?: boolean }>,
        oldHashes?: Record<string, string>,
    ) {
        const updatedDiff: Record<string, DiffFile> = {};
        const updatedUntracked: Record<string, boolean> = {};
        const removedUntracked = new Set<string>();
        const fetches: Promise<void>[] = [];

        for (const [path, entry] of Object.entries(manifest)) {
            const cachedEntry = this.state.files[path];
            const stagedMatch = cachedEntry?.staged === (entry.staged ?? false);
            if (oldHashes && oldHashes[path] === entry.hash && cachedEntry?.rows && cachedEntry.rows.length > 0 && stagedMatch) continue;

            // A file that turns tracked keeps its cached rows when every row is an addition and the
            // count matches what git reports.
            if (entry.type === 'tracked' && this.state.untracked[path] && cachedEntry?.rows && cachedEntry.rows.length > 0) {
                const cachedRows = cachedEntry.rows;
                if (cachedRows.length === (entry.added ?? 0) && cachedRows.every((r: DiffRow) => r.variant === 'added')) {
                    updatedDiff[path] = { ...cachedEntry, added: entry.added ?? 0, removed: entry.removed ?? 0, truncated: !!entry.truncated, origAdded: entry.origAdded, origRemoved: entry.origRemoved, staged: entry.staged };
                    removedUntracked.add(path);
                    continue;
                }
            }

            fetches.push((async () => {
                try {
                    const data = await this._apis.getDiffFile(this._getProjectId(), this._getTaskId(), path);
                    if (data.rows?.length) {
                        updatedDiff[path] = { path, rows: this._apis.enrichRows(data.rows), committedRows: this.committedHalf(data), added: entry.added ?? 0, removed: entry.removed ?? 0, truncated: data.truncated, origAdded: data.origAdded, origRemoved: data.origRemoved, isNewFile: data.isNew ?? entry.isNew, isDeleted: data.isDeleted ?? entry.isDeleted, staged: entry.staged, ...this.sidesOf(data, 'working') };
                    } else if (data.lines?.length) {
                        updatedDiff[path] = { path, rows: data.lines.map((line, i) => ({ lineNumber: i + 1, variant: 'added' as const, text: line })), added: data.lines.length, removed: 0, truncated: !!data.truncated, origAdded: data.origAdded, isNewFile: data.isNew ?? entry.isNew, staged: entry.staged ?? false };
                        updatedUntracked[path] = true;
                    } else if (data.committedRows?.length) {
                        // A file with only committed rows has no working-tree change.
                        updatedDiff[path] = { path, rows: [], committedRows: this._apis.enrichRows(data.committedRows), added: entry.added ?? 0, removed: entry.removed ?? 0, truncated: false, origAdded: data.origAdded, origRemoved: data.origRemoved, isNewFile: data.isNew ?? entry.isNew, isDeleted: data.isDeleted ?? entry.isDeleted, staged: false, ...this.sidesOf(data, 'committed') };
                    } else if (data.isBinary || data.fileSize) {
                        updatedDiff[path] = { path, rows: [], added: entry.added ?? 0, removed: entry.removed ?? 0, fileSize: data.fileSize ?? entry.file_size, isBinary: data.isBinary ?? entry.is_binary, isNewFile: data.isNew ?? entry.isNew, isDeleted: data.isDeleted ?? entry.isDeleted, truncated: false, staged: entry.staged, ...this.sidesOf(data, 'working') };
                        if (entry.type === 'untracked') updatedUntracked[path] = true;
                    }
                } catch (e) {
                    console.error(`[diff] Failed to fetch file ${path}:`, e);
                }
            })());
        }

        await Promise.all(fetches);
        const mergedFiles = { ...this.state.files, ...updatedDiff };
        this.state.files = mergedFiles;
        const mergedUntracked = { ...this.state.untracked };
        for (const path of removedUntracked) delete mergedUntracked[path];
        for (const path of Object.keys(updatedUntracked)) {
            mergedUntracked[path] = { ...(mergedUntracked[path] || {}), loading: false };
        }
        this.state.untracked = mergedUntracked;
    }

    /** fetchDeltaFiles fetches the paths whose hash moved, with no manifest read. */
    async fetchDeltaFiles(changedHashes: Record<string, string>, oldHashes?: Record<string, string>, stagedSet?: Set<string>) {
        const gen = this.loadGen;
        const updatedDiff: Record<string, DiffFile> = {};
        const updatedUntracked: Record<string, UntrackedMeta> = {};
        const removedUntracked = new Set<string>();
        const fetches: Promise<void>[] = [];

        for (const path of Object.keys(changedHashes)) {
            if (oldHashes && oldHashes[path] === changedHashes[path] && this.state.files[path]?.rows && this.state.files[path].rows.length > 0) continue;

            if (this.state.untracked[path] && this.state.files[path]?.rows && this.state.files[path].rows.length > 0) {
                const cachedRows = this.state.files[path].rows;
                if (cachedRows.every((r: DiffRow) => r.variant === 'added')) {
                    const existing = this.state.files[path];
                    updatedDiff[path] = { ...existing, staged: existing?.staged };
                    removedUntracked.add(path);
                    continue;
                }
            }

            if (this.abortControllers[path]) {
                this.abortControllers[path].abort();
            }
            const controller = new AbortController();
            this.abortControllers[path] = controller;

            fetches.push((async () => {
                try {
                    const existing = this.state.files[path];
                    const data = await this._apis.getDiffFile(this._getProjectId(), this._getTaskId(), path, { signal: controller.signal });
                    const isStaged = stagedSet?.has(path) ?? existing?.staged ?? false;
                    if (data.rows?.length) {
                        const rows = this._apis.enrichRows(data.rows);
                        updatedDiff[path] = { path, rows, committedRows: this.committedHalf(data), added: rows.filter((r: DiffRow) => r.variant === 'added').length, removed: rows.filter((r: DiffRow) => r.variant === 'removed').length, truncated: data.truncated, origAdded: data.origAdded, origRemoved: data.origRemoved, isNewFile: data.isNew, isDeleted: data.isDeleted, staged: isStaged, ...this.sidesOf(data, 'working') };
                    } else if (data.lines?.length) {
                        updatedDiff[path] = { path, rows: data.lines.map((line: string, i: number) => ({ lineNumber: i + 1, variant: 'added' as const, text: line })), added: data.lines.length, removed: 0, truncated: !!data.truncated, origAdded: data.origAdded, isNewFile: data.isNew, staged: isStaged };
                        updatedUntracked[path] = { ...(this.state.untracked[path] || {}), loading: false };
                    } else if (data.committedRows?.length) {
                        const cr = this._apis.enrichRows(data.committedRows);
                        updatedDiff[path] = { path, rows: [], committedRows: cr, added: cr.filter((r: DiffRow) => r.variant === 'added').length, removed: cr.filter((r: DiffRow) => r.variant === 'removed').length, truncated: false, isNewFile: data.isNew, isDeleted: data.isDeleted, staged: false, ...this.sidesOf(data, 'committed') };
                    } else if (data.isBinary || data.fileSize) {
                        updatedDiff[path] = { path, rows: [], added: existing?.added ?? 0, removed: existing?.removed ?? 0, fileSize: data.fileSize, isBinary: data.isBinary, isNewFile: data.isNew, isDeleted: data.isDeleted, truncated: false, staged: isStaged, ...this.sidesOf(data, 'working') };
                        if (this.state.untracked[path]) {
                            updatedUntracked[path] = { ...(this.state.untracked[path] || {}), loading: false, fileSize: data.fileSize };
                        }
                    }
                } catch (e) {
                    if (isAborted(e)) return;
                    console.error(`[diff] Failed to fetch file ${path}:`, e);
                }
            })());
        }

        await Promise.all(fetches);
        if (gen !== this.loadGen) return;

        const currentStaged = new Map(Object.entries(this.state.files).map(([p, f]) => [p, f.staged]));
        const mergedFiles = { ...this.state.files };
        for (const [path, file] of Object.entries(updatedDiff)) {
            const staged = currentStaged.get(path);
            mergedFiles[path] = staged !== undefined ? { ...file, staged } : file;
        }
        this.state.files = mergedFiles;

        for (const path of Object.keys(changedHashes)) {
            delete this.abortControllers[path];
        }
        const mergedUntracked = { ...this.state.untracked };
        for (const path of removedUntracked) delete mergedUntracked[path];
        for (const [path, meta] of Object.entries(updatedUntracked)) {
            mergedUntracked[path] = meta;
        }
        this.state.untracked = mergedUntracked;
    }

    /** fetchFullManifest re-reads the whole manifest, which is how a new or removed untracked file is
     * discovered. */
    private async fetchFullManifest(oldHashes: Record<string, string>) {
        const gen = this.loadGen;
        try {
            const result = await this._apis.getTaskDiff(this._getProjectId(), this._getTaskId());
            if (gen !== this.loadGen) return;
            if (!result.files || Object.keys(result.files).length === 0) {
                this.state.files = {};
                this.state.untracked = {};
                this.fileHashes = {};
                return;
            }
            // The manifest is merged with delta semantics: a tracked file whose hash did not move keeps
            // its rows, and an untracked file is always processed because it may be new.
            const updatedDiff: Record<string, DiffFile> = {};
            const updatedUntracked: Record<string, UntrackedMeta> = {};
            const manifestPaths = new Set(Object.keys(result.files));
            const fetches: Promise<void>[] = [];

            for (const [path, entry] of Object.entries(result.files)) {
                if (entry.type === 'tracked' && oldHashes[path] === entry.hash) {
                    const cached = this.state.files[path];
                    if (cached?.rows && cached.rows.length > 0 && cached.staged === (entry.staged ?? false)) {
                        continue;
                    }
                }


                fetches.push((async () => {
                    try {
                        const data = await this._apis.getDiffFile(this._getProjectId(), this._getTaskId(), path);
                        const isStaged = entry.staged ?? false;
                        if (data.rows?.length) {
                            const rows = this._apis.enrichRows(data.rows);
                            updatedDiff[path] = { path, rows, committedRows: this.committedHalf(data), added: entry.added ?? 0, removed: entry.removed ?? 0, truncated: data.truncated, origAdded: entry.origAdded, origRemoved: entry.origRemoved, isNewFile: data.isNew ?? entry.isNew, isDeleted: data.isDeleted ?? entry.isDeleted, staged: isStaged, ...this.sidesOf(data, 'working') };
                        } else if (data.lines?.length) {
                            updatedDiff[path] = { path, rows: data.lines.map((line: string, i: number) => ({ lineNumber: i + 1, variant: 'added' as const, text: line })), added: data.lines.length, removed: 0, truncated: !!data.truncated, origAdded: entry.origAdded, isNewFile: data.isNew ?? entry.isNew, staged: isStaged };
                            updatedUntracked[path] = { fileSize: entry.file_size, isBinary: entry.is_binary, truncated: !!entry.truncated, origAdded: entry.origAdded ?? entry.line_count, loading: false };
                        } else if (data.committedRows?.length) {
                            updatedDiff[path] = { path, rows: [], committedRows: this._apis.enrichRows(data.committedRows), added: entry.added ?? 0, removed: entry.removed ?? 0, truncated: false, origAdded: entry.origAdded, origRemoved: entry.origRemoved, isNewFile: data.isNew ?? entry.isNew, isDeleted: data.isDeleted ?? entry.isDeleted, staged: false, ...this.sidesOf(data, 'committed') };
                        } else if (data.isBinary || data.fileSize) {
                            updatedDiff[path] = { path, rows: [], added: entry.added ?? 0, removed: entry.removed ?? 0, fileSize: data.fileSize ?? entry.file_size, isBinary: data.isBinary ?? entry.is_binary, isNewFile: data.isNew ?? entry.isNew, isDeleted: data.isDeleted ?? entry.isDeleted, truncated: false, staged: isStaged, ...this.sidesOf(data, 'working') };
                            if (entry.type === 'untracked') {
                                updatedUntracked[path] = { fileSize: data.fileSize ?? entry.file_size, isBinary: data.isBinary ?? entry.is_binary, truncated: false, origAdded: 0, loading: false };
                            }
                        }
                    } catch (e) {
                        console.error(`[diff] Failed to fetch file ${path}:`, e);
                    }
                })());
            }

            await Promise.all(fetches);
            if (gen !== this.loadGen) return;

            const mergedFiles = { ...this.state.files };
            for (const path of Object.keys(mergedFiles)) {
                if (!manifestPaths.has(path) && !this.state.untracked[path]) {
                    delete mergedFiles[path];
                }
            }
            for (const [path, file] of Object.entries(updatedDiff)) {
                mergedFiles[path] = file;
            }
            this.state.files = mergedFiles;

            // An untracked record goes when its file is gone or has turned tracked, so a staged
            // untracked file does not stay in the Unstaged section after a diff_stats broadcast.
            const mergedUntracked = { ...this.state.untracked };
            for (const path of Object.keys(mergedUntracked)) {
                const entry = result.files[path];
                if (!entry || entry.type !== 'untracked') {
                    delete mergedUntracked[path];
                }
            }
            for (const [path, meta] of Object.entries(updatedUntracked)) {
                mergedUntracked[path] = meta;
            }
            this.state.untracked = mergedUntracked;

            const newHashes = { ...this.fileHashes };
            for (const [path, entry] of Object.entries(result.files)) {
                if (entry.type === 'tracked') {
                    newHashes[path] = entry.hash;
                }
            }
            this.fileHashes = newHashes;
        } catch (e) {
            console.error('[diff] Failed to fetch full manifest:', e);
        }
    }

    /**
     * stagePaths stages or unstages every path given in one request, and reports what git answered. A
     * path moves section only when the answer says it did, so `state.pending` is what the caller shows
     * meanwhile; an untracked path has no cached entry, so it arrives with the diff reload that follows.
     */
    async stagePaths(paths: string[], stage: boolean): Promise<GitBatchResult | null> {
        const wanted = paths.filter(path => !this.state.pending.includes(path));
        if (wanted.length === 0) return null;
        this.state.pending = [...this.state.pending, ...wanted];
        try {
            const answer = await this._apis.stageTaskPaths(this._getProjectId(), this._getTaskId(), wanted, stage);
            for (const path of answer.applied) {
                if (this.state.files[path]) {
                    this.patchFile(path, { staged: stage });
                }
            }
            return answer;
        } finally {
            this.state.pending = this.state.pending.filter(path => !wanted.includes(path));
        }
    }

    /** stageAll stages every tracked file the index does not hold yet. */
    stageAll(): Promise<GitBatchResult | null> {
        return this.stagePaths(Object.keys(this.state.files).filter(path => !this.state.files[path].staged), true);
    }

    /** unstageAll unstages every tracked file the index holds. */
    unstageAll(): Promise<GitBatchResult | null> {
        return this.stagePaths(Object.keys(this.state.files).filter(path => this.state.files[path].staged), false);
    }

    /** reset drops every cached file and the tracker; the panel calls it when the task changes. */
    reset() {
        this.tracker.hash = null;
        this.tracker.stagedPathsKey = '';
        this.state.files = {};
        this.state.untracked = {};
        this.state.pending = [];
        this.state.baseRef = '';
        this.fileHashes = {};
        this.refDiff = false;
    }

}
