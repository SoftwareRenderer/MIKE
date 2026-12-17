import { describe, it, expect, vi } from 'vitest';
import { DiffCache, diffFilesFromManifest } from '$lib/services/diff-cache.svelte';
import { hasCommittedChanges, hasWorkingChanges } from '$lib/utils/diff-base';
import type { GitBatchResult, TaskDiff } from '$lib/api';
import type { DiffRow } from '$lib/types/diff';
import { ConnectionFailure, RequestAborted } from '$lib/api/helpers';

type DiffCacheApis = ConstructorParameters<typeof DiffCache>[0];

function makeApis(overrides: Partial<DiffCacheApis> = {}): DiffCacheApis {
    return {
        getTaskDiff: vi.fn(async () => ({ files: {} })),
        getDiffFile: vi.fn(async () => ({ rows: [] })),
        stageTaskPaths: vi.fn(async () => ({ status: 'ok', action: 'staged', applied: [] as string[], failed: [] as { path: string; error: string }[] })),
        enrichRows: (rows) => rows as DiffRow[],
        ...overrides,
    };
}

describe('DiffCache', () => {
    it('starts with empty state', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        expect(cache.state.files).toEqual({});
        expect(cache.state.untracked).toEqual({});
        expect(cache.state.loading).toBe(false);
    });

    it('loads a headRef diff from the server-parsed files, not the patch text', async () => {
        // The commit-to-commit branch consumes parsed_files, so the shape the server sends is what lands in
        // state, including the isNew -> isNewFile rename. The hidden-swap-file skip is updateDiffFromFiles' own,
        // not this caller's.
        const apis = makeApis({
            getTaskDiff: vi.fn(async () => ({
                diff: 'diff --git a/a.ts b/a.ts\nnew file mode 100644\n+one\n',
                parsed_files: [
                    { path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'one' }], added: 1, removed: 0, isNew: true },
                    { path: 'dir/.notes.txt.swp', rows: [{ lineNumber: 1, variant: 'added', text: 'x' }], added: 1, removed: 0 },
                    { path: 'mode-only.txt', rows: [], added: 0, removed: 0 },
                ],
            })),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        await cache.loadDiff(() => {}, { headRef: 'a'.repeat(40) });

        expect(Object.keys(cache.state.files).sort()).toEqual(['a.ts']);
        expect(cache.state.files['a.ts'].added).toBe(1);
        expect(cache.state.files['a.ts'].isNewFile).toBe(true);
    });

    it('lists a move a ref comparison carries with no rows at all', async () => {
        // A done task's comparison says a file moved and shows nothing else, so a filter that demands
        // rows would drop the change.
        const apis = makeApis({
            getTaskDiff: vi.fn(async () => ({
                diff: 'diff --git a/notes.md b/docs/notes.md\nsimilarity index 100%\nrename from notes.md\nrename to docs/notes.md\n',
                parsed_files: [
                    { path: 'docs/notes.md', rows: [], added: 0, removed: 0, origPath: 'notes.md', hasCommitted: true },
                ],
            })),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        await cache.loadDiff(() => {}, { headRef: 'b'.repeat(40) });

        expect(cache.state.files['docs/notes.md']?.origPath).toBe('notes.md');
    });

    it('updateDiff populates files from manifest', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.updateDiff({
            files: {
                'src/main.ts': { hash: 'abc', type: 'tracked', added: 5, removed: 2, staged: false },
            },
        });
        expect(cache.state.files['src/main.ts'].added).toBe(5);
        expect(cache.state.files['src/main.ts'].removed).toBe(2);
        expect(cache.fileHashes['src/main.ts']).toBe('abc');
    });

    it('updateDiff keeps both names of a tracked file the diff moved', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.updateDiff({
            files: {
                'docs/notes.md': { hash: 'h', type: 'tracked', added: 0, removed: 0, origPath: 'notes.md', hasWorking: true, staged: true },
            },
        });
        expect(cache.state.files['docs/notes.md'].origPath).toBe('notes.md');
    });

    it('a read of one moved file keeps where it came from', async () => {
        const apis = makeApis({ getDiffFile: vi.fn(async () => ({ rows: [], origPath: 'notes.md', hasWorking: true })) });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        cache.updateDiff({
            files: { 'docs/notes.md': { hash: 'h', type: 'tracked', added: 0, removed: 0, hasWorking: true } },
        });
        await cache.ensureRows('docs/notes.md');
        expect(cache.state.files['docs/notes.md'].origPath).toBe('notes.md');
    });

    it('updateDiff clears cache on empty manifest', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.updateDiff({
            files: {
                'src/main.ts': { hash: 'abc', type: 'tracked', added: 5, removed: 2, staged: false },
            },
        });
        cache.updateDiff({});
        expect(cache.state.files).toEqual({});
        expect(cache.fileHashes).toEqual({});
    });

    it('applyStagedPaths drops an untracked entry for a path the frame stages, which git cannot both hold', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'late.txt': { path: 'late.txt', rows: [], added: 1, removed: 0, staged: false, hasWorking: true } };
        cache.state.untracked = { 'late.txt': { fileSize: 4 }, 'free.txt': { fileSize: 2 } };
        cache.applyStagedPaths(['late.txt']);
        expect(cache.state.files['late.txt'].staged).toBe(true);
        expect(cache.state.untracked['late.txt']).toBeUndefined();
        expect(cache.state.untracked['free.txt']).toBeDefined();
    });

    it('applyStagedPaths replaces the files record and each entry, which is what Svelte reads', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, staged: false },
            'b.ts': { path: 'b.ts', rows: [], added: 0, removed: 0, staged: false },
        };
        const before = cache.state.files;
        const beforeA = before['a.ts'];

        cache.applyStagedPaths(['a.ts']);

        expect(cache.state.files['a.ts'].staged).toBe(true);
        expect(cache.state.files['b.ts'].staged).toBe(false);
        // A `$derived` over the panel's files re-runs only when the object it reads is a different
        // object, so writing the flag in place would leave the panel showing the old staging state.
        expect(cache.state.files).not.toBe(before);
        expect(cache.state.files['a.ts']).not.toBe(beforeA);
    });

    it('processStats with empty hash clears cache', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0 } };
        cache.tracker.hash = 'prev-hash'; // was tracking a non-empty diff
        cache.processStats({ hash: '', files: 0, additions: 0, deletions: 0 }, false);
        expect(cache.state.files).toEqual({});
    });

    it('processStats skips when diffLoading is true', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0 } };
        cache.processStats({ hash: 'new-hash', files: 1, additions: 0, deletions: 0 }, true);
        // A file the new stats do not name is left where it stands.
        expect(cache.state.files['a.ts']).toBeDefined();
    });

    it('processStats drops a removed file from the files, hashes and untracked records, and hands Svelte new ones', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0 },
            'b.ts': { path: 'b.ts', rows: [], added: 0, removed: 0 },
        };
        cache.state.untracked = { 'b.ts': { fileSize: 100 } };
        cache.fileHashes = { 'a.ts': 'h1', 'b.ts': 'h2' };
        cache.tracker.hash = 'old-hash';
        const before = cache.state.files;

        cache.processStats({
            hash: 'new-hash',
            files: 1,
            additions: 0,
            deletions: 0,
            removed_files: ['b.ts'],
        }, false);

        expect(cache.state.files['a.ts']).toBeDefined();
        expect(cache.state.files['b.ts']).toBeUndefined();
        expect(cache.state.untracked['b.ts']).toBeUndefined();
        expect(cache.fileHashes['b.ts']).toBeUndefined();
        // A `$derived` over the panel's files re-runs only when the object it reads is a
        // different object, so pruning in place would leave the removed row on screen.
        expect(cache.state.files).not.toBe(before);
    });

    it('reset clears all state', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0 } };
        cache.fileHashes = { 'a.ts': 'h1' };
        cache.tracker.hash = 'some-hash';
        cache.reset();
        expect(cache.state.files).toEqual({});
        expect(cache.fileHashes).toEqual({});
        expect(cache.tracker.hash).toBeNull();
    });

    it('a path moves section only when the answer says it did', async () => {
        let resolveStage: (value: GitBatchResult) => void = () => {};
        const apis = makeApis({
            stageTaskPaths: vi.fn(() => new Promise<GitBatchResult>(resolve => { resolveStage = resolve; })),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, staged: false },
        };

        const running = cache.stagePaths(['a.ts'], true);
        // The wait is what shows; the file stays where git says it is.
        expect(cache.state.pending).toEqual(['a.ts']);
        expect(cache.state.files['a.ts'].staged).toBe(false);
        expect(apis.stageTaskPaths).toHaveBeenCalledWith('proj-1', 'task-1', ['a.ts'], true);

        resolveStage({ status: 'ok', action: 'staged', applied: ['a.ts'], failed: [] });
        await running;
        expect(cache.state.files['a.ts'].staged).toBe(true);
        expect(cache.state.pending).toEqual([]);
    });

    it('a refused path stays pending-free and unstaged', async () => {
        const apis = makeApis({
            stageTaskPaths: vi.fn(async () => ({
                status: 'ok', action: 'staged', applied: [] as string[], failed: [{ path: 'a.ts', error: 'git add failed' }],
            })),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, staged: false } };

        const answer = await cache.stagePaths(['a.ts'], true);
        expect(answer?.failed).toEqual([{ path: 'a.ts', error: 'git add failed' }]);
        expect(cache.state.files['a.ts'].staged).toBe(false);
        expect(cache.state.pending).toEqual([]);
    });

    it('a refused request leaves every path unstaged and unpended', async () => {
        const apis = makeApis({
            stageTaskPaths: vi.fn(async () => { throw new Error('fail'); }),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, staged: false } };

        await expect(cache.stagePaths(['a.ts'], true)).rejects.toThrow('fail');
        expect(cache.state.files['a.ts'].staged).toBe(false);
        expect(cache.state.pending).toEqual([]);
    });

    it('stagedPathsKey produces sorted key', () => {
        expect(DiffCache.stagedPathsKey(['b.ts', 'a.ts'])).toBe('a.ts\nb.ts');
        expect(DiffCache.stagedPathsKey(null)).toBe('');
        expect(DiffCache.stagedPathsKey(undefined)).toBe('');
        expect(DiffCache.stagedPathsKey([])).toBe('');
    });

    // One rule over the two record setters: a write replaces the record and the entry
    // inside it, because a `$derived` reader only wakes when the object it reads is new.
    it('a single-file write is visible to Svelte: the record and the entry are both new objects', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0 } };
        cache.state.untracked = { 'a.ts': { fileSize: 100, loading: false } };
        const files = cache.state.files;
        const untracked = cache.state.untracked;
        const entry = files['a.ts'];

        cache.setFile('a.ts', { path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'x' }], added: 1, removed: 0 });
        cache.setUntrackedMeta('a.ts', { fileSize: 200, loading: true });

        expect(cache.state.files['a.ts'].rows.length).toBe(1);
        expect(cache.state.untracked['a.ts'].fileSize).toBe(200);
        expect(cache.state.files).not.toBe(files);
        expect(cache.state.files['a.ts']).not.toBe(entry);
        expect(cache.state.untracked).not.toBe(untracked);
    });

    it('processStats reconciles full manifest when hash changes with no file_hashes', async () => {
        const getTaskDiff = vi.fn(async () => ({
            files: {
                'a.ts': { hash: 'h1', type: 'tracked', added: 5, removed: 2, staged: false },
            },
        }));
        const getDiffFile = vi.fn(async () => ({ rows: [] }));
        const cache = new DiffCache(makeApis({ getTaskDiff, getDiffFile }), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0 } };
        cache.tracker.hash = 'old-hash';
        // Hash changed but file_hashes omitted/empty — must not silently ignore it.
        cache.processStats({ hash: 'new-hash', files: 1, additions: 0, deletions: 0 }, false);
        await Promise.resolve();
        await Promise.resolve();
        expect(getTaskDiff).toHaveBeenCalled();
    });

    it('processStats re-reads the rows a reader is looking at', async () => {
        const getDiffFile = vi.fn(async () => ({ rows: [] }));
        const cache = new DiffCache(makeApis({ getDiffFile }), () => 'proj-1', () => 'task-1');
        cache.fileHashes = { 'a.ts': 'h-old' };
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'x' }], added: 1, removed: 0, rowsState: 'loaded' } };
        cache.tracker.hash = 'old-hash';
        cache.processStats({ hash: 'new-hash', files: 1, additions: 0, deletions: 0, file_hashes: { 'a.ts': 'h-new' } }, false);
        await Promise.resolve();
        await Promise.resolve();
        expect(getDiffFile).toHaveBeenCalledWith('proj-1', 'task-1', 'a.ts', expect.anything());
    });

    // `untracked_n: 0` is what leaves this frame as the only notice: rows come on demand, and a count
    // that did not move reports nothing.
    it('processStats re-reads the manifest when the frame names a path the list does not hold', async () => {
        const getTaskDiff = vi.fn(async () => ({
            files: {
                'a.ts': { hash: 'h1', type: 'tracked', added: 1, removed: 0, staged: false, hasWorking: true },
                'new.txt': { hash: 'h2', type: 'tracked', added: 1, removed: 0, staged: true, hasWorking: true },
            },
        }));
        const cache = new DiffCache(makeApis({ getTaskDiff }), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 1, removed: 0 } };
        cache.fileHashes = { 'a.ts': 'h1' };
        cache.tracker.hash = 'old-hash';
        cache.processStats({
            hash: 'new-hash', files: 2, additions: 2, deletions: 0, untracked_n: 0,
            file_hashes: { 'new.txt': 'h2' }, staged_paths: ['new.txt'],
        }, false);

        await vi.waitFor(() => expect(cache.state.files['new.txt']?.staged).toBe(true));
        expect(cache.state.files['new.txt']?.hasWorking).toBe(true);
    });

    // A file staged outside the panel — the task's own terminal runs `git add` for a file created after
    // the panel loaded — arrives on a frame whose hash did not move: only the staged list says it exists,
    // and flags alone cannot add a row the manifest never named.
    it('processStats re-reads the manifest when a same-hash frame stages a path the list does not hold', async () => {
        const getTaskDiff = vi.fn(async () => ({
            files: {
                'a.ts': { hash: 'h1', type: 'tracked', added: 1, removed: 0, staged: true, hasWorking: true },
                'staged-later.txt': { hash: 'h2', type: 'tracked', added: 1, removed: 0, staged: true, hasWorking: true },
            },
        }));
        const cache = new DiffCache(makeApis({ getTaskDiff }), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 1, removed: 0, staged: true } };
        cache.fileHashes = { 'a.ts': 'h1' };
        cache.tracker.hash = 'same-hash';
        cache.tracker.stagedPathsKey = 'a.ts';
        cache.processStats({
            hash: 'same-hash', files: 2, additions: 2, deletions: 0,
            staged_paths: ['a.ts', 'staged-later.txt'],
        }, false);

        await vi.waitFor(() => expect(cache.state.files['staged-later.txt']?.staged).toBe(true));
    });

    it('processStats flags a same-hash staged frame that agrees with the rows without a re-read', async () => {
        const getTaskDiff = vi.fn(async () => ({ files: {} }));
        const cache = new DiffCache(makeApis({ getTaskDiff }), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 1, removed: 0, staged: true } };
        cache.fileHashes = { 'a.ts': 'h1' };
        cache.tracker.hash = 'same-hash';
        cache.tracker.stagedPathsKey = '';
        cache.processStats({ hash: 'same-hash', files: 1, additions: 1, deletions: 0, staged_paths: ['a.ts'] }, false);

        expect(cache.state.files['a.ts'].staged).toBe(true);
        await Promise.resolve();
        await Promise.resolve();
        expect(getTaskDiff).not.toHaveBeenCalled();
    });

    // The panel's own read can sit behind the index: it listed the file before the stage landed, so the
    // row holds no flag. Flags alone cannot say the work is in the index, and the review bar's commit
    // button hangs on that answer.
    it('processStats re-reads the manifest when a same-hash frame stages a listed row the rows hold unflagged', async () => {
        const getTaskDiff = vi.fn(async () => ({
            files: {
                'late-stage.txt': { hash: 'h1', type: 'tracked', added: 1, removed: 0, staged: true, hasWorking: true },
            },
        }));
        const cache = new DiffCache(makeApis({ getTaskDiff }), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'late-stage.txt': { path: 'late-stage.txt', rows: [], added: 1, removed: 0, staged: false } };
        cache.fileHashes = { 'late-stage.txt': 'h1' };
        cache.tracker.hash = 'same-hash';
        cache.tracker.stagedPathsKey = '';
        cache.processStats({ hash: 'same-hash', files: 1, additions: 1, deletions: 0, staged_paths: ['late-stage.txt'] }, false);

        await vi.waitFor(() => expect(cache.state.files['late-stage.txt']?.staged).toBe(true));
        expect(getTaskDiff).toHaveBeenCalled();
    });

    // A read behind the index files the staged path as untracked; a frame staging it must not read as
    // "already listed" — the untracked bucket is the wrong side of the index, and reconciling against
    // it changes nothing.
    it('processStats re-reads the manifest when the frame stages a path the panel holds as untracked', async () => {
        const getTaskDiff = vi.fn(async () => ({
            files: {
                'slot.txt': { hash: 'h1', type: 'tracked', added: 1, removed: 0, staged: true, hasWorking: true },
                'slot-again.txt': { hash: 'h2', type: 'tracked', added: 1, removed: 0, staged: true, hasWorking: true },
            },
        }));
        const cache = new DiffCache(makeApis({ getTaskDiff }), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'slot.txt': { path: 'slot.txt', rows: [], added: 1, removed: 0, staged: true } };
        cache.state.untracked = { 'slot-again.txt': { fileSize: 10 } };
        cache.fileHashes = { 'slot.txt': 'h1' };
        cache.tracker.hash = 'old-hash';
        cache.processStats({
            hash: 'new-hash', files: 2, additions: 2, deletions: 0, untracked_n: 0,
            file_hashes: { 'slot.txt': 'h1', 'slot-again.txt': 'h2' },
            staged_paths: ['slot.txt', 'slot-again.txt'],
        }, false);

        await vi.waitFor(() => expect(cache.state.files['slot-again.txt']?.staged).toBe(true));
        expect(cache.state.untracked['slot-again.txt']).toBeUndefined();
    });

    // A vim swap file is dropped from every manifest, so a read asked for one could never answer.
    it('a frame naming a vim swap file does not ask for a manifest that cannot list it', async () => {
        const getTaskDiff = vi.fn(async () => ({ files: {} }));
        const cache = new DiffCache(makeApis({ getTaskDiff }), () => 'proj-1', () => 'task-1');
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 1, removed: 0 } };
        cache.fileHashes = { 'a.ts': 'h-old' };
        cache.tracker.hash = 'old-hash';
        cache.processStats({
            hash: 'new-hash', files: 2, additions: 0, deletions: 0,
            file_hashes: { 'a.ts': 'h-new', 'dir/.notes.txt.swp': 'h-swp' },
        }, false);

        await Promise.resolve();
        await Promise.resolve();
        expect(getTaskDiff).not.toHaveBeenCalled();
    });

    // The panel holds metadata for every changed path and rows for the files it draws. A frame naming a file
    // nobody has scrolled to marks it and asks for nothing: fetching it would be the manifest walk this
    // panel no longer runs.
    it('processStats marks a file nobody reached without reading it', async () => {
        const getDiffFile = vi.fn(async (_proj: string, _task: string, _path: string) => ({ rows: [] }));
        const cache = new DiffCache(makeApis({ getDiffFile }), () => 'proj-1', () => 'task-1');
        cache.fileHashes = { 'a.ts': 'h-old' };
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'x' }], added: 1, removed: 0, rowsState: 'loaded' } };
        cache.state.files['b.ts'] = { path: 'b.ts', rows: [], added: 1, removed: 0, rowsState: 'pending' };
        cache.tracker.hash = 'old-hash';
        cache.processStats({
            hash: 'new-hash', files: 2, additions: 0, deletions: 0,
            file_hashes: { 'a.ts': 'h-new', 'b.ts': 'h-new' },
        }, false);
        await Promise.resolve();
        await Promise.resolve();

        const paths = getDiffFile.mock.calls.map(call => call[2]);
        expect(paths).toEqual(['a.ts']);
        expect(cache.state.files['b.ts'].rowsState).toBe('pending');
    });

    // A file fetch the cache cancelled itself (the person moved to another file) is not a failure, and
    // logging it is how a quick switch fills the console with errors for requests nobody awaits. The
    // pair is tested because silencing everything would pass the same way: a connection failure for
    // the same file has to stay visible.
    it('drops a cancelled file fetch silently and still logs a connection failure', async () => {
        const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
        const getDiffFile = vi.fn((_proj: string, _task: string, path: string) =>
            path === 'a.ts'
                ? Promise.reject(new RequestAborted('/api/diff/file'))
                : Promise.reject(new ConnectionFailure({ cause: new TypeError('Failed to fetch') })),
        );
        const cache = new DiffCache(makeApis({ getDiffFile }), () => 'proj-1', () => 'task-1');
        cache.fileHashes = { 'a.ts': 'h-old', 'b.ts': 'h-old' };
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'x' }], added: 1, removed: 0, rowsState: 'loaded' },
            'b.ts': { path: 'b.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'y' }], added: 1, removed: 0, rowsState: 'loaded' },
        };
        cache.tracker.hash = 'old-hash';

        cache.processStats(
            { hash: 'new-hash', files: 2, additions: 0, deletions: 0, file_hashes: { 'a.ts': 'h-new', 'b.ts': 'h-new' } },
            false,
        );

        await vi.waitFor(() => expect(getDiffFile).toHaveBeenCalledTimes(2));
        await vi.waitFor(() => expect(errorSpy).toHaveBeenCalledWith(expect.stringContaining('b.ts'), expect.anything()));

        const loggedForCancelled = errorSpy.mock.calls.filter((args) => String(args[0]).includes('a.ts'));
        expect(loggedForCancelled).toEqual([]);
        errorSpy.mockRestore();
    });

    it('fetchFullManifest drops untracked entries that transitioned to tracked (staging)', async () => {
        const getTaskDiff = vi.fn(async () => ({
            files: {
                'new.txt': { hash: 'h2', type: 'tracked', added: 1, removed: 0, staged: true },
            },
        }));
        const getDiffFile = vi.fn(async () => ({ rows: [{ lineNumber: 1, variant: 'added', text: 'hi' }] }));
        const cache = new DiffCache(makeApis({ getTaskDiff, getDiffFile }), () => 'proj-1', () => 'task-1');
        // new.txt is currently cached as an untracked file.
        cache.state.files = { 'new.txt': { path: 'new.txt', rows: [{ lineNumber: 1, variant: 'added', text: 'hi' }], added: 1, removed: 0, staged: false } };
        cache.state.untracked = { 'new.txt': { loading: false } };
        cache.fileHashes = { 'new.txt': 'h1' };
        cache.tracker.hash = 'old-hash';
        cache.tracker.untrackedN = 1;
        // The frame's answer: new.txt is tracked and staged, and the untracked count has fallen to 0.
        cache.processStats({ hash: 'new-hash', files: 1, additions: 1, deletions: 0, untracked_n: 0, file_hashes: { 'new.txt': 'h2' }, staged_paths: ['new.txt'] }, false);
        await new Promise(r => setTimeout(r, 0));
        await new Promise(r => setTimeout(r, 0));
        // The untracked entry must be gone so the panel moves the file to Staged.
        expect(cache.state.untracked['new.txt']).toBeUndefined();
        expect(cache.state.files['new.txt'].staged).toBe(true);
    });

    it('loadDiff includes blank untracked files (line_count=0)', async () => {
        const apis = makeApis({
            getTaskDiff: vi.fn(async () => ({
                files: {
                    'empty.txt': { hash: 'h-blank', type: 'untracked', line_count: 0, added: 0, staged: false },
                    'has-content.txt': { hash: 'h-content', type: 'untracked', line_count: 3, added: 3, staged: false },
                },
            })),
            getDiffFile: vi.fn(async (_projectId, _taskId, path) => {
                if (path === 'empty.txt') return { lines: [] };
                return { lines: ['a', 'b', 'c'] };
            }),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        await cache.loadDiff(() => {});
        // Both files are in the cache, the blank one included, before either is read.
        expect(cache.state.files['empty.txt']).toBeDefined();
        expect(cache.state.files['empty.txt'].rows).toEqual([]);
        expect(cache.state.untracked['empty.txt']).toBeDefined();
        expect(cache.state.files['has-content.txt']).toBeDefined();

        await cache.ensureRows('empty.txt');
        await cache.ensureRows('has-content.txt');
        expect(cache.state.files['has-content.txt'].rows.length).toBe(3);
        expect(cache.state.files['empty.txt'].rows).toEqual([]);
        expect(cache.state.files['empty.txt'].rowsState).toBe('loaded');
    });

    it('stageAll names every unstaged tracked file in one request', async () => {
        const apis = makeApis({
            stageTaskPaths: vi.fn(async (_p, _t, paths: string[]) => ({
                status: 'ok', action: 'staged', applied: paths, failed: [],
            })),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, staged: false },
            'b.ts': { path: 'b.ts', rows: [], added: 0, removed: 0, staged: false },
            'c.ts': { path: 'c.ts', rows: [], added: 0, removed: 0, staged: true }, // already staged
        };
        await cache.stageAll();
        expect(apis.stageTaskPaths).toHaveBeenCalledTimes(1);
        expect(apis.stageTaskPaths).toHaveBeenCalledWith('proj-1', 'task-1', ['a.ts', 'b.ts'], true);
        expect(cache.state.files['a.ts'].staged).toBe(true);
        expect(cache.state.files['b.ts'].staged).toBe(true);
        expect(cache.state.files['c.ts'].staged).toBe(true);
    });

    it('unstageAll names every staged tracked file in one request', async () => {
        const apis = makeApis({
            stageTaskPaths: vi.fn(async (_p, _t, paths: string[]) => ({
                status: 'ok', action: 'unstaged', applied: paths, failed: [],
            })),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, staged: true },
            'b.ts': { path: 'b.ts', rows: [], added: 0, removed: 0, staged: true },
            'c.ts': { path: 'c.ts', rows: [], added: 0, removed: 0, staged: false },
        };
        await cache.unstageAll();
        expect(apis.stageTaskPaths).toHaveBeenCalledTimes(1);
        expect(apis.stageTaskPaths).toHaveBeenCalledWith('proj-1', 'task-1', ['a.ts', 'b.ts'], false);
        expect(cache.state.files['a.ts'].staged).toBe(false);
        expect(cache.state.files['b.ts'].staged).toBe(false);
        expect(cache.state.files['c.ts'].staged).toBe(false);
    });

    it('a refused path inside a batch stays where git left it', async () => {
        const apis = makeApis({
            stageTaskPaths: vi.fn(async (_p, _t, paths: string[]) => ({
                status: 'ok', action: 'staged', applied: paths.filter(path => path !== 'b.ts'), failed: [{ path: 'b.ts', error: 'git add failed' }],
            })),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, staged: false },
            'b.ts': { path: 'b.ts', rows: [], added: 0, removed: 0, staged: false },
        };
        const answer = await cache.stageAll();
        expect(cache.state.files['a.ts'].staged).toBe(true);
        expect(cache.state.files['b.ts'].staged).toBe(false);
        expect(answer?.failed.map(f => f.path)).toEqual(['b.ts']);
        expect(cache.state.pending).toEqual([]);
    });

    it('nothing is pending while a second write runs on other paths', async () => {
        let resolveFirst: (value: unknown) => void = () => {};
        const apis = makeApis({
            stageTaskPaths: vi.fn()
                .mockImplementationOnce(() => new Promise(resolve => { resolveFirst = resolve; }))
                .mockResolvedValue({ status: 'ok', action: 'staged', applied: ['b.ts'], failed: [] }),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, staged: false },
            'b.ts': { path: 'b.ts', rows: [], added: 0, removed: 0, staged: false },
        };
        const first = cache.stagePaths(['a.ts'], true);
        await cache.stagePaths(['b.ts'], true);
        expect(cache.state.pending).toEqual(['a.ts']);
        expect(cache.state.files['b.ts'].staged).toBe(true);
        resolveFirst({ status: 'ok', action: 'staged', applied: ['a.ts'], failed: [] });
        await first;
        expect(cache.state.pending).toEqual([]);
    });

    it('getters reflect changes mid-flight for subsequent calls', async () => {
        let resolveDiff: (value: TaskDiff) => void;
        let currentProject = 'proj-1';
        let currentTask = 'task-1';
        const apis = makeApis({
            getTaskDiff: vi.fn<() => Promise<TaskDiff>>(async () => new Promise(resolve => { resolveDiff = resolve; })),
        });
        const cache = new DiffCache(apis, () => currentProject, () => currentTask);
        const loadPromise = cache.loadDiff(() => {});
        // Switch task while loadDiff is in flight
        currentProject = 'proj-2';
        currentTask = 'task-2';
        // Resolve the original diff
        resolveDiff!({ files: { 'a.ts': { hash: 'h1', type: 'tracked', added: 1, removed: 0, staged: false } } });
        await loadPromise;
        // Original call used old IDs (captured at call time). The third argument carries parsed:true —
        // the diff grammar lives in backend/git now, so the cache always asks for the structured form.
        expect(apis.getTaskDiff).toHaveBeenNthCalledWith(1, 'proj-1', 'task-1', { parsed: true });
        // Subsequent calls use new IDs
        cache.state.files = {
            'b.ts': { path: 'b.ts', rows: [], added: 0, removed: 0, staged: false },
        };
        void cache.stagePaths(['b.ts'], true);
        expect(apis.stageTaskPaths).toHaveBeenCalledWith('proj-2', 'task-2', ['b.ts'], true);
    });

    // --- "Show full diff" must not re-derive what the per-file endpoint never answered ---

    it('patchFile merges into the cached entry instead of replacing it', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'x' }], added: 1, removed: 0, staged: true, isNewFile: true },
        };
        cache.patchFile('a.ts', { rows: [], added: 0, removed: 0, truncated: false });
        expect(cache.state.files['a.ts'].staged).toBe(true);
        expect(cache.state.files['a.ts'].isNewFile).toBe(true);
        expect(cache.state.files['a.ts'].rows).toEqual([]);
        expect(cache.state.files['a.ts'].truncated).toBe(false);
    });

    it('patchFile creates the entry when the path is not cached', () => {
        const cache = new DiffCache(makeApis(), () => 'proj-1', () => 'task-1');
        cache.patchFile('new.ts', { added: 2 });
        expect(cache.state.files['new.ts'].path).toBe('new.ts');
        expect(cache.state.files['new.ts'].added).toBe(2);
    });

    it('expandFile keeps a staged file staged and its status badge intact', async () => {
        const fullRows = Array.from({ length: 5 }, (_v, i) => ({ lineNumber: i + 1, variant: 'added', text: `line ${i}` }));
        const getDiffFile = vi.fn(async () => ({ rows: fullRows, truncated: false }));
        const cache = new DiffCache(makeApis({ getDiffFile }), () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': {
                path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'line 0' }], added: 1, removed: 0,
                truncated: true, origAdded: 120, origRemoved: 3, staged: true, isNewFile: true,
            },
        };
        expect(await cache.expandFile('a.ts')).toBe(true);
        const file = cache.state.files['a.ts'];
        // The expanded entry keeps what the listing already knew: rebuilt from the response alone,
        // `staged` is undefined and the panel draws the file under Unstaged (badge A instead of M too).
        expect(file.staged).toBe(true);
        expect(file.isNewFile).toBe(true);
        expect(file.rows.length).toBe(5);
        expect(file.added).toBe(5);
        expect(file.removed).toBe(0);
        expect(file.truncated).toBe(false);
        expect(getDiffFile).toHaveBeenCalledWith('proj-1', 'task-1', 'a.ts', { full: true });
    });

    it('expandFile takes committedRows from the response, not from the cache', async () => {
        const getDiffFile = vi.fn(async () => ({ rows: [{ lineNumber: 1, variant: 'added', text: 'x' }], truncated: false }));
        const cache = new DiffCache(makeApis({ getDiffFile }), () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, truncated: true, staged: true, committedRows: [{ lineNumber: 1, variant: 'added', text: 'old' }] },
        };
        await cache.expandFile('a.ts');
        // The response said this file has no committed half, so the stale one goes - and goes as absent.
        // An empty array says "there is a committed half, it is empty", which is the answer the committed
        // section renders as an empty file over the rows on hand.
        expect(cache.state.files['a.ts'].committedRows).toBeUndefined();
        expect(cache.state.files['a.ts'].staged).toBe(true);
    });

    // A done task shows one immutable ref comparison and the board stream keeps pushing that task's
    // working-tree stats. Reconciling them asked `/diff/file` for every path - which answers the worktree
    // against the baseline, not the pair on screen - because the parsed load has no git hashes to compare.
    it('leaves a head-ref diff alone when working-tree stats arrive', async () => {
        const getDiffFile = vi.fn(async () => ({ rows: [{ lineNumber: 1, variant: 'added', text: 'worktree line' }] }));
        const apis = makeApis({
            getDiffFile,
            getTaskDiff: vi.fn(async () => ({
                diff: 'diff --git a/a.ts b/a.ts\n-removed\n',
                parsed_files: [{ path: 'a.ts', rows: [{ lineNumber: 4, variant: 'removed', text: 'the line on screen' }], added: 0, removed: 1 }],
            })),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        await cache.loadDiff(() => {}, { headRef: 'a'.repeat(40) });
        cache.processStats({
            hash: 'worktree-hash', files: 1, additions: 1, deletions: 0,
            file_hashes: { 'a.ts': 'a-worktree-hash' },
        }, false);
        await Promise.resolve();
        await Promise.resolve();
        expect(getDiffFile).not.toHaveBeenCalled();
        expect(cache.state.files['a.ts'].rows.map(r => r.text)).toEqual(['the line on screen']);
    });

    it('reconciles stats again once the view goes back to the working tree', async () => {
        const getDiffFile = vi.fn(async () => ({ rows: [{ lineNumber: 1, variant: 'added', text: 'x' }] }));
        const apis = makeApis({
            getDiffFile,
            getTaskDiff: vi.fn(async () => ({ files: {} })),
        });
        const cache = new DiffCache(apis, () => 'proj-1', () => 'task-1');
        await cache.loadDiff(() => {}, { headRef: 'a'.repeat(40) });
        await cache.loadDiff(() => {});
        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, rowsState: 'loaded' } };
        cache.fileHashes = { 'a.ts': 'h-old' };
        cache.processStats({ hash: 'new-hash', files: 1, additions: 0, deletions: 0, file_hashes: { 'a.ts': 'h-new' } }, false);
        await Promise.resolve();
        await Promise.resolve();
        expect(getDiffFile).toHaveBeenCalledWith('proj-1', 'task-1', 'a.ts', expect.anything());
    });

    it('a delta fetch with no committed half leaves the key out instead of an empty array', async () => {
        const getDiffFile = vi.fn(async () => ({ rows: [{ lineNumber: 1, variant: 'added', text: 'x' }] }));
        const cache = new DiffCache(makeApis({ getDiffFile }), () => 'proj-1', () => 'task-1');
        cache.state.files = {
            'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, committedRows: [{ lineNumber: 1, variant: 'added', text: 'stale' }], rowsState: 'loaded' },
        };
        cache.fileHashes = { 'a.ts': 'h-old' };
        cache.tracker.hash = 'old-hash';
        cache.processStats({ hash: 'new-hash', files: 1, additions: 0, deletions: 0, file_hashes: { 'a.ts': 'h-new' } }, false);
        await vi.waitFor(() => expect(getDiffFile).toHaveBeenCalled());
        await vi.waitFor(() => expect(cache.state.files['a.ts'].committedRows).toBeUndefined());
    });

    // A merged-in file has no worktree half, and `/diff/file` says so with `rows: []` — an array, not an
    // absent key. Its committed rows are the only rows that file has, and they are what the Changes panel
    // draws and counts under "Merged from Subtasks".
    it('holds the committed rows a delta delivered for a file with no worktree half', async () => {
        const getDiffFile = vi.fn(async () => ({
            rows: [],
            truncated: false,
            committedRows: [{ lineNumber: 1, variant: 'added', text: 'subtask work' }],
        }));
        const cache = new DiffCache(makeApis({
            getTaskDiff: vi.fn(async () => ({ files: { 'a.ts': { hash: 'h-old', type: 'tracked', added: 1 } } })),
            getDiffFile,
        }), () => 'proj-1', () => 'task-1');
        await cache.loadDiff(() => {});
        await cache.ensureRows('a.ts');
        cache.processStats({ hash: 'new-hash', files: 1, additions: 1, deletions: 0, file_hashes: { 'a.ts': 'h-new' } }, false);
        await vi.waitFor(() => expect(getDiffFile).toHaveBeenCalledTimes(2));

        const file = cache.state.files['a.ts'];
        expect(file.rows).toEqual([]);
        expect(file.committedRows?.map(r => r.text)).toEqual(['subtask work']);
    });

    it('expandFile is a no-op for an uncached path or a rowless response', async () => {
        const getDiffFile = vi.fn(async () => ({ rows: undefined, lines: ['a'] }));
        const cache = new DiffCache(makeApis({ getDiffFile }), () => 'proj-1', () => 'task-1');
        expect(await cache.expandFile('missing.ts')).toBe(false);
        expect(getDiffFile).not.toHaveBeenCalled();

        cache.state.files = { 'a.ts': { path: 'a.ts', rows: [], added: 0, removed: 0, staged: true } };
        expect(await cache.expandFile('a.ts')).toBe(false);
        expect(cache.state.files['a.ts'].staged).toBe(true);
    });

    it('a delete fs_event for a held row re-reads the manifest; any other event is not this panel\'s business', async () => {
        // The worktree watcher can collapse a create and its delete into one compute that sees no change,
        // and a watcher that sees no change sends no task_diff_stats. The fs_event is then the only frame
        // that says the file is gone, and the row on screen has to go with it.
        const getTaskDiff = vi.fn(async () => ({ files: {} }));
        const cache = new DiffCache(makeApis({ getTaskDiff }), () => 'proj-1', () => 'task-1');
        cache.updateDiff({
            files: { 'gone.txt': { hash: 'h', type: 'untracked', line_count: 1 } },
        });

        await cache.reconcileDeletion({ op: 'create', path: 'gone.txt' });
        await cache.reconcileDeletion({ op: 'delete', path: 'other.txt' });
        await cache.reconcileDeletion(null);
        expect(getTaskDiff).not.toHaveBeenCalled();

        await cache.reconcileDeletion({ op: 'delete', path: 'gone.txt' });
        expect(getTaskDiff).toHaveBeenCalledTimes(1);
        expect(cache.state.files).toEqual({});
    });

    // A picture has no rows, so its size and its "View image" button are read from the answer's names.
    // encoding/json/v2 answers a nil slice as [], so an empty `rows` is the absence of that half — read as a
    // half of its own it replaces the entry with one carrying neither flag nor size, and the row says
    // "Empty file" over the picture.
    describe('a file with no rows', () => {
        it('keeps the size and the binary flag the per-file answer names', async () => {
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({
                    files: { 'docs/logo.png': { hash: 'h1', type: 'tracked' as const, is_binary: true, file_size: 67, isNew: true, hasWorking: true, staged: true } },
                })),
                getDiffFile: vi.fn(async () => ({ rows: [], truncated: false, isBinary: true, fileSize: 67, hasWorking: true })),
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});

            const file = cache.state.files['docs/logo.png'];
            expect(file.isBinary).toBe(true);
            expect(file.fileSize).toBe(67);
            expect(hasWorkingChanges(file)).toBe(true);
        });

        it('places a picture the branch committed in the committed half alone', async () => {
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({
                    files: { 'docs/logo.png': { hash: 'h1', type: 'tracked' as const, is_binary: true, file_size: 67, isNew: true, hasCommitted: true } },
                })),
                getDiffFile: vi.fn(async () => ({ rows: [], truncated: false, isBinary: true, fileSize: 67, isNew: true, hasCommitted: true })),
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});

            const file = cache.state.files['docs/logo.png'];
            expect(hasCommittedChanges(file)).toBe(true);
            expect(hasWorkingChanges(file)).toBe(false);
        });

        it('leaves an empty committed half absent', async () => {
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({
                    files: { 'notes.txt': { hash: 'h2', type: 'tracked' as const, added: 1, removed: 0, hasWorking: true } },
                })),
                getDiffFile: vi.fn(async () => ({
                    rows: [{ lineNumber: 1, variant: 'added' as const, text: 'one' }],
                    committedRows: [],
                    truncated: false,
                    hasWorking: true,
                })),
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});
            await cache.ensureRows('notes.txt');

            expect(cache.state.files['notes.txt'].committedRows).toBeUndefined();
        });
    });

    // The panel lists every changed path and reads rows for the files it draws, so a task with thousands of
    // changes costs one request per file on screen rather than one per file in the diff.
    describe('rows a reader reaches', () => {
        it('reads a manifest-listed file once, and never again while its rows stand', async () => {
            const getDiffFile = vi.fn(async () => ({ rows: [{ lineNumber: 1, variant: 'added' as const, text: 'one' }] }));
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({ files: { 'a.ts': { hash: 'h1', type: 'tracked' as const, added: 1 } } })),
                getDiffFile,
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});
            expect(cache.state.files['a.ts'].rowsState).toBe('pending');

            await cache.ensureRows('a.ts');
            await cache.ensureRows('a.ts');

            expect(getDiffFile).toHaveBeenCalledTimes(1);
            expect(cache.state.files['a.ts'].rows.map(r => r.text)).toEqual(['one']);
            expect(cache.state.files['a.ts'].rowsState).toBe('loaded');
        });

        it('keeps the manifest counts when the rows arrive under them', async () => {
            // git counted the whole file; the rows are the truncated patch, so the numbers beside it must
            // not fall to what the patch happened to carry.
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({
                    files: { 'a.ts': { hash: 'h1', type: 'tracked' as const, added: 500, removed: 12, truncated: true } },
                })),
                getDiffFile: vi.fn(async () => ({
                    rows: Array.from({ length: 60 }, (_, i) => ({ lineNumber: i + 1, variant: 'added' as const, text: `line ${i}` })),
                    truncated: true,
                })),
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});
            await cache.ensureRows('a.ts');

            const file = cache.state.files['a.ts'];
            expect(file.added).toBe(500);
            expect(file.removed).toBe(12);
            expect(file.truncated).toBe(true);
        });

        it('stops asking after a read failed, until the reader asks again', async () => {
            const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
            const getDiffFile = vi.fn(async () => { throw new ConnectionFailure({ cause: new TypeError('Failed to fetch') }); });
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({ files: { 'a.ts': { hash: 'h1', type: 'tracked' as const, added: 1 } } })),
                getDiffFile,
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});

            expect(await cache.ensureRows('a.ts')).toBe(false);
            expect(cache.state.files['a.ts'].rowsState).toBe('failed');

            // The panel's effect asks on every settle, so a refusing route must not be driven by it.
            await cache.ensureRows('a.ts');
            await cache.ensureRows('a.ts');
            expect(getDiffFile).toHaveBeenCalledTimes(1);

            expect(await cache.ensureRows('a.ts', true)).toBe(false);
            expect(getDiffFile).toHaveBeenCalledTimes(2);
            errorSpy.mockRestore();
        });

        it('asks for nothing about a path the manifest does not list', async () => {
            const getDiffFile = vi.fn(async () => ({ rows: [] }));
            const cache = new DiffCache(makeApis({ getDiffFile }), () => 'proj-1', () => 'task-1');
            expect(await cache.ensureRows('unlisted.ts')).toBe(false);
            expect(getDiffFile).not.toHaveBeenCalled();
        });

        // Reads handed over at once are serialised anyway, so a panel that asked for all of them got the
        // slowest answer while the visible files queued behind ones nobody had reached.
        it('holds no more than the panel\u2019s bound of row reads in flight', async () => {
            let inFlight = 0;
            let peak = 0;
            const getDiffFile = vi.fn(async () => {
                inFlight++;
                peak = Math.max(peak, inFlight);
                await new Promise(resolve => setTimeout(resolve, 1));
                inFlight--;
                return { rows: [{ lineNumber: 1, variant: 'added' as const, text: 'one' }] };
            });
            const files = Object.fromEntries(
                Array.from({ length: 40 }, (_, i) => [`f${i}.ts`, { hash: `h${i}`, type: 'tracked' as const, added: 1 }]),
            );
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({ files })),
                getDiffFile,
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});

            await Promise.all(Object.keys(files).map(path => cache.ensureRows(path)));

            expect(getDiffFile).toHaveBeenCalledTimes(40);
            expect(peak).toBeLessThanOrEqual(8);
            expect(peak).toBeGreaterThan(1);
        });

        it('routes an untracked path to its lines rather than to a patch', async () => {
            const getDiffFile = vi.fn(async () => ({ lines: ['one', 'two'] }));
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({
                    files: { 'fresh.txt': { hash: 'h1', type: 'untracked' as const, line_count: 2, added: 2 } },
                })),
                getDiffFile,
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});

            await cache.ensureRows('fresh.txt');

            expect(getDiffFile).toHaveBeenCalledWith('proj-1', 'task-1', 'fresh.txt', { full: false });
            expect(cache.state.files['fresh.txt'].rows.map(r => r.text)).toEqual(['one', 'two']);
            expect(cache.state.untracked['fresh.txt'].loading).toBe(false);
        });

        // A delete fs_event can land while the deleted file's own read is still out: its manifest re-read
        // replaces the whole cache, and patchFile would draw the dropped row back from nothing. Nothing
        // later corrects it — that fs_event is the only frame naming a create and its delete in one throttle.
        it('does not draw back a row the manifest dropped while its read was in flight', async () => {
            let release: (data: unknown) => void = () => {};
            const getDiffFile = vi.fn(() => new Promise(resolve => { release = resolve; }));
            const manifests: TaskDiff[] = [
                { files: { 'gone.ts': { hash: 'h1', type: 'tracked' as const, added: 1 } } },
                { files: {} },
            ];
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => manifests.shift()!),
                getDiffFile: getDiffFile as unknown as DiffCacheApis['getDiffFile'],
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});

            void cache.ensureRows('gone.ts');
            await new Promise(resolve => setTimeout(resolve, 0));
            await cache.refreshManifest();
            release({ rows: [{ lineNumber: 1, variant: 'added', text: 'one' }] });
            await new Promise(resolve => setTimeout(resolve, 0));

            expect(getDiffFile).toHaveBeenCalledTimes(1);
            expect(cache.state.files).toEqual({});
            expect(cache.state.untracked).toEqual({});
        });

        it('does not ask twice for one untracked file whose read is still out', async () => {
            let release: (data: unknown) => void = () => {};
            const getDiffFile = vi.fn(() => new Promise(resolve => { release = resolve; }));
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({
                    files: { 'fresh.txt': { hash: 'h1', type: 'untracked' as const, line_count: 1 } },
                })),
                getDiffFile: getDiffFile as unknown as DiffCacheApis['getDiffFile'],
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});

            const first = cache.ensureRows('fresh.txt');
            await new Promise(resolve => setTimeout(resolve, 0));
            const second = cache.ensureRows('fresh.txt');
            expect(getDiffFile).toHaveBeenCalledTimes(1);

            release({ lines: ['one'] });
            await Promise.all([first, second]);
            expect(cache.state.files['fresh.txt'].rowsState).toBe('loaded');
        });

        it('stops asking for an untracked file whose read failed, until the reader asks again', async () => {
            const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
            const getDiffFile = vi.fn(async () => { throw new ConnectionFailure({ cause: new TypeError('Failed to fetch') }); });
            const cache = new DiffCache(makeApis({
                getTaskDiff: vi.fn(async () => ({
                    files: { 'fresh.txt': { hash: 'h1', type: 'untracked' as const, line_count: 2 } },
                })),
                getDiffFile,
            }), () => 'proj-1', () => 'task-1');
            await cache.loadDiff(() => {});

            expect(await cache.ensureRows('fresh.txt')).toBe(false);
            expect(cache.state.files['fresh.txt'].rowsState).toBe('failed');
            expect(cache.state.untracked['fresh.txt'].loading).toBe(false);

            await cache.ensureRows('fresh.txt');
            expect(getDiffFile).toHaveBeenCalledTimes(1);

            await cache.ensureRows('fresh.txt', true);
            expect(getDiffFile).toHaveBeenCalledTimes(2);
            errorSpy.mockRestore();
        });
    });
});

describe('diffFilesFromManifest — the read a comparison outside the panel takes', () => {
    it('drops the editor swap file and carries the truncation and pre-truncation counts the manifest named', () => {
        const files = diffFilesFromManifest({
            parsed_files: [
                { path: 'a.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'one' }], added: 1, removed: 0 },
                { path: 'dir/.big.ts.swp', rows: [], added: 0, removed: 0 },
            ],
            truncated_files: ['a.ts'],
            original_file_stats: { 'a.ts': { added: 12, removed: 3 } },
        } as unknown as TaskDiff);
        expect(files.map(f => f.path)).toEqual(['a.ts']);
        expect(files[0]).toMatchObject({ truncated: true, origAdded: 12, origRemoved: 3 });
    });

    it('a file the manifest says nothing about is not truncated and carries no counts', () => {
        const files = diffFilesFromManifest({
            parsed_files: [{ path: 'b.ts', rows: [{ lineNumber: 1, variant: 'added', text: 'two' }], added: 1, removed: 0 }],
        } as unknown as TaskDiff);
        expect(files[0]).toMatchObject({ truncated: false, origAdded: undefined, origRemoved: undefined });
    });
});
