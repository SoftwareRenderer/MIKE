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
            rowsState: 'loaded',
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
                this.reconcileRows(Object.keys(fileHashes), stagedSet);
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
        this.state.loading = true;
        try {
            const result = await this._apis.getTaskDiff(this._getProjectId(), this._getTaskId(), { ...options, parsed: true });
            if (gen !== this.loadGen) return; // a full load started underneath this one and owns the state now
            if (result.diff) {
                this.updateDiffFromFiles(toDiffFiles(result.parsed_files ?? []));
                return;
            }
            this.updateDiff(result);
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
            // Rows survive a manifest re-read only while the file's own hash stands still: a moved hash
            // means the file was written again, and the held rows would show work that is no longer there.
            const unchanged = this.fileHashes[path] === entry.hash;
            const keptRows = unchanged && this.state.files[path]?.rowsState === 'loaded' ? this.state.files[path].rows : [];
            if (entry.type === 'tracked') {
                newCache[path] = {
                    path,
                    rows: keptRows,
                    rowsState: keptRows.length > 0 ? 'loaded' : 'pending',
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
                newUntracked[path] = {
                    fileSize: entry.file_size,
                    isBinary: entry.is_binary,
                    truncated: !!entry.truncated,
                    origAdded: entry.origAdded ?? entry.line_count,
                    loading: false,
                };
                newCache[path] = {
                    path,
                    rows: keptRows,
                    rowsState: keptRows.length > 0 ? 'loaded' : 'pending',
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
                this.updateDiff(result);
            }
        } catch (e) {
            this.state.files = {};
            this.state.untracked = {};
            this.fileHashes = {};
        } finally {
            this.state.loading = false;
        }
    }

    /** MAX_PARALLEL_ROW_READS bounds how many `/diff/file` reads one panel has in flight. The browser
     * serialises what it is handed, so reads for the files on screen must not queue behind ones nobody
     * has reached. No call site raises it. */
    private static readonly MAX_PARALLEL_ROW_READS = 8;

    private readsInFlight = 0;
    private readWaiters: Array<() => void> = [];

    /** acquireRowRead waits for a slot rather than dropping the read: a row the reader is looking at is
     * never answered with nothing. */
    private async acquireRowRead(): Promise<void> {
        if (this.readsInFlight < DiffCache.MAX_PARALLEL_ROW_READS) {
            this.readsInFlight++;
            return;
        }
        await new Promise<void>(resolve => this.readWaiters.push(resolve));
    }

    private releaseRowRead(): void {
        const next = this.readWaiters.shift();
        if (next) next();
        else this.readsInFlight--;
    }

    /**
     * ensureRows fills one file's rows when the panel is about to draw them. The manifest says which paths
     * changed; only the files being drawn are read. A repeat costs no request: the reveal action fires
     * again on every scroll into view.
     */
    async ensureRows(path: string, retry = false): Promise<boolean> {
        const file = this.state.files[path];
        if (!file) return false;
        if (file.rowsState === 'loading' || file.rowsState === 'loaded') return false;
        if (file.rowsState === 'failed' && !retry) return false;
        return this.state.untracked[path] ? this.loadUntrackedFile(path) : this.fetchRows(path);
    }

    /**
     * reconcileRows applies the per-file hashes of one stats frame. A file the reader is looking at is
     * re-read now; one nobody has reached is only marked pending, so the next reveal reads the new answer.
     */
    private reconcileRows(changedPaths: string[], stagedSet?: Set<string>): void {
        for (const path of changedPaths) {
            const file = this.state.files[path];
            if (!file || this.state.untracked[path]) continue;
            const wasLoaded = file.rowsState === 'loaded';
            this.patchFile(path, { rowsState: 'pending' });
            if (wasLoaded) void this.fetchRows(path, stagedSet?.has(path));
        }
    }

    /**
     * stillListed says whether the manifest on screen holds the path a read was started for. A re-read
     * replaces the whole cache, so a delete landing mid-read leaves `patchFile` drawing a dropped row back
     * from nothing — and the fs_event that dropped it is the only frame that announces a create and its
     * delete inside one watcher throttle, so nothing later corrects it.
     */
    private stillListed(path: string): boolean {
        return path in this.state.files || path in this.state.untracked;
    }

    /** fetchRows reads one tracked file's rows through the panel's bound. */
    private async fetchRows(path: string, staged?: boolean): Promise<boolean> {
        const gen = this.loadGen;
        this.patchFile(path, { rowsState: 'loading' });
        await this.acquireRowRead();
        if (gen !== this.loadGen || !this.stillListed(path)) {
            this.releaseRowRead();
            return false;
        }
        const controller = new AbortController();
        this.abortControllers[path] = controller;
        try {
            const data = await this._apis.getDiffFile(this._getProjectId(), this._getTaskId(), path, { signal: controller.signal });
            if (gen !== this.loadGen || !this.stillListed(path)) return false;
            this.applyFileRows(path, data, staged);
            return true;
        } catch (e) {
            if (isAborted(e)) return false;
            console.error(`[diff] Failed to fetch file ${path}:`, e);
            // 'failed' rather than 'pending': the panel's effect asks again the moment the state settles,
            // so a route that keeps refusing would be hammered by a file the reader never left.
            if (gen === this.loadGen && this.stillListed(path)) this.patchFile(path, { rowsState: 'failed' });
            return false;
        } finally {
            this.releaseRowRead();
            if (this.abortControllers[path] === controller) delete this.abortControllers[path];
        }
    }

    /**
     * applyFileRows writes one `/diff/file` answer over the manifest entry it belongs to. The endpoint
     * answers with one of four shapes, each recognised by length and never truthiness: an absent half
     * arrives as an empty array. The added and removed counts stay the manifest's — git's counts for the
     * whole file — so they do not move when the rows arrive under them.
     */
    private applyFileRows(path: string, data: DiffFileResponse, staged?: boolean): void {
        const existing = this.state.files[path];
        const stagedValue = staged ?? existing?.staged ?? false;
        const common = {
            isNewFile: data.isNew ?? existing?.isNewFile,
            isDeleted: data.isDeleted ?? existing?.isDeleted,
            origAdded: data.origAdded ?? existing?.origAdded,
            origRemoved: data.origRemoved ?? existing?.origRemoved,
            rowsState: 'loaded' as const,
        };
        if (data.rows?.length) {
            this.patchFile(path, {
                ...common,
                rows: this._apis.enrichRows(data.rows),
                committedRows: this.committedHalf(data),
                truncated: !!data.truncated,
                staged: stagedValue,
                ...this.sidesOf(data, 'working'),
            });
            return;
        }
        if (data.lines?.length) {
            this.patchFile(path, {
                ...common,
                rows: data.lines.map((line: string, i: number) => ({ lineNumber: i + 1, variant: 'added' as const, text: line })),
                truncated: !!data.truncated,
                staged: stagedValue,
                hasWorking: true,
            });
            return;
        }
        if (data.committedRows?.length) {
            this.patchFile(path, {
                ...common,
                rows: [],
                committedRows: this._apis.enrichRows(data.committedRows),
                truncated: false,
                ...this.sidesOf(data, 'committed'),
            });
            return;
        }
        // A binary or oversized file: the notice the panel draws comes from isBinary and fileSize, and the
        // manifest carries both. The answer is still an answer, so the file stops asking.
        this.patchFile(path, {
            ...common,
            rows: [],
            fileSize: data.fileSize ?? existing?.fileSize,
            isBinary: data.isBinary ?? existing?.isBinary,
            ...this.sidesOf(data, 'working'),
        });
    }

    /**
     * loadUntrackedFile reads one untracked file's lines. There is no patch to read, so its lines are the
     * file's own bytes and the endpoint's `full` is what lifts the line budget the manifest applied.
     */
    async loadUntrackedFile(path: string): Promise<boolean> {
        const meta = this.state.untracked[path];
        if (!meta) return false;
        const existing = this.state.files[path];
        const isTruncated = !!meta.truncated && !!existing?.rows.length;
        if (existing?.rows.length && !isTruncated) return false;
        const gen = this.loadGen;
        this.patchFile(path, { rowsState: 'loading' });
        this.setUntrackedMeta(path, { ...meta, loading: true });
        await this.acquireRowRead();
        if (gen !== this.loadGen) {
            this.releaseRowRead();
            return false;
        }
        try {
            const data = await this._apis.getDiffFile(this._getProjectId(), this._getTaskId(), path, { full: !!isTruncated });
            if (gen !== this.loadGen || !this.stillListed(path)) return false;
            this.applyFileRows(path, data);
            this.setUntrackedMeta(path, {
                ...(this.state.untracked[path] || {}),
                loading: false,
                truncated: !!data.truncated,
                fileSize: data.fileSize ?? meta.fileSize,
            });
            return true;
        } catch (e) {
            if (isAborted(e)) return false;
            console.error(`[diff] Failed to fetch untracked ${path}:`, e);
            if (gen !== this.loadGen || !this.stillListed(path)) return false;
            this.patchFile(path, { rowsState: 'failed' });
            this.setUntrackedMeta(path, { ...(this.state.untracked[path] || {}), loading: false });
            return false;
        } finally {
            this.releaseRowRead();
        }
    }

    /**
     * fetchFullManifest re-reads the whole manifest, which is how a new or removed untracked file is
     * discovered. Rows are not this call's business: a moved hash is marked pending and the next reveal
     * reads it.
     */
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
            const moved = Object.keys(result.files).filter(path => oldHashes[path] !== result.files![path].hash);
            const staged = Object.entries(result.files).filter(([, entry]) => entry.staged).map(([path]) => path);
            this.updateDiff(result);
            this.reconcileRows(moved, staged.length > 0 ? new Set(staged) : undefined);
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
        // Wake queued reads rather than dropping them: a dropped waiter never returns its slot.
        for (const wake of this.readWaiters) wake();
        this.readWaiters = [];
    }

}
