<script lang="ts">
    import type { DiffFile, DiffRow, DiffImageRequest, DiffBinaryPreviewRequest, DiffArchiveRequest, DiffImageSection, DiffImageSource, DiffBlock } from '$lib/types/diff';
    import type { DiffDisplayItem } from '$lib/utils/diff-parser';
    import { buildDisplayItems, jumpTargets, truncatePath, getStatusBadge, blockKey } from '$lib/utils/diff-parser';
    import { storeBounded } from '$lib/utils/bounded-map';
    import { SvelteMap, SvelteSet } from 'svelte/reactivity';
    import { comparePathsRootLast, sortPathsRootLast } from '$lib/utils/sort-paths';
    import { isDisplayableImage, imageSides } from '$lib/utils/diff-image';
    import { isArchiveViewPath } from '$lib/utils/archive-file';
    import { highlightLinesAsync } from '$lib/highlighter';
    import { formatBytes } from '$lib/utils/format';
    import { t } from '$lib/i18n';
    import Spinner from './Spinner.svelte';
    import StageSign from './StageSign.svelte';
    import UndoSign from './UndoSign.svelte';
    import ImageDiffModal from './ImageDiffModal.svelte';
    import BinaryPreviewModal from './BinaryPreviewModal.svelte';
    import { previewableBinary } from '$lib/utils/binary-preview';
    import { uiInjector, INJECTION_POINTS } from '$lib/services/ui-injector.svelte';
    import ArchiveModal from './ArchiveModal.svelte';
    import { loadCollapsedDiffFiles, saveCollapsedDiffFiles } from '$lib/storage';
    import { revealOnView } from '$lib/composables/use-reveal-on-view';
    import { fromAction } from 'svelte/attachments';
import { slide } from 'svelte/transition';
    import '$lib/styles/diff-viewer.css';
    // The colors of the highlighted rows, kept apart from the viewer's own layout because CommitDiffOverlay
    // paints the same classes and must not drift from it.
    import '$lib/styles/token-colors.css';


    interface Props {
        committedFiles?: DiffFile[];
        stagedFiles: DiffFile[];
        unstagedFiles: DiffFile[];
        /** Files the index does not hold. There is no staged twin of this: `git status --porcelain` prints
         * `?? ` only for a path the index does not hold. */
        unstagedUntracked?: UntrackedEntry[];
        loading?: boolean;
        /** Paths whose stage write has not been answered. Their button shows a spinner and does nothing. */
        pendingPaths?: Set<string>;
        /** Which section's whole-section action is running — 'staged' is the Staged section's Unstage All —
         *  so only that header shows a spinner. */
        busySection?: 'staged' | 'unstaged' | null;
        /** Translated text naming the wait, read out by the controls a spinner has replaced. */
        busyLabel?: string;
        onExpandFile?: (path: string) => void;
        onExpandUntracked?: (path: string) => void;
        /** Request one file's rows: when it scrolls into view, or again after a failed read (`retry`). */
        onEnsureRows?: (path: string, retry?: boolean) => void;
        onLineClick?: (filePath: string, lineNumber: number) => void;
        onStageFile?: (path: string, stage: boolean) => void;
        onStageAll?: () => void;
        onUnstageAll?: () => void;
        /** Take one run of changed rows back to HEAD. Only the host that owns the working tree passes it:
         *  a historical comparison and an untracked file draw no control. */
        onRevertBlock?: (path: string, block: DiffBlock, staged: boolean) => void;
        /** The running write's block, as `blockKey` names it. Its control spins and every other one waits:
         *  a second revert would be judged against a tree the first is still moving. */
        revertingBlock?: string;
        selectedPath?: string;
        mergedLabel?: string;
        imageSource?: DiffImageSource;
        /** What the unstaged section is called where this panel is not a working tree. A historical
         * comparison has no index, so it must not borrow the staging vocabulary. */
        unstagedTitle?: string;
        /** The empty state's sentence, which for a ref comparison is not "since last commit". */
        emptyTitle?: string;
        /** Which view owns this panel's collapsed files. Two panels open at once — the working diff and a
         * checkpoint's — hold different comparisons, and one shared record makes each prune the other's. */
        collapseScope?: string;
    }

    let { committedFiles = [], stagedFiles = [], unstagedFiles = [], unstagedUntracked = [], loading = false, pendingPaths = new Set<string>(), busySection = null, busyLabel = '', onExpandFile, onExpandUntracked, onEnsureRows, onLineClick, onStageFile, onStageAll, onUnstageAll, onRevertBlock, revertingBlock = '', selectedPath, mergedLabel = t('task.diff.mergedFromSubtasks'), imageSource, unstagedTitle = t('diff.unstaged'), emptyTitle = t('diff.noChanges'), collapseScope = 'working' }: Props = $props();
    const busyId = 'diff-stage-busy';
    let hasContent = $derived(committedFiles.length > 0 || stagedFiles.length > 0 || unstagedFiles.length > 0 || unstagedUntracked.length > 0);

    // A tracked file ranks by change status first and an untracked one by path alone; both end at the same
    // path rule ($lib/utils/sort-paths).
    let sortedStagedFiles = $derived(sortFilesByPath(stagedFiles));
    let sortedUnstagedFiles = $derived(sortFilesByPath(unstagedFiles));
    let sortedCommittedFiles = $derived(sortFilesByPath(committedFiles));
    let sortedUnstagedUntracked = $derived(sortPathsRootLast(unstagedUntracked));

    let fileSections = new Map<string, HTMLElement>();
    /** registerFileSection keeps a section addressable by path while that section is on screen. */
    function registerFileSection(path: string) {
        return (el: HTMLElement) => {
            fileSections.set(path, el);
            return () => fileSections.delete(path);
        };
    }

    $effect(() => {
        const path = selectedPath;
        if (!path) return;
        const el = fileSections.get(path);
        if (!el) return;
        if (collapsedFiles.has(path)) {
            toggleFile(path);
        } else {
            onEnsureRows?.(path);
        }
        const file = [...sortedStagedFiles, ...sortedUnstagedFiles, ...sortedUnstagedUntracked].find(f => (f as any).path === path);
        if (file) {
            const isStaged = sortedStagedFiles.includes(file as any);
            const sectionId = isStaged ? 'staged' : 'unstaged';
            if (isSectionCollapsed(sectionId)) {
                toggleSection(sectionId);
            }
        }
        // A reload and the slide transition have to finish before the scroll is measured.
        requestAnimationFrame(() => {
            setTimeout(() => {
                el.scrollIntoView({ behavior: 'smooth', block: 'start' });
            }, 50);
        });
    });

    let expandedBlocks = $state<Record<string, boolean>>({});

    /** Paths currently in view; rows are read only for these. The set, not the reveal event alone, is what
     * re-reads a file that changed while it was off screen. */
    let revealedPaths = $state<Record<string, boolean>>({});

    function revealFile(path: string, visible: boolean) {
        if (!!revealedPaths[path] === visible) return;
        const next = { ...revealedPaths };
        if (visible) next[path] = true;
        else delete next[path];
        revealedPaths = next;
    }

    // Reading the rows state here is what re-requests a file a stats frame marked pending while it was on
    // screen.
    $effect(() => {
        const waiting: string[] = [];
        const tracked = [...sortedStagedFiles, ...sortedUnstagedFiles, ...sortedCommittedFiles];
        const untracked = [...sortedUnstagedUntracked].map(e => e.file);
        for (const file of [...tracked, ...untracked]) {
            if (!revealedPaths[file.path] || collapsedFiles.has(file.path)) continue;
            if (file.rowsState === 'pending') waiting.push(file.path);
        }
        for (const path of waiting) onEnsureRows?.(path);
    });

    // The expanded file sections (file headers) are persisted through storage.ts, so the collapsed state
    // survives a refresh. One global key holds them, and the $effect below cleans up stale paths. The set
    // answers `has` per path, so collapsing one file wakes only the sections that ask about it.
    const collapsedFiles = new SvelteSet<string>();

    /** sectionPaths answers every file path in a section. */
    function getSectionPaths(id: string): string[] {
        if (id === 'committed') {
            const paths: string[] = [];
            for (const f of sortedCommittedFiles) paths.push(f.path);
            return paths;
        }
        if (id === 'staged') {
            const paths: string[] = [];
            for (const f of sortedStagedFiles) paths.push(f.path);
            return paths;
        }
        if (id === 'unstaged') {
            const paths: string[] = [];
            for (const f of sortedUnstagedFiles) paths.push(f.path);
            for (const u of sortedUnstagedUntracked) paths.push(u.path);
            return paths;
        }
        return [];
    }

    /** sectionAllCollapsed says whether every file in a section is collapsed. */
    function isSectionCollapsed(id: string): boolean {
        const paths = getSectionPaths(id);
        if (paths.length === 0) return false;
        for (const path of paths) {
            if (!collapsedFiles.has(path)) return false;
        }
        return true;
    }

    /** setSectionCollapsed collapses or expands every file in a section. */
    function toggleSection(id: string) {
        const sectionPaths = getSectionPaths(id);
        if (sectionPaths.length === 0) return;
        const allCollapsed = isSectionCollapsed(id);
        for (const path of sectionPaths) {
            if (allCollapsed) {
                collapsedFiles.delete(path);
            } else {
                collapsedFiles.add(path);
            }
        }
        saveCollapsedFiles(collapsedFiles).catch(() => {});
    }

    let stagedCount = $derived(sortedStagedFiles.length);
    let unstagedCount = $derived(sortedUnstagedFiles.length + sortedUnstagedUntracked.length);
    let stagedAdditions = $derived(sortedStagedFiles.reduce((s: number, f: DiffFile) => s + (f.origAdded ?? f.added ?? 0), 0));
    let stagedDeletions = $derived(sortedStagedFiles.reduce((s: number, f: DiffFile) => s + (f.origRemoved ?? f.removed ?? 0), 0));
    let unstagedAdditions = $derived(sortedUnstagedFiles.reduce((s: number, f: DiffFile) => s + (f.origAdded ?? f.added ?? 0), 0) + sortedUnstagedUntracked.reduce((s: number, e: UntrackedEntry) => s + (e.file.origAdded ?? e.file.added ?? 0), 0));
    let unstagedDeletions = $derived(sortedUnstagedFiles.reduce((s: number, f: DiffFile) => s + (f.origRemoved ?? f.removed ?? 0), 0));
    // The header prices each file by the numbers the badge under it wears, so the two never disagree.
    let committedTotals = $derived.by(() => {
        let added = 0;
        let removed = 0;
        for (const f of sortedCommittedFiles) {
            const half = mergedHalf(f);
            added += half.origAdded ?? half.added ?? 0;
            removed += half.origRemoved ?? half.removed ?? 0;
        }
        return { added, removed };
    });

    // Read this view's collapsed files back. The scope is a literal at every call site, but reading it in an
    // effect is what keeps the record and the view that owns it in step.
    $effect(() => {
        const scope = collapseScope;
        loadCollapsedDiffFiles(scope).then(ids => {
            collapsedFiles.clear();
            for (const id of ids) collapsedFiles.add(id);
        }).catch(() => {});
    });

    /** Save collapsed files to IndexedDB. */
    async function saveCollapsedFiles(collapsed: Set<string>): Promise<void> {
        await saveCollapsedDiffFiles(collapseScope, collapsed);
    }

    $effect(() => {
        const _committedFiles = committedFiles;
        const _stagedFiles = stagedFiles;
        const _unstagedFiles = unstagedFiles;
        const _unstagedUntracked = unstagedUntracked;
        const currentPaths = new Set<string>();
        for (const f of [..._committedFiles, ..._stagedFiles, ..._unstagedFiles]) currentPaths.add(f.path);
        for (const u of _unstagedUntracked) currentPaths.add(u.path);

        let changed = false;
        // Copied first: deleting from the set being walked would skip a path.
        for (const path of [...collapsedFiles]) {
            if (!currentPaths.has(path)) {
                collapsedFiles.delete(path);
                changed = true;
            }
        }
        if (changed) {
            saveCollapsedFiles(collapsedFiles).catch(() => {});
        }
    });

    function isFileOpen(path: string): boolean {
        return !collapsedFiles.has(path);
    }

    // The hovered row index per file, which keeps the gutter highlight in step.
    let hoveredRowKey = $state('');

    /** The gutter slot the pointer is on for this file, or -1. `hoveredRowKey` is the one record of it. */
    function hoveredSlot(path: string): number {
        const prefix = `${path}:`;
        if (!hoveredRowKey.startsWith(prefix)) return -1;
        const slot = Number(hoveredRowKey.slice(prefix.length));
        return Number.isFinite(slot) ? slot : -1;
    }

    /**
     * showsRevert decides which row wears a run's revert control: the row that opens the run the pointer is
     * anywhere on, so the control does not vanish when the reader looks past the line that starts it.
     */
    function showsRevert(path: string, items: DiffDisplayItem[], i: number): boolean {
        if (!onRevertBlock) return false;
        const opener = items[i];
        if (opener?.type !== 'row' || !opener.row.block) return false;
        let slot = hoveredSlot(path);
        if (slot < 0) return false;
        const at = items[slot];
        if (at?.type !== 'row' || at.row.variant === 'context') return false;
        while (slot > 0) {
            const prev = items[slot - 1];
            if (prev?.type === 'row' && prev.row.variant !== 'context') slot--;
            else break;
        }
        return slot === i;
    }

    // A change in the diff data (an expand, a reload) resets the hover state.
    $effect(() => {
        const _stagedFiles = stagedFiles;
        const _unstagedFiles = unstagedFiles;
        const _unstagedUntracked = unstagedUntracked;
        hoveredRowKey = '';
    });

    // Highlighted HTML per file, keyed by the line's text. A diff has one gutter, which numbers removed
    // rows from the old file and every other row from the new one, so a line number names two rows.
    const highlightCache = new SvelteMap<string, SvelteMap<string, string>>();

    const HIGHLIGHTS_PER_FILE = 2000;

    function getHighlight(filePath: string, text: string): string | undefined {
        if (!text) return undefined;
        return highlightCache.get(filePath)?.get(text);
    }

    /** This returns the file as the "Merged from Subtasks" section draws it: its committed half, counted
     *  by the rows it holds. `added`/`removed` and the pre-truncation pair are counted from the worktree
     *  comparison, so they are dropped here — beside committed rows they would report lines the section
     *  is not showing. */
    function mergedHalf(file: DiffFile): DiffFile {
        const rows = file.committedRows;
        if (!rows?.length) return file;
        let added = 0;
        let removed = 0;
        for (const row of rows) {
            if (row.variant === 'added') added++;
            else if (row.variant === 'removed') removed++;
        }
        return { ...file, rows, added, removed, origAdded: undefined, origRemoved: undefined };
    }

    /** Row lists already sent to the highlighter, by array identity: a refresh hands over a new array. */
    const highlightedList = new WeakSet<DiffRow[]>();

    async function highlightFile(path: string, rows: DiffRow[]) {
        if (rows.length === 0) return;
        const htmls = await highlightLinesAsync(rows.map(r => r.text ?? ''), path);
        let byText = highlightCache.get(path);
        if (!byText) {
            byText = new SvelteMap<string, string>();
            highlightCache.set(path, byText);
        }
        rows.forEach((row, i) => {
            const html = htmls[i];
            if (html) storeBounded(byText, row.text ?? '', html, HIGHLIGHTS_PER_FILE);
        });
    }

    // Every file the panel is drawing gets one highlight pass — tracked, committed and untracked alike.
    $effect(() => {
        const open: Array<{ path: string; rows: DiffRow[] }> = [];
        for (const f of sortedCommittedFiles) {
            if (f.fileSize === undefined && isFileOpen(f.path)) open.push({ path: f.path, rows: mergedHalf(f).rows });
        }
        for (const f of [...sortedStagedFiles, ...sortedUnstagedFiles]) {
            if (f.fileSize === undefined && isFileOpen(f.path)) open.push({ path: f.path, rows: f.rows });
        }
        for (const u of sortedUnstagedUntracked) {
            if (u.fileSize === undefined && isFileOpen(u.path)) open.push({ path: u.path, rows: u.file.rows });
        }
        for (const { path, rows } of open) {
            if (highlightedList.has(rows)) continue;
            highlightedList.add(rows);
            void highlightFile(path, rows);
        }
    });

    function toggleBlock(id: string) {
        expandedBlocks = { ...expandedBlocks, [id]: !expandedBlocks[id] };
    }

    function toggleFile(path: string) {
        if (collapsedFiles.has(path)) {
            collapsedFiles.delete(path);
            // The section is already in view, so no reveal event fires.
            onEnsureRows?.(path);
        } else {
            collapsedFiles.add(path);
        }
        saveCollapsedFiles(collapsedFiles);
    }

    /** Modified, then Added, then Deleted, then Renamed; the path rule decides within a status. */
    function sortFilesByPath(files: DiffFile[]): DiffFile[] {
        const statusOrder = (f: DiffFile): number => {
            const { letter } = getStatusBadge(f);
            if (letter === 'M') return 0;
            if (letter === 'A') return 1;
            if (letter === 'D') return 2;
            return 3; // R (renamed)
        };
        return [...files].sort((a, b) => (statusOrder(a) - statusOrder(b)) || comparePathsRootLast(a, b));
    }

    type UntrackedEntry = { path: string; fileSize?: number; isBinary?: boolean; file: DiffFile; truncated?: boolean; origAdded?: number; loading?: boolean };

    function handleRowClick(filePath: string, lineNumber: number | null) {
        if (onLineClick && lineNumber != null) {
            onLineClick(filePath, lineNumber);
        }
    }

    /** A whole-section action. None runs while a write is in flight here: a second batch would be judged
     *  against an index the first is still moving. */
    function runSectionAction(section: 'staged' | 'unstaged') {
        if (busySection || pendingPaths.size > 0) return;
        if (section === 'staged') onUnstageAll?.();
        else onStageAll?.();
    }

    /**
     * What one binary file's "View image" button asks for, or null when there is nothing to ask: no
     * project named by the host, a format no browser paints, or a file the comparison removed.
     *
     * The host decides which commits each side is read from, because only it knows what the panel is
     * comparing. The defaults are what each section means when it says nothing.
     */
    function imageRequest(path: string, file: { isNewFile?: boolean; isDeleted?: boolean; origPath?: string }, section: DiffImageSection): DiffImageRequest | null {
        if (!imageSource || !isDisplayableImage(path)) return null;
        const sides = imageSides(file);
        if (!sides) return null;
        const refs = (section === 'committed' ? (imageSource.committed ?? imageSource.working) : imageSource.working) ?? {};
        return {
            path,
            displayPath: file.origPath ? `${file.origPath} → ${path}` : path,
            oldPath: file.origPath ?? '',
            oldRef: sides === 'compare' ? (refs.old ?? 'HEAD') : '',
            newRef: refs.new ?? (section === 'committed' ? 'HEAD' : ''),
        };
    }

    let imageModal = $state<DiffImageRequest | null>(null);

    /**
     * What one binary file's "Preview" button asks for, or null when nothing offers it. The refs follow
     * "View image" exactly: the panel decides which commits the two sides come from, and the extension
     * is handed one path and one ref and cannot ask for more.
     */
    function previewRequest(path: string, file: { isNewFile?: boolean; isDeleted?: boolean; origPath?: string }, section: DiffImageSection): DiffBinaryPreviewRequest | null {
        if (!imageSource || !imageSource.project) return null;
        const sides = imageSides(file);
        if (!sides) return null;
        if (!previewableBinary(path, uiInjector.getRegistrations(INJECTION_POINTS.BINARY_PREVIEW, {
            component: 'DiffViewer',
            projectId: imageSource.project,
            taskId: imageSource.task ?? '',
            repoPath: path,
            filePath: path,
        }))) return null;
        const refs = (section === 'committed' ? (imageSource.committed ?? imageSource.working) : imageSource.working) ?? {};
        return {
            path,
            displayPath: file.origPath ? `${file.origPath} → ${path}` : path,
            baseRef: sides === 'compare' ? (refs.old ?? 'HEAD') : '',
        };
    }

    let previewModal = $state<DiffBinaryPreviewRequest | null>(null);

    /**
     * What one archive row's "List contents" reads: the side of the comparison the section shows, the same
     * rule "View image" follows. A removed file has no new side, so nothing is offered for it.
     */
    function archiveRequest(path: string, file: { isDeleted?: boolean; origPath?: string }, section: DiffImageSection): DiffArchiveRequest | null {
        if (!imageSource || !isArchiveViewPath(path) || file.isDeleted) return null;
        const refs = (section === 'committed' ? (imageSource.committed ?? imageSource.working) : imageSource.working) ?? {};
        return {
            path,
            displayPath: file.origPath ? `${file.origPath} → ${path}` : path,
            ref: refs.new ?? (section === 'committed' ? 'HEAD' : ''),
        };
    }

    let archiveModal = $state<DiffArchiveRequest | null>(null);

</script>

<!-- One row of the diff, shared by the tracked and the untracked rendering.

     `slot` is the row's position in the gutter, which is what `hoveredRowKey` names: the gutter and
     the line column are two lists side by side, and a collapsed block holds a slot of its own, so
     its expanded rows start at the next one. `jumpTo` is the line a click opens, not the gutter number
     when the row was removed. Context rows carry no variant prefix of their own — only context lines are
     ever collapsed into a block. -->
{#snippet diffRow(path: string, row: DiffRow, slot: number, variantClass: string, jumpTo: number | null)}
    {@const highlighted = getHighlight(path, row.text ?? '')}
    <!-- The role and the tabindex are conditioned on the same test, which the a11y check cannot
         follow: a non-negative tabindex never appears without role="button" beside it. -->
    <!-- svelte-ignore a11y_no_noninteractive_tabindex -->
    <div
        class={['diff-row', variantClass]} class:diff-row-clickable={onLineClick && jumpTo != null}
        role={onLineClick && jumpTo != null ? 'button' : undefined}
        tabindex={onLineClick && jumpTo != null ? 0 : undefined}
        onclick={() => handleRowClick(path, jumpTo)}
        onkeydown={(e) => { if (onLineClick && jumpTo != null && (e.key === 'Enter' || e.key === ' ')) { e.preventDefault(); handleRowClick(path, jumpTo); } }}
        onmouseenter={() => { hoveredRowKey = `${path}:${slot}`; }}
        onmouseleave={() => { hoveredRowKey = ''; }}
    >
        <span class="diff-line-content">
            {#if row.variant === 'added'}
                <span class="diff-prefix">+</span>
            {:else if row.variant === 'removed'}
                <span class="diff-prefix">-</span>
            {:else}
                <span class="diff-prefix"> </span>
            {/if}
            {#if row.segments}
                <span class="diff-text">
                    {#each row.segments as seg}
                        <span class={['diff-segment', `diff-segment-${seg.tone}`]}>{seg.text}</span>
                    {/each}
                </span>
            {:else if highlighted}
                <span class="diff-text">{@html highlighted}</span>
            {:else}
                <span class="diff-text">{row.text || ' '}</span>
            {/if}
        </span>
    </div>
{/snippet}

<!-- A binary file the diff cannot show as text: its size, and the viewer it does have. -->
{#snippet binaryNotice(image: DiffImageRequest | null, archive: DiffArchiveRequest | null, size: number | undefined, preview: DiffBinaryPreviewRequest | null = null)}
    <div class="diff-binary-notice">
        <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
            <path d="M4 2h8a2 2 0 012 2v8a2 2 0 01-2 2H4a2 2 0 01-2-2V4a2 2 0 012-2z" stroke="currentColor" stroke-width="1.2"/>
            <path d="M6 6l4 4M10 6l-4 4" stroke="currentColor" stroke-width="1.2" stroke-linecap="round"/>
        </svg>
        <span>{size === undefined ? t('diff.binaryFile') : t('diff.binaryWithSize', { size: formatBytes(size) })}</span>
        {#if preview}
            <button type="button" class="chip-btn diff-preview-binary-btn" onclick={() => { previewModal = preview }}>{t('diff.previewBinary')}</button>
        {/if}
        {#if image}
            <button type="button" class="chip-btn diff-view-image-btn" onclick={() => { imageModal = image }}>{t('diff.viewImage')}</button>
        {/if}
        {#if archive}
            <button type="button" class="chip-btn diff-list-contents-btn" onclick={() => { archiveModal = archive }}>{t('diff.listContents')}</button>
        {/if}
    </div>
{/snippet}

{#snippet diffFileBody(path: string, items: DiffDisplayItem[], jumps: (number | null)[], truncated: boolean | undefined, onExpand: ((path: string) => void) | undefined, revertStaged: boolean | null = null)}
    <div class="diff-file-content">
        <div class="diff-file-body">
            <div class="diff-gutter">
                {#each items as item, i}
                    {#if item.type === 'row'}
                        <!-- The gutter answers to the pointer too: without it the control below vanishes
                             under the mouse on its way to it, because the row it lines up with is in the
                             other column. It is a layout cell, so it carries no role of its own. -->
                        <div role="presentation" class={['diff-gutter-row', `diff-row-${item.row.variant}`]} class:diff-gutter-hover={hoveredRowKey === `${path}:${i}`}
                             onmouseenter={() => { hoveredRowKey = `${path}:${i}`; }}
                             onmouseleave={() => { hoveredRowKey = ''; }}>
                            <span class="diff-line-num">
                                <span class="diff-line-num-text">{item.row.lineNumber || ''}</span>
                            </span>
                            {#if onRevertBlock && revertStaged !== null && item.row.block}
                                {@const running = revertingBlock === blockKey(path, item.row.block)}
                                <button
                                    type="button"
                                    class="diff-revert-block-btn"
                                    class:diff-revert-shown={showsRevert(path, items, i)}
                                    disabled={!!revertingBlock}
                                    aria-busy={running || undefined}
                                    aria-describedby={running ? busyId : undefined}
                                    title={t('git.revertBlock')}
                                    aria-label={t('git.revertBlock')}
                                    onclick={(e) => { e.stopPropagation(); onRevertBlock?.(path, item.row.block!, revertStaged); }}
                                >
                                    {#if running}
                                        <Spinner size={10} decorative />
                                    {:else}
                                        <UndoSign size={10} />
                                    {/if}
                                </button>
                            {/if}
                        </div>
                    {:else if item.type === 'collapsed'}
                        <div class="diff-gutter-row diff-gutter-collapse" class:diff-gutter-hover={hoveredRowKey === `${path}:${i}`}></div>
                        {#if expandedBlocks[item.block.id]}
                            {#each item.block.rows as row, ji}
                                <div class="diff-gutter-row diff-row-context" class:diff-gutter-hover={hoveredRowKey === `${path}:${i + 1 + ji}`}>
                                    <span class="diff-line-num">
                                        <span class="diff-line-num-text">{row.lineNumber || ''}</span>
                                    </span>
                                </div>
                            {/each}
                        {/if}
                    {/if}
                {/each}
            </div>
            <div class="diff-line-scroll">
                <div class="diff-line-content-wrapper">
                    {#each items as item, i}
                        {#if item.type === 'row'}
                            {@render diffRow(path, item.row, i, `diff-row-${item.row.variant}`, jumps[item.rowIndex])}
                        {:else if item.type === 'collapsed'}
                            {@const hidden = item.block.rows.length}
                            <button
                                type="button"
                                class="diff-collapse-btn"
                                aria-expanded={expandedBlocks[item.block.id]}
                                onclick={() => toggleBlock(item.block.id)}
                                onmouseenter={() => { hoveredRowKey = `${path}:${i}`; }}
                                onmouseleave={() => { hoveredRowKey = ''; }}
                                title={expandedBlocks[item.block.id]
                                    ? t('diff.hideLines', { count: hidden })
                                    : t('diff.showLines', { count: hidden })}
                            >
                                {#if expandedBlocks[item.block.id]}
                                    <svg width="10" height="10" viewBox="0 0 16 16" fill="none">
                                        <path d="M4 6l4 4 4-4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                                    </svg>
                                    {t('diff.hideLines', { count: hidden })}
                                {:else}
                                    <svg width="10" height="10" viewBox="0 0 16 16" fill="none">
                                        <path d="M4 4h8M4 8h8M4 12h8" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
                                    </svg>
                                    {t('diff.showLines', { count: hidden })}
                                {/if}
                            </button>
                            {#if expandedBlocks[item.block.id]}
                                {#each item.block.rows as row, ji}
                                    {@render diffRow(path, row, i + 1 + ji, 'diff-row-context', jumps[item.block.startIndex + ji])}
                                {/each}
                            {/if}
                        {/if}
                    {/each}
                </div>
            </div>
        </div>
        {#if truncated && onExpand}
            <button
                type="button"
                class="diff-expand-btn"
                onclick={() => onExpand(path)}
                title={t('diff.loadFullTitle')}
            >
                <svg width="12" height="12" viewBox="0 0 16 16" fill="none">
                    <path d="M4 6l4 4 4-4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
                {t('diff.showFull')}
            </button>
        {/if}
    </div>
{/snippet}

{#snippet diffFileEntry(file: DiffFile, isStaged: boolean, showStageBtn: boolean = true, section: DiffImageSection = 'working')}
    {@const isFileExpanded = isFileOpen(file.path)}
    {@const badge = getStatusBadge(file)}
    {@const image = imageRequest(file.path, file, section)}
    {@const archive = archiveRequest(file.path, file, section)}
    {@const preview = previewRequest(file.path, file, section)}
    <section class="diff-file-section diff-file-enter" {@attach registerFileSection(file.path)}
             {@attach fromAction(revealOnView, () => (visible: boolean) => revealFile(file.path, visible))}>
        <div class="diff-file-header-row">
            <button
                type="button"
                class="diff-file-header" class:diff-file-header-staged={isStaged} class:diff-file-header-unstaged={!isStaged}
                aria-expanded={isFileExpanded}
                onclick={() => toggleFile(file.path)}
            >
                <svg class="diff-chevron" class:expanded={isFileExpanded} width="12" height="12" viewBox="0 0 16 16" fill="none">
                    <path d="M6 4l4 4-4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
                <span class="diff-file-path" title={file.path}>
                    {#if file.origPath}
                        {truncatePath(file.origPath)} → {truncatePath(file.path)}
                    {:else}
                        {truncatePath(file.path)}
                    {/if}
                </span>
                {#if !file.isBinary}
                    <span class="diff-file-stats">
                        <span class="diff-added">+{file.origAdded ?? file.added}</span>
                        <span class="diff-removed">-{file.origRemoved ?? file.removed}</span>
                    </span>
                {/if}
            </button>
            <span class="diff-status-badge" style="color: {badge.color}" title={badge.letter === 'M' ? t('git.status.modified') : badge.letter === 'R' ? t('git.status.renamed') : badge.letter === 'D' ? t('git.status.deleted') : badge.letter === 'A' ? t('git.status.added') : t('git.status.modified')}>{badge.letter}</span>
            {#if onStageFile && showStageBtn}
                {@const pending = pendingPaths.has(file.path)}
                <button type="button" class="diff-stage-btn" disabled={pending} aria-busy={pending || undefined} aria-describedby={pending ? busyId : undefined} onclick={() => onStageFile(file.path, !isStaged)} title={isStaged ? t('diff.unstageChangesTitle') : t('diff.stageChangesTitle')}>
                    {#if pending}
                        <Spinner size={12} decorative />
                    {:else}
                        <StageSign stage={!isStaged} size={12} />
                    {/if}
                </button>
            {/if}
        </div>
        {#if isFileExpanded}
            <div class="diff-file-slide" transition:slide={{ duration: 200 }}>
                {#if file.isBinary || file.fileSize}
                <div class="diff-file-content">
                    <div class="diff-gutter">
                        <div class="diff-gutter-spacer"></div>
                    </div>
                    <div class="diff-line-scroll">
                        <div class="diff-line-content-wrapper">
                            {#if file.isBinary}
                                {@render binaryNotice(image, archive, file.fileSize, preview)}
                            {:else if file.fileSize}
                            <div class="diff-large-file-notice">
                                <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                                    <path d="M3 2h10l1 1v11a1 1 0 01-1 1H3a1 1 0 01-1-1V3a1 1 0 011-1z" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round" opacity="0.5"/>
                                    <path d="M6 6h4M6 8h4M6 10h2" stroke="currentColor" stroke-width="1" stroke-linecap="round" opacity="0.4"/>
                                </svg>
                                <span>{t('diff.largeWithSize', { size: formatBytes(file.fileSize), added: file.origAdded ?? file.added, removed: file.origRemoved ?? file.removed })}</span>
                            </div>
                            {/if}
                        </div>
                    </div>
                </div>
            {:else if file.rows.length === 0 && (file.rowsState === 'pending' || file.rowsState === 'loading')}
                <div class="diff-file-content">
                    <div class="diff-line-scroll">
                        <div class="diff-line-content-wrapper">
                            <div class="diff-loading">
                                <Spinner decorative />
                                <span>{t('diff.shared.loading')}</span>
                            </div>
                        </div>
                    </div>
                </div>
            {:else if file.rows.length === 0 && file.rowsState === 'failed'}
                <div class="diff-file-content">
                    <div class="diff-line-scroll">
                        <div class="diff-line-content-wrapper">
                            <button type="button" class="diff-expand-btn diff-expand-center"
                                    onclick={() => onEnsureRows?.(file.path, true)}>
                                {t('diff.shared.retry')}
                            </button>
                        </div>
                    </div>
                </div>
            {:else if file.rows.length === 0 && file.origPath}
                <div class="diff-file-content">
                    <div class="diff-line-scroll">
                        <div class="diff-line-content-wrapper">
                            <div class="diff-renamed-notice">
                                <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                                    <path d="M2 5h9M8 2l3 3-3 3" stroke="currentColor" stroke-width="1.2" stroke-linecap="round" stroke-linejoin="round" opacity="0.4"/>
                                    <path d="M5 11h9M11 8l3 3-3 3" stroke="currentColor" stroke-width="1.2" stroke-linecap="round" stroke-linejoin="round" opacity="0.4"/>
                                </svg>
                                <span>{t('diff.renamedFile', { from: file.origPath, to: file.path })}</span>
                            </div>
                        </div>
                    </div>
                </div>
            {:else if file.rows.length === 0}
                <div class="diff-file-content">
                    <div class="diff-line-scroll">
                        <div class="diff-line-content-wrapper">
                            <div class="diff-empty-file-notice">
                                <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                                    <path d="M3 2h6l4 4v8a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V3a1 1 0 0 1 1-1z" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round" opacity="0.3"/>
                                    <path d="M9 2v4h4" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round" opacity="0.3"/>
                                </svg>
                                <span>{t('diff.emptyFile')}</span>
                            </div>
                        </div>
                    </div>
                </div>
            {:else}
                {@const items = buildDisplayItems(file.rows)}
                {@const jumps = jumpTargets(file.rows)}
                {@render diffFileBody(file.path, items, jumps, file.truncated, onExpandFile, section === 'committed' ? null : isStaged)}
                {/if}
            </div>
        {/if}
    </section>
{/snippet}

{#snippet untrackedFileEntry(entry: { path: string; fileSize?: number; isBinary?: boolean; file: DiffFile; truncated?: boolean; origAdded?: number; loading?: boolean }, isStaged: boolean)}
    {@const ufile = entry.file}
    {@const isUntrackedExpanded = isFileOpen(entry.path)}
    {@const isLarge = entry.fileSize !== undefined}
    {@const isBin = !!entry.isBinary}
    {@const image = isBin ? imageRequest(entry.path, { isNewFile: true }, 'working') : null}
    {@const archive = isBin ? archiveRequest(entry.path, {}, 'working') : null}
    {@const preview = isBin ? previewRequest(entry.path, { isNewFile: true }, 'working') : null}
    <section class="diff-file-section diff-file-section-untracked diff-file-enter" {@attach registerFileSection(entry.path)}
             {@attach fromAction(revealOnView, () => (visible: boolean) => revealFile(entry.path, visible))}>
        <div class="diff-file-header-row">
            <button
                type="button"
                class="diff-file-header" class:diff-file-header-staged={isStaged} class:diff-file-header-unstaged={!isStaged}
                aria-expanded={isUntrackedExpanded}
                onclick={() => toggleFile(entry.path)}
            >
                <svg class="diff-chevron" class:expanded={isUntrackedExpanded} width="12" height="12" viewBox="0 0 16 16" fill="none">
                    <path d="M6 4l4 4-4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
                <span class="diff-file-path" title={entry.path}>{truncatePath(entry.path)}</span>
                {#if isLarge && !isBin}
                    <span class="diff-file-stats">
                        <span class="diff-large-size">{formatBytes(entry.fileSize ?? 0)}</span>
                    </span>
                {:else if !isBin && (entry.origAdded ?? ufile.added ?? 0) > 0}
                    <span class="diff-file-stats">
                        <span class="diff-added">+{entry.origAdded ?? ufile.added ?? 0}</span>
                    </span>
                {/if}
            </button>
            <span class="diff-untracked-badge">{t('diff.untracked')}</span>
            <span class="diff-status-badge diff-status-added" title={t('git.status.added')}>{t('diff.badgeAdded')}</span>
            {#if onStageFile}
                {@const pending = pendingPaths.has(entry.path)}
                <button type="button" class="diff-stage-btn" disabled={pending} aria-busy={pending || undefined} aria-describedby={pending ? busyId : undefined} onclick={() => onStageFile(entry.path, !isStaged)} title={isStaged ? t('diff.unstageFileTitle') : t('diff.stageFileTitle')}>
                    {#if pending}
                        <Spinner size={12} decorative />
                    {:else}
                        <StageSign stage={!isStaged} size={12} />
                    {/if}
                </button>
            {/if}
        </div>
        {#if isUntrackedExpanded}
            <div class="diff-file-slide" transition:slide={{ duration: 200 }}>
                {#if isLarge}
                <div class="diff-file-content">
                    <div class="diff-gutter">
                        <div class="diff-gutter-spacer"></div>
                    </div>
                    <div class="diff-line-scroll">
                        <div class="diff-line-content-wrapper">
                            {#if isBin}
                                {@render binaryNotice(image, archive, entry.fileSize, preview)}
                            {:else}
                            <div class="diff-large-file-notice">
                                <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                                    <path d="M3 2h10l1 1v11a1 1 0 01-1 1H3a1 1 0 01-1-1V3a1 1 0 011-1z" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round" opacity="0.5"/>
                                    <path d="M6 6h4M6 8h4M6 10h2" stroke="currentColor" stroke-width="1" stroke-linecap="round" opacity="0.4"/>
                                </svg>
                                <span>{t('diff.largeFile', { size: formatBytes(entry.fileSize ?? 0) })}</span>
                            </div>
                            {/if}
                        </div>
                    </div>
                </div>
            {:else if ufile.rows.length > 0}
                {@const uitems = buildDisplayItems(ufile.rows)}
                {@const ujumps = jumpTargets(ufile.rows)}
                {@render diffFileBody(entry.path, uitems, ujumps, entry.truncated, onExpandUntracked)}
            {:else if ufile.added > 0 && !entry.loading}
                <div class="diff-file-content">
                    <div class="diff-line-scroll">
                        <div class="diff-line-content-wrapper">
                            <button type="button" class="diff-expand-btn diff-expand-center" onclick={() => onExpandUntracked?.(entry.path)}>
                                {t('diff.loadLines', { count: ufile.added })}
                            </button>
                        </div>
                    </div>
                </div>
            {:else if entry.loading}
                <div class="diff-file-content">
                    <div class="diff-line-scroll">
                        <div class="diff-line-content-wrapper">
                            <div class="diff-loading">
                                <Spinner decorative />
                                <span>{t('diff.shared.loading')}</span>
                            </div>
                        </div>
                    </div>
                </div>
            {:else if ufile.added === 0 && ufile.rows.length === 0}
                <div class="diff-file-content">
                    <div class="diff-line-scroll">
                        <div class="diff-line-content-wrapper">
                            <div class="diff-empty-file-notice">
                                <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                                    <path d="M3 2h6l4 4v8a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V3a1 1 0 0 1 1-1z" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round" opacity="0.3"/>
                                    <path d="M9 2v4h4" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round" opacity="0.3"/>
                                </svg>
                                <span>{t('diff.emptyFile')}</span>
                            </div>
                        </div>
                    </div>
                </div>
                {/if}
            </div>
        {/if}
    </section>
{/snippet}


{#if !hasContent}
    <div class="diff-empty">
        {#if loading}
            <div class="diff-loading diff-loading-center">
                <Spinner decorative />
                <span>{t('diff.loadingChanges')}</span>
            </div>
        {:else}
            <svg width="24" height="24" viewBox="0 0 16 16" fill="none">
                <path d="M3 2h6l4 4v8a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V3a1 1 0 0 1 1-1z" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round" opacity="0.3"/>
                <path d="M9 2v4h4" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round" opacity="0.3"/>
            </svg>
            <p>{emptyTitle}</p>
        {/if}
    </div>
{:else}
    <div class="diff-scroll">
        <div class="diff-content-wrapper">

        <!-- The banner shown while the diff refreshes, as after a thread switch -->
        {#if loading}
        <div class="diff-loading-banner">
            <Spinner decorative />
            <span>{t('diff.loadingChanges')}</span>
        </div>
        {/if}

        <!-- Names the wait for the controls a spinner has replaced. -->
        {#if busyLabel}
            <span id={busyId} class="sr-only">{busyLabel}</span>
        {/if}

        {#if stagedCount > 0}
        <div class="diff-section">
            <button class="diff-section-header diff-section-staged" type="button" aria-expanded={!isSectionCollapsed('staged')} onclick={() => toggleSection('staged')} title={isSectionCollapsed('staged') ? t('diff.expandSection', { name: t('diff.staged') }) : t('diff.collapseSection', { name: t('diff.staged') })}>
                <svg class="diff-section-chevron" class:expanded={!isSectionCollapsed('staged')} width="12" height="12" viewBox="0 0 16 16" fill="none">
                    <path d="M6 4l4 4-4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
                <span class="diff-section-title">{t('diff.staged')}</span>
                <span class="diff-section-stats">
                    <span class="diff-added">+{stagedAdditions}</span>
                    <span class="diff-removed">-{stagedDeletions}</span>
                </span>
                <span class="diff-section-count">{t('diff.shared.file', { count: stagedCount })}</span>
                {#if onUnstageAll}
                <span class="diff-section-action" role="button" tabindex="0" aria-busy={busySection === 'staged' || undefined} aria-describedby={busySection === 'staged' ? busyId : undefined} onclick={(e) => { e.stopPropagation(); runSectionAction('staged'); }} onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); e.stopPropagation(); runSectionAction('staged'); } }} title={t('diff.unstageAllAria')} aria-label={t('diff.unstageAllAria')}>
                    {#if busySection === 'staged'}
                        <Spinner size={12} decorative />
                    {:else}
                        <StageSign stage={false} size={12} />
                    {/if}
                </span>
                {/if}
            </button>
            <div class="diff-section-body">
                {#each sortedStagedFiles as file (file.path)}
                    {@render diffFileEntry(file, true)}
                {/each}
            </div>
        </div>
        {/if}

        {#if unstagedCount > 0}
        <div class="diff-section">
            <button class="diff-section-header diff-section-unstaged" type="button" aria-expanded={!isSectionCollapsed('unstaged')} onclick={() => toggleSection('unstaged')} title={isSectionCollapsed('unstaged') ? t('diff.expandSection', { name: unstagedTitle }) : t('diff.collapseSection', { name: unstagedTitle })}>
                <svg class="diff-section-chevron" class:expanded={!isSectionCollapsed('unstaged')} width="12" height="12" viewBox="0 0 16 16" fill="none">
                    <path d="M6 4l4 4-4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
                <span class="diff-section-title">{unstagedTitle}</span>
                <span class="diff-section-stats">
                    <span class="diff-added">+{unstagedAdditions}</span>
                    <span class="diff-removed">-{unstagedDeletions}</span>
                </span>
                <span class="diff-section-count">{t('diff.shared.file', { count: unstagedCount })}</span>
                {#if onStageAll}
                <span class="diff-section-action" role="button" tabindex="0" aria-busy={busySection === 'unstaged' || undefined} aria-describedby={busySection === 'unstaged' ? busyId : undefined} onclick={(e) => { e.stopPropagation(); runSectionAction('unstaged'); }} onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); e.stopPropagation(); runSectionAction('unstaged'); } }} title={t('diff.stageAllAria')} aria-label={t('diff.stageAllAria')}>
                    {#if busySection === 'unstaged'}
                        <Spinner size={12} decorative />
                    {:else}
                        <StageSign stage size={12} />
                    {/if}
                </span>
                {/if}
            </button>
            <div class="diff-section-body">
                {#each sortedUnstagedFiles as file (file.path)}
                    {@render diffFileEntry(file, false)}
                {/each}

                {#each sortedUnstagedUntracked as entry (entry.path)}
                    {@render untrackedFileEntry(entry, false)}
                {/each}
            </div>
        </div>
        {/if}

        {#if sortedCommittedFiles.length > 0}
        <div class="diff-section">
            <button class="diff-section-header diff-section-merged" type="button" aria-expanded={!isSectionCollapsed('committed')} onclick={() => toggleSection('committed')} title={isSectionCollapsed('committed') ? t('diff.expandSection', { name: mergedLabel }) : t('diff.collapseSection', { name: mergedLabel })}>
                <svg class="diff-section-chevron" class:expanded={!isSectionCollapsed('committed')} width="12" height="12" viewBox="0 0 16 16" fill="none">
                    <path d="M6 4l4 4-4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
                <span class="diff-section-title">{mergedLabel}</span>
                <span class="diff-section-stats">
                    <span class="diff-added">+{committedTotals.added}</span>
                    <span class="diff-removed">-{committedTotals.removed}</span>
                </span>
                <span class="diff-section-count">{t('diff.shared.file', { count: sortedCommittedFiles.length })}</span>
            </button>
            <div class="diff-section-body">
                {#each sortedCommittedFiles as file (file.path)}
                    {@render diffFileEntry(mergedHalf(file), false, false, 'committed')}
                {/each}
            </div>
        </div>
        {/if}

        </div>
    </div>
{/if}

{#if imageModal && imageSource}
    <ImageDiffModal
        project={imageSource.project}
        task={imageSource.task ?? ''}
        path={imageModal.path}
        displayPath={imageModal.displayPath}
        oldPath={imageModal.oldPath}
        oldRef={imageModal.oldRef}
        newRef={imageModal.newRef}
        onClose={() => { imageModal = null; }}
    />
{/if}

{#if previewModal && imageSource}
    <BinaryPreviewModal
        project={imageSource.project}
        task={imageSource.task ?? ''}
        path={previewModal.path}
        displayPath={previewModal.displayPath}
        baseRef={previewModal.baseRef}
        onClose={() => { previewModal = null; }}
    />
{/if}

{#if archiveModal && imageSource}
    <ArchiveModal
        project={imageSource.project}
        task={imageSource.task ?? ''}
        path={archiveModal.path}
        displayPath={archiveModal.displayPath}
        ref={archiveModal.ref}
        onClose={() => { archiveModal = null; }}
    />
{/if}

<style>
    /* Diff viewer styles — see $lib/styles/diff-viewer.css */
</style>
