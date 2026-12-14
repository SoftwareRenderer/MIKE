import type { GitLogResponse, GitRemoteInfo, TaskCommit } from '../types';
import type { ApiDiffRow, DiffBlock, DiffFile, DiffFileResponse, DiffManifest } from '../types/diff';
import { enrichRowsWithInlineSegments } from '../utils/diff-parser';
import { hasAnythingToShow } from '../utils/diff-base';
import { API_BASE, apiFetch, apiError } from './helpers';
import { setBoardCache, getBoardCache, diffCacheKey, doneDiffCacheKey } from '../storage';
import { markCached, isDisconnectedError } from './cache';
import { t } from '$lib/i18n';


/** getGitLogFull reads commit detail — hash, parents, date, branches — for one branch, path or
 *  window when the caller names one. */
export async function getGitLogFull(projectId: string, options?: { branch?: string; limit?: number; offset?: number; path?: string }): Promise<GitLogResponse> {
    const params = new URLSearchParams({ full: '1' });
    if (options?.branch) params.set('branch', options.branch);
    if (options?.limit != null) params.set('limit', String(options.limit));
    if (options?.offset != null) params.set('offset', String(options.offset));
    if (options?.path) params.set('path', options.path);
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/log?${params}`);
    if (!res.ok) throw await apiError(res, t('api.fetchGitLog'));
    return res.json();
}


/**
 * ParsedDiffFile is a file as the server parsed it. The field names are backend/git.TrackedDiffFile's JSON tags, which
 * are the same names the task-diff manifest already uses — note `isNew` on the wire vs the client's
 * `DiffFile.isNewFile`, a mapping diff-cache.svelte.ts already performs.
 */
export interface ParsedDiffFile {
    path: string;
    origPath?: string;
    rows?: ApiDiffRow[];
    committedRows?: ApiDiffRow[];
    added: number;
    removed: number;
    fileSize?: number;
    isBinary?: boolean;
    isNew?: boolean;
    isDeleted?: boolean;
    truncated?: boolean;
    origAdded?: number;
    origRemoved?: number;
    hasWorking?: boolean;
    hasCommitted?: boolean;
}

/**
 * toDiffFiles turns server-parsed entries into the DiffFile list the diff components bind to.
 * Two view-only steps belong here and nowhere else: the display filter (`hasAnythingToShow` in
 * utils/diff-base), and word-level inline segments, which need the `diff` package and pair a
 * removed row with the added row that replaced it. Parsing is the server's; presenting stays
 * here.
 */
export function toDiffFiles(parsed: ParsedDiffFile[]): DiffFile[] {
    return parsed
        .map((f): DiffFile => ({
            path: f.path,
            origPath: f.origPath,
            rows: (f.rows ?? []) as unknown as DiffFile['rows'],
            committedRows: f.committedRows ? (f.committedRows as unknown as DiffFile['rows']) : undefined,
            added: f.added ?? 0,
            removed: f.removed ?? 0,
            fileSize: f.fileSize,
            isBinary: f.isBinary,
            isNewFile: f.isNew,
            isDeleted: f.isDeleted,
            truncated: f.truncated,
            origAdded: f.origAdded,
            origRemoved: f.origRemoved,
            hasWorking: f.hasWorking,
            hasCommitted: f.hasCommitted,
        }))
        .filter(f => hasAnythingToShow(f))
        .map(f => ({ ...f, rows: enrichRowsWithInlineSegments(f.rows as unknown as ApiDiffRow[]) as unknown as DiffFile['rows'] }));
}

/** getProjectDiffFiles fetches a project diff. The route answers `git.ParseUnifiedDiff`'s output unconditionally. */
export async function getProjectDiffFiles(projectId: string, options?: { base?: string; head?: string; cached?: boolean }): Promise<DiffFile[]> {
    const params = new URLSearchParams();
    if (options?.base) params.set('base', options.base);
    if (options?.head) params.set('head', options.head);
    if (options?.cached) params.set('cached', '1');
    const query = params.toString();
    const url = `${API_BASE}/projects/${projectId}/git/diff${query ? `?${query}` : ''}`;
    const res = await apiFetch(url);
    if (!res.ok) throw await apiError(res, t('api.fetchProjectDiff'));
    return toDiffFiles(await res.json());
}

/** getCommitDiffFiles fetches the diff between two commits, already parsed by the server. */
export async function getCommitDiffFiles(projectId: string, baseHash: string, headHash: string): Promise<DiffFile[]> {
    return getProjectDiffFiles(projectId, { base: baseHash, head: headHash });
}

/** BranchRef is one row of the branch route: a short ref, the worktree holding it, and the task behind it. */
interface BranchRef {
    name: string;
    /** The route omits an empty holder, so a ref this checkout may take carries no `worktree` key at all. */
    worktree?: string;
    /** task_id names the task whose worktree holds this ref. */
    task_id?: string;
}

/** getGitBranches returns every ref the server calls a branch, remote-tracking refs and the detached `HEAD`
 * line included. */
async function getGitBranches(projectId: string): Promise<BranchRef[]> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/branches`);
    if (!res.ok) throw await apiError(res, t('api.fetchBranches'));
    return res.json();
}

/** isLocalRef tells whether a row is a branch of this repository. A remote-tracking ref arrives
 *  already shortened to `origin/x`, which is the shape a local `feature/x` has, so the prefix is
 *  the only thing that tells the two apart. */
function isLocalRef(ref: BranchRef): boolean {
    return !ref.name.startsWith('origin/') && ref.name !== 'HEAD';
}

/** getLocalBranches returns the branches a person may be offered: the local ones, in the server's order. */
export async function getLocalBranches(projectId: string): Promise<string[]> {
    const all = await getGitBranches(projectId);
    return all.filter(isLocalRef).map(b => b.name);
}

/**
 * getSwitchableBranches returns what the project explorer may offer as a switch, plus the refs it withheld
 * because another worktree holds them and the task behind each of those.
 */
export async function getSwitchableBranches(projectId: string): Promise<{
    branches: string[];
    held: HeldBranch[];
    withheld: number;
}> {
    const all = await getGitBranches(projectId);
    const branches: string[] = [];
    const held: HeldBranch[] = [];
    let withheld = 0;
    for (const ref of all) {
        if (!isLocalRef(ref)) continue;
        if (!ref.worktree) {
            branches.push(ref.name);
            continue;
        }
        withheld++;
        if (ref.task_id) held.push({ name: ref.name, taskId: ref.task_id });
    }
    return { branches, held, withheld };
}

/** HeldBranch is a ref a task's worktree holds; the row for it links to that task. */
export interface HeldBranch {
    name: string;
    taskId: string;
}

/** checkoutBranch checks out a branch in a project's worktree. */
export async function checkoutBranch(projectId: string, branch: string): Promise<{ branch: string }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/checkout`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ branch }),
    });
    if (!res.ok) throw await apiError(res, t('api.checkoutBranch'));
    return res.json();
}

/** getGitStatus answers the project's raw `git status --porcelain` text, the head, and the author
 *  identity from the project's git config. `ahead` and `behind` count against the upstream's
 *  remote-tracking ref, so `fetchProjectRemote()` moves them, not the remote moving. */
export async function getGitStatus(projectId: string): Promise<{ clean: boolean; status: string; head: string; authorName: string; authorEmail: string; ahead: number; behind: number }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/status`);
    if (!res.ok) throw await apiError(res, t('api.fetchGitStatus'));
    return res.json();
}


/** getProjectGitAuthor answers the identity a commit in this project is authored as. The server
 *  layers it (`git.ProjectAuthorIdentity`), so what this answers is what a commit carries. An
 *  empty half means nothing anywhere names one. */
export async function getProjectGitAuthor(projectId: string): Promise<{ authorName: string; authorEmail: string }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git-author`);
    if (!res.ok) throw await apiError(res, t('api.fetchGitAuthor'));
    return res.json();
}

/** getProjectGitRemote answers which repository the project's `origin` points at, with any credential the
 *  person wrote into the address left out. */
export async function getProjectGitRemote(projectId: string): Promise<GitRemoteInfo> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/remote`);
    if (!res.ok) throw await apiError(res, t('api.fetchGitRemote'));
    return res.json();
}

/** getProjectDiffFile reads one file of the project repo, tracked or untracked. `meta` asks for
 *  only line_count, file_size and isBinary; otherwise the answer carries the patch and the file's
 *  lines. */
export async function getProjectDiffFile(projectId: string, path: string, options?: { meta?: boolean }): Promise<{ diff?: string; lines?: string[]; line_count?: number; file_size?: number; isBinary?: boolean }> {
    const params = new URLSearchParams({ path });
    if (options?.meta) params.set('meta', '1');
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/diff/file?${params}`);
    if (!res.ok) throw await apiError(res, t('api.fetchFile'));
    return res.json();
}

/**
 * GitBatchResult is what a batch git write answers: the paths that landed, and the ones it
 * refused, each with MIKE's own sentence. A batch that refused some paths is still an HTTP
 * success — docs/git-operations.md → A git write names every path it moved.
 */
export interface GitBatchResult {
    status: string;
    action: string;
    applied: string[];
    failed: { path: string; error: string }[];
}

/** stageProjectPaths stages or unstages every named file in the project repo. */
export async function stageProjectPaths(projectId: string, paths: string[], stage: boolean): Promise<GitBatchResult> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/stage`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ paths, stage }),
    });
    if (!res.ok) throw await apiError(res, stage ? t('api.stageFile') : t('api.unstageFile'));
    return res.json();
}

/** discardProjectPaths discards every named file's changes in the project repo: back to HEAD, or removed when HEAD never held it. */
export async function discardProjectPaths(projectId: string, paths: string[]): Promise<GitBatchResult> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/discard`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ paths }),
    });
    if (!res.ok) throw await apiError(res, t('api.discardFile'));
    return res.json();
}

/**
 * RevertBlocksRequest names the runs of one file to take back to HEAD. A run is named by its spans only,
 * never by its text — see `DiffBlock` — and the server matches them against the patch it reads itself.
 */
interface RevertBlocksRequest {
    path: string;
    /** Which half of the file's change the run was drawn in. The write lands on HEAD either way. */
    staged: boolean;
    blocks: DiffBlock[];
}

/** RevertResult is a batch git write's answer plus the token its Undo is held under. An absent token means
 *  the server offered no Undo, and the revert stands alone. */
export interface RevertResult extends GitBatchResult {
    undo_token?: string;
}

/** revertProjectBlocks writes one file's named runs back to HEAD in the index and on disk. Never queued:
 *  a replay would be judged against a tree the first one already moved. */
export async function revertProjectBlocks(projectId: string, req: RevertBlocksRequest): Promise<RevertResult> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/revert-blocks`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(req),
    });
    if (!res.ok) throw await apiError(res, t('api.revertBlock'));
    return res.json();
}

/** revertProjectUndo puts back the lines one revert took, spending the token it answered with. */
export async function revertProjectUndo(projectId: string, token: string): Promise<GitBatchResult> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/revert-blocks/undo`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ token }),
    });
    if (!res.ok) throw await apiError(res, t('api.undoRevert'));
    return res.json();
}

/** commitProject commits staged changes in the project repo. */
export async function commitProject(projectId: string, message: string): Promise<{ status: string }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/commit`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ message }),
    });
    if (!res.ok) throw await apiError(res, t('api.commit'));
    return res.json();
}

/** fetchProjectRemote moves the project's remote-tracking refs to what the remote holds now and answer with the ahead/behind
 * pair counted after it; `ok: false` means that pair is worth nothing. Never queued — a replay reports a
 * remote that has moved on. */
export async function fetchProjectRemote(projectId: string): Promise<{ ok: boolean; ahead: number; behind: number }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/fetch`, { method: 'POST' });
    if (!res.ok) throw await apiError(res, t('api.fetchFromRemote'));
    return res.json();
}

/** pullProject pulls from the remote in the project repo. */
export async function pullProject(projectId: string): Promise<{ status: string }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/pull`, { method: 'POST' });
    if (!res.ok) throw await apiError(res, t('api.pull'));
    return res.json();
}

/** pushProject pushes to the remote in the project repo. */
export async function pushProject(projectId: string): Promise<{ status: string }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/git/push`, { method: 'POST' });
    if (!res.ok) throw await apiError(res, t('api.push'));
    return res.json();
}

/**
 * SubmoduleState is one gitlink a commit names, as the person's own checkout holds it. The field names are
 * `backend/git.SubmoduleState`'s JSON tags, and both the card's notice and the task's refusal are built from
 * that one row.
 */
export interface SubmoduleState {
    path: string;
    /** The redacted address MIKE would contact, empty where none is recorded for the path. */
    url: string;
    populated: boolean;
    /** MIKE's own sentence for what is wrong, and for why a fetch would not bring it down either. */
    note: string;
}

/** getTaskSubmodules answers the submodules the task's own commit names, and whether the person's checkout holds each one. Read-only:
 * nothing here reaches the network. */
export async function getTaskSubmodules(projectId: string, taskId: string): Promise<SubmoduleState[]> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/submodules`);
    if (!res.ok) throw await apiError(res, t('api.fetchSubmodules'));
    const body = await res.json();
    return (body.submodules ?? []) as SubmoduleState[];
}

/** SubmoduleInitResult is what one click of "Initialize submodules" did: what came down, what git said about it, and what is still
 * missing afterwards. */
export interface SubmoduleInitResult {
    populated: string[];
    reported: string[];
    missing: SubmoduleState[];
}

/** initProjectSubmodules fetches every submodule the project's commit records into the person's own checkout. Never queued: it is a
 * fetch, and a replay would ask the network again for a state the answer already reported. */
export async function initProjectSubmodules(projectId: string): Promise<SubmoduleInitResult> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/submodules/init`, { method: 'POST' });
    if (!res.ok) throw await apiError(res, t('api.initSubmodules'));
    const body = await res.json();
    return {
        populated: (body.populated ?? []) as string[],
        reported: (body.reported ?? []) as string[],
        missing: (body.missing ?? []) as SubmoduleState[],
    };
}


/**
 * TaskDiff is what `/tasks/{id}/diff` answers: the manifest plus, for the calls that asked for it, the patch text and
 * the server's own parse of it.
 */
export interface TaskDiff extends DiffManifest {
    /** The patch text, present when the caller asked for the diff itself rather than the manifest. */
    diff?: string;
    untracked?: Array<{ path: string; diff: string; file_size?: number; truncated?: boolean; orig_added?: number; lines?: string[]; line_count?: number }>;
    truncated_files?: string[];
    original_file_stats?: Record<string, { added: number; removed: number }>;
    /** Present only for ?parsed=1 — the same diff the server already parsed, per file. Named apart from
     * `files` above because that key is the manifest's keyed hash map. */
    parsed_files?: ParsedDiffFile[];
}

/** TaskDiffOptions is how a caller narrows `/diff`: which two refs to compare, whether to send full file content, and
 * whether the server hands back the diff it already parsed. */
export interface TaskDiffOptions {
    headRef?: string;
    baseRef?: string;
    full?: boolean;
    parsed?: boolean;
}

/**
 * getTaskDiff reads a task's diff. A head and base ref pair and full file content are optional.
 * Only the current worktree diff — no head and no base ref — is cached, so it stays viewable when
 * the server cannot be reached.
 */
export async function getTaskDiff(projectId: string, taskId: string, options?: TaskDiffOptions): Promise<TaskDiff> {
    const params = new URLSearchParams();
    if (options?.headRef) params.set('head', options.headRef);
    if (options?.baseRef) params.set('base', options.baseRef);
    if (options?.full) params.set('full', '1');
    if (options?.parsed) params.set('parsed', '1');
    const url = params.toString() ? `${API_BASE}/projects/${projectId}/tasks/${taskId}/diff?${params}` : `${API_BASE}/projects/${projectId}/tasks/${taskId}/diff`;
    // Cacheability is the ref shape, never the parsed flag: the diff panel sends parsed=1 on every load.
    const isCurrentDiff = !options?.headRef && !options?.baseRef;
    // The canonical done-task diff (pinned BaseCommit..BranchTip, asked for by head ref only) is
    // immutable: it is served from IndexedDB when this browser holds it, and stored after the
    // first fetch. A checkpoint diff and a custom-base comparison share the headRef param but
    // are not the canonical done diff, so they bypass this cache.
    const isDoneDiff = !!options?.headRef && !options?.baseRef && !options?.full;
    // A stored body that carries only patch text is a miss for a parsed request: it renders empty.
    const usableCached = (cached: TaskDiff | null): cached is TaskDiff =>
        !!cached && (!options?.parsed || !!cached.parsed_files);
    if (isDoneDiff) {
        const cached = await getBoardCache<TaskDiff>(doneDiffCacheKey(projectId, taskId, options!.headRef!));
        if (usableCached(cached)) return markCached(cached);
    }
    try {
        const res = await apiFetch(url);
        if (!res.ok) throw await apiError(res, t('api.fetchDiff'));
        const data = await res.json();
        // Only the current worktree diff is stored, and a write that fails costs nothing here.
        if (isCurrentDiff) {
            setBoardCache(diffCacheKey(projectId, taskId), data).catch(() => {});
        }
        if (isDoneDiff) {
            setBoardCache(doneDiffCacheKey(projectId, taskId, options!.headRef!), data).catch(() => {});
        }
        return data;
    } catch (e) {
        if (isCurrentDiff && isDisconnectedError(e)) {
            const cached = await getBoardCache<TaskDiff>(diffCacheKey(projectId, taskId));
            if (cached) return markCached(cached);
        }
        // Unlike the live worktree diff, this one is immutable: a stored copy is right whatever failed.
        if (isDoneDiff) {
            const cached = await getBoardCache<TaskDiff>(doneDiffCacheKey(projectId, taskId, options!.headRef!));
            if (usableCached(cached)) return markCached(cached);
        }
        throw e;
    }
}

/** getTaskCommits reads the task's base commit and every commit its branch made. */
export async function getTaskCommits(projectId: string, taskId: string): Promise<{ base_commit?: TaskCommit; commits: TaskCommit[] }> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/commits`);
    if (!res.ok) throw await apiError(res, t('api.fetchCommits'));
    return res.json();
}

/** getDiffFile reads the content of a single file (tracked or untracked) from the cached diff. With `headRef` the answer
 * is that file between `headRef` and `baseRef` (default: the task's diff baseline) — the comparison a
 * checkpoint panel shows, not the working tree. */
export async function getDiffFile(projectId: string, taskId: string, path: string, options?: { full?: boolean; signal?: AbortSignal; headRef?: string; baseRef?: string }): Promise<DiffFileResponse> {
    const params = new URLSearchParams({ path });
    if (options?.full) params.set('full', '1');
    if (options?.headRef) params.set('head', options.headRef);
    if (options?.baseRef) params.set('base', options.baseRef);
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/diff/file?${params}`, { signal: options?.signal });
    if (!res.ok) throw await apiError(res, t('api.fetchFileContent'));
    return res.json();
}

/** stageTaskPaths stages or unstages every named file in the task's worktree. */
export async function stageTaskPaths(projectId: string, taskId: string, paths: string[], stage: boolean): Promise<GitBatchResult> {
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/diff/stage`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ paths, stage }),
    });
    if (!res.ok) throw await apiError(res, stage ? t('api.stageFile') : t('api.unstageFile'));
    return res.json();
}


/** getTaskGitLog reads a task's worktree branch log with the same detail as the project route. */
export async function getTaskGitLog(projectId: string, taskId: string, options?: { branch?: string; limit?: number; offset?: number }): Promise<GitLogResponse> {
    const params = new URLSearchParams({ full: '1' });
    if (options?.branch) params.set('branch', options.branch);
    if (options?.limit != null) params.set('limit', String(options.limit));
    if (options?.offset != null) params.set('offset', String(options.offset));
    const res = await apiFetch(`${API_BASE}/projects/${projectId}/tasks/${taskId}/git/log?${params}`);
    if (!res.ok) throw await apiError(res, t('api.fetchTaskGitLog'));
    return res.json();
}


/**
 * getTaskCommitDiffFiles reads the diff for one commit of a task's log, already parsed by the
 * server. `?parsed=1` asks for it, and `parsed_files` is the only reading of the body: the route
 * answers a JSON TaskDiff, and patch text handed to a browser parser yields zero files. The
 * server's `git.ParseUnifiedDiff` is the product's only diff grammar.
 */
export async function getTaskCommitDiffFiles(projectId: string, taskId: string, baseHash: string, headHash: string): Promise<DiffFile[]> {
    const body = await getTaskDiff(projectId, taskId, { baseRef: baseHash, headRef: headHash, parsed: true });
    return toDiffFiles(body.parsed_files ?? []);
}
