<script lang="ts">
    import type { GitCommit } from '$lib/types';
    import type { DiffFile, DiffImageRequest, DiffArchiveRequest } from '$lib/types/diff';
    import { buildSideBySideRows, truncatePath } from '$lib/utils/diff-parser';
    import type { SideBySideRow } from '$lib/utils/diff-parser';
    import { diffOpensExpanded, isTruncated, truncatedRows, truncateIndex } from '$lib/utils/diff-fit';
    import { isDisplayableImage, imageSides } from '$lib/utils/diff-image';
    import { isArchiveViewPath } from '$lib/utils/archive-file';
    import ImageDiffModal from './ImageDiffModal.svelte';
    import ArchiveModal from './ArchiveModal.svelte';
    import { highlightLinesAsync } from '$lib/highlighter';
    // The colors of the highlighted spans below. This overlay's side-by-side columns put that HTML straight
    // into .diff-line-content (no .diff-text wrapper), so it reads the shared table instead of carrying a
    // copy of its own.
    import '$lib/styles/token-colors.css';
    import '$lib/styles/diff-viewer.css';
    import { escapeHtml } from '$lib/utils/format';
    import { formatDateTime, formatDate } from '$lib/utils/format-time';
    import { t } from '$lib/i18n';
    import Icon from './Icon.svelte';
    import closeIcon from '$lib/assets/icons/close.svg?raw';
    import { slide } from 'svelte/transition';
    import { useClickOutside } from '$lib/composables/use-click-outside.svelte';

    interface Props {
        commit: GitCommit;
        /** Already parsed by the server — see toDiffFiles in $lib/api/git. */
        files: DiffFile[];
        loading: boolean;
        /** Where a binary file's bytes are read from. */
        projectId: string;
        /** Task whose worktree the commit came from. */
        taskId?: string;
        onClose: () => void;
        onNavigate: (direction: 'prev' | 'next') => void;
        onFileSelected: (path: string) => void;
        hasPrev: boolean;
        hasNext: boolean;
        isMobile?: boolean;
    }

    let { commit, files: diffFiles, loading, projectId, taskId, onClose, onNavigate, onFileSelected, hasPrev, hasNext, isMobile }: Props = $props();
    let hasContent = $derived(diffFiles.length > 0);

    /**
     * What a binary file's "View image" asks for, or null when there is nothing to ask. The two sides
     * are the commit's own two ends: its parent against it for a file it changed, one side for a file it
     * created, nothing for one it deleted.
     */
    function imageRequest(file: DiffFile, cleanPath: string): DiffImageRequest | null {
        if (!projectId || !isDisplayableImage(cleanPath)) return null;
        const sides = imageSides(file);
        if (!sides) return null;
        return {
            path: cleanPath,
            displayPath: cleanPath,
            oldPath: file.origPath ? formatPath(file.origPath) : '',
            oldRef: sides === 'compare' ? (commit.parents?.[0] ?? '') : '',
            newRef: commit.hash,
        };
    }

    let imageModal = $state<DiffImageRequest | null>(null);

    /**
     * What a binary archive row's "List contents" asks for: this commit, the only side a commit's diff has.
     * A file the commit removed has no such side, so nothing is offered for it.
     */
    function archiveRequest(file: DiffFile, cleanPath: string): DiffArchiveRequest | null {
        if (!projectId || !isArchiveViewPath(cleanPath) || file.isDeleted) return null;
        return { path: cleanPath, displayPath: cleanPath, ref: commit.hash };
    }

    let archiveModal = $state<DiffArchiveRequest | null>(null);

    /** The syntax highlight cache: path -> Map<lineText, highlightedHtml>. An $effect fills it, and the
     * language packages are loaded lazily. */
    let highlightMap = $state<Record<string, Map<string, string>>>({});

    // Only open files are highlighted: a collapsed section shows no line, so a commit that starts
    // collapsed pays for no parse. A path is highlighted once per commit, so reopening it is a lookup.
    // The run token drops a pass whose commit has moved on, which would otherwise answer for rows it
    // never read.
    let highlightRun = 0;
    let highlightedCommit = '';
    $effect(() => {
        const files = diffFiles;
        const hash = commit.hash;
        if (hash !== highlightedCommit) {
            highlightedCommit = hash;
            highlightRun++;
            highlightMap = {};
        }
        const pending = files.filter((f) => !isFileCollapsed(f.path) && !(formatPath(f.path) in highlightMap));
        // An empty pass must not write: a new object here would re-run this effect forever.
        if (pending.length === 0) return;
        const run = highlightRun;
        (async () => {
            const added: Record<string, Map<string, string>> = {};
            for (const file of pending) {
                const cleanPath = formatPath(file.path);
                // Collect old lines (removed + context in order)
                const oldLines: string[] = [];
                const newLines: string[] = [];
                for (const row of file.rows) {
                    if (row.variant === 'removed') oldLines.push(row.text ?? '');
                    else if (row.variant === 'context') { oldLines.push(row.text ?? ''); newLines.push(row.text ?? ''); }
                    else if (row.variant === 'added') newLines.push(row.text ?? '');
                }
                const oldHtmls = oldLines.length ? await highlightLinesAsync(oldLines, cleanPath) : [];
                const newHtmls = newLines.length ? await highlightLinesAsync(newLines, cleanPath) : [];
                const map = new Map<string, string>();
                for (let i = 0; i < oldLines.length; i++) {
                    if (oldHtmls[i]) map.set(oldLines[i], oldHtmls[i]);
                }
                for (let i = 0; i < newLines.length; i++) {
                    if (newHtmls[i]) map.set(newLines[i], newHtmls[i]);
                }
                added[cleanPath] = map;
            }
            if (run !== highlightRun) return;
            highlightMap = { ...highlightMap, ...added };
        })();
    });

    function getHighlighted(path: string, text: string): string {
        if (!text) return '';
        return highlightMap[formatPath(path)]?.get(text) || '';
    }

    // Only an open file's rows are built: the collapsed branch reads none of them.
    let fileRows = $derived.by(() => {
        const result: Record<string, SideBySideRow[]> = {};
        for (const file of diffFiles) {
            if (isFileCollapsed(file.path)) continue;
            const rows = isExpanded(file.path) ? file.rows : truncatedRows(file.rows);
            result[file.path] = buildSideBySideRows(rows);
        }
        return result;
    });

    // Which truncated files are fully expanded.
    let expandedFiles = $state<Set<string>>(new Set());

    function toggleExpand(path: string) {
        const next = new Set(expandedFiles);
        if (next.has(path)) {
            next.delete(path);
        } else {
            next.add(path);
        }
        expandedFiles = next;
    }

    function isExpanded(path: string): boolean {
        return expandedFiles.has(path);
    }

    /** filesScroll is the reading area the starting state is measured against. */
    let filesScroll = $state<HTMLDivElement | null>(null);

    /** collapseOverride is the reader's own choice, recorded against the commit they were reading.
     *  null means they have not touched the panel, so its size still decides. */
    let collapseOverride = $state<{ hash: string; paths: Set<string> } | null>(null);

    // The starting state is derived, not an effect that seeds a store: the row builder, the highlight
    // pass and the file headers all read it, and one answer must hold from the first render. The height
    // is read, not watched, so resizing the pane cannot collapse what the reader opened.
    let collapsedFiles = $derived.by(() => {
        if (collapseOverride && collapseOverride.hash === commit.hash) return collapseOverride.paths;
        if (diffOpensExpanded(diffFiles, filesScroll?.clientHeight ?? 0, !useUnifiedView)) return new Set<string>();
        return new Set(diffFiles.map((f) => f.path));
    });

    /** allCollapsed is false while any file is open, so one press collapses what is left. */
    let allCollapsed = $derived(diffFiles.length > 0 && diffFiles.every((f) => collapsedFiles.has(f.path)));

    function setAllCollapsed(collapsed: boolean) {
        collapseOverride = { hash: commit.hash, paths: collapsed ? new Set(diffFiles.map((f) => f.path)) : new Set<string>() };
    }

    function toggleFile(path: string) {
        const next = new Set(collapsedFiles);
        if (next.has(path)) {
            next.delete(path);
        } else {
            next.add(path);
        }
        collapseOverride = { hash: commit.hash, paths: next };
    }

    function isFileCollapsed(path: string): boolean {
        return collapsedFiles.has(path);
    }

    /** displayPath strips the a/b/ prefix from a file path. */
    function formatPath(path: string): string {
        return path.replace(/^[ab]\//, '');
    }

    function handleFileClick(path: string) {
        onFileSelected(formatPath(path));
    }

    function handleKeydown(e: KeyboardEvent) {
        if (e.key === 'ArrowLeft' && hasNext) {
            e.preventDefault();
            onNavigate('next');
        } else if (e.key === 'ArrowRight' && hasPrev) {
            e.preventDefault();
            onNavigate('prev');
        }
    }

    let totalAdded = $derived(diffFiles.reduce((sum, f) => sum + f.added, 0));
    let totalRemoved = $derived(diffFiles.reduce((sum, f) => sum + f.removed, 0));

    let showFullMessage = $state(false);
    // svelte-ignore non_reactive_update — DOM ref via bind:this
    let subjectBtnEl: HTMLButtonElement | null = null;
    let copiedHash = $state(false);

    async function handleCopyHash() {
        try {
            await navigator.clipboard.writeText(commit.hash);
            copiedHash = true;
            setTimeout(() => { copiedHash = false; }, 1500);
        } catch (e) {
            console.error('Failed to copy hash:', e);
        }
    }
    let hasBody = $derived.by(() => commit.body && commit.body.length > 0);
    let fullMessage = $derived.by(() => {
        const parts = [commit.subject];
        if (commit.body && commit.body.length > 0) parts.push('', commit.body);
        return parts.join('\n');
    });

    // The diff view mode: 'split' (side by side) or 'unified' (one column). Mobile is always unified; a
    // desktop starts split and has a toggle.
    let diffMode = $state<'split' | 'unified'>('split');
    let useUnifiedView = $derived(!!isMobile || diffMode === 'unified');

    function toggleDiffMode() {
        diffMode = diffMode === 'split' ? 'unified' : 'split';
    }

    useClickOutside(() => subjectBtnEl, () => { showFullMessage = false; }, { event: 'click' });

    // Side-by-side horizontal scroll sync, per file. Each file section has its own pair of scroll columns,
    // and each pair syncs on its own. bind:this uses object member expressions, which Svelte accepts inside
    // {#each} loops.
    let scrollLefts = $state<Record<string, HTMLDivElement | undefined>>({});
    let scrollRights = $state<Record<string, HTMLDivElement | undefined>>({});
    let syncingScroll = $state(false);
    // Store listener references per file for cleanup
    let scrollListeners = new Map<string, { onLeft: EventListener; onRight: EventListener }>();

    $effect(() => {
        const _lefts = scrollLefts;
        const _rights = scrollRights;
        // Find all keys where both sides are present
        const readyKeys: string[] = [];
        for (const key in _lefts) {
            if (_lefts[key] && _rights[key]) {
                readyKeys.push(key);
            }
        }
        // The listeners of the pairs that are ready.
        for (const key of readyKeys) {
            if (scrollListeners.has(key)) continue; // already attached
            const left = _lefts[key]!;
            const right = _rights[key]!;
            const onLeftScroll: EventListener = () => {
                if (syncingScroll) return;
                syncingScroll = true;
                right.scrollLeft = left.scrollLeft;
                syncingScroll = false;
            };
            const onRightScroll: EventListener = () => {
                if (syncingScroll) return;
                syncingScroll = true;
                left.scrollLeft = right.scrollLeft;
                syncingScroll = false;
            };
            left.addEventListener('scroll', onLeftScroll);
            right.addEventListener('scroll', onRightScroll);
            scrollListeners.set(key, { onLeft: onLeftScroll, onRight: onRightScroll });
        }
        return () => {
            // Only the listeners this effect run added are removed.
            for (const key of readyKeys) {
                const l = scrollListeners.get(key);
                if (l) {
                    if (_lefts[key]) _lefts[key]!.removeEventListener('scroll', l.onLeft);
                    if (_rights[key]) _rights[key]!.removeEventListener('scroll', l.onRight);
                    scrollListeners.delete(key);
                }
            }
        };
    });
</script>

<div class="commit-diff-overlay" role="dialog" tabindex="-1" onkeydown={handleKeydown}>
    <div class="diff-header">
        <div class="diff-header-left">
            <button class="close-btn" onclick={onClose} title={t('diff.closeDiffAria')} aria-label={t('diff.closeDiffAria')}>
                <Icon src={closeIcon} width={14} height={14} />
            </button>
            <div class="diff-commit-info">
                {#if hasBody}
                    <button
                        type="button"
                        class="diff-commit-subject-btn"
                        class:expanded={showFullMessage}
                        bind:this={subjectBtnEl}
                        onclick={() => { showFullMessage = !showFullMessage; }}
                        title={t('diff.fullMessageTitle')}
                    >
                        <span class="diff-commit-subject" title={commit.subject}>{commit.subject}</span>
                        <svg class="diff-subject-caret" width="12" height="12" viewBox="0 0 16 16" fill="none">
                            <path d="M4 6l4 4 4-4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                        </svg>
                    </button>
                    {#if showFullMessage}
                        <div class="diff-commit-body-tooltip" transition:slide={{ duration: 200 }}>
                            <pre>{fullMessage}</pre>
                        </div>
                    {/if}
                {:else}
                    <span class="diff-commit-subject" title={commit.subject}>{commit.subject}</span>
                {/if}
                <span class="diff-commit-hash-wrapper">
                    <span class="diff-commit-hash" title={commit.hash}>{commit.short}</span>
                    <button class="diff-hash-copy-btn" class:copied={copiedHash} onclick={handleCopyHash} aria-label={t('diff.copyHashAria')} title={t('diff.copyHashTitle')}>
                        <svg class="icon" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                            <rect x="9" y="9" width="13" height="13" rx="2" ry="2"/>
                            <path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/>
                        </svg>
                        <span class="check">✓</span>
                    </button>
                </span>
                {#if commit.date}
                    <span class="diff-commit-date" title={formatDateTime(commit.date)}>{formatDate(commit.date)}</span>
                {/if}
            </div>
            {#if hasContent}
                <button
                    type="button"
                    class="diff-summary"
                    aria-expanded={!allCollapsed}
                    title={allCollapsed ? t('diff.expandAllFiles') : t('diff.collapseAllFiles')}
                    onclick={() => setAllCollapsed(!allCollapsed)}
                >
                    <svg class="diff-section-chevron" class:expanded={!allCollapsed} width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                        <path d="M6 4l4 4-4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                    </svg>
                    {#if totalAdded > 0}
                        <span class="diff-stat-added">+{totalAdded}</span>
                    {/if}
                    {#if totalRemoved > 0}
                        <span class="diff-stat-removed">-{totalRemoved}</span>
                    {/if}
                    <span class="diff-file-count">{t('diff.shared.file', { count: diffFiles.length })}</span>
                </button>
            {/if}
        </div>
        {#if !isMobile}
            <button class="diff-mode-toggle" onclick={toggleDiffMode} title={diffMode === 'split' ? t('diff.toUnifiedAria') : t('diff.toSplitAria')} aria-label={diffMode === 'split' ? t('diff.toUnifiedAria') : t('diff.toSplitAria')}>
                {#if diffMode === 'split'}
                    <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                        <line x1="2" y1="4" x2="14" y2="4" stroke="currentColor" stroke-width="1.2" stroke-linecap="round"/>
                        <line x1="2" y1="8" x2="14" y2="8" stroke="currentColor" stroke-width="1.2" stroke-linecap="round"/>
                        <line x1="2" y1="12" x2="14" y2="12" stroke="currentColor" stroke-width="1.2" stroke-linecap="round"/>
                    </svg>
                {:else}
                    <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                        <rect x="1" y="2" width="6" height="12" rx="1" stroke="currentColor" stroke-width="1.2"/>
                        <rect x="9" y="2" width="6" height="12" rx="1" stroke="currentColor" stroke-width="1.2"/>
                    </svg>
                {/if}
            </button>
        {/if}
    </div>

    <div class="diff-body">
        {#if loading}
            <div class="diff-loading-center">{t('diff.loadingDiff')}</div>
        {:else if !hasContent}
            <div class="diff-empty-center">{t('diff.noChangesInCommit')}</div>
        {:else}
            <div class="diff-files-scroll" bind:this={filesScroll}>
                {#each diffFiles as file}
                    {@const collapsed = isFileCollapsed(file.path)}
                    {@const cleanPath = formatPath(file.path)}
                    {@const image = imageRequest(file, cleanPath)}
                    {@const archive = archiveRequest(file, cleanPath)}
                    <section class="diff-file-section">
                        <button
                            type="button"
                            class="diff-file-header"
                            aria-expanded={!collapsed}
                            onclick={() => toggleFile(file.path)}
                        >
                            <svg class="diff-chevron" class:expanded={!collapsed} width="12" height="12" viewBox="0 0 16 16" fill="none">
                                <path d="M6 4l4 4-4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                            </svg>
                            <span class="diff-file-path" title={cleanPath}>{truncatePath(cleanPath)}</span>
                            <span class="diff-file-stats">
                                {#if file.added > 0}
                                    <span class="diff-stat-added">+{file.added}</span>
                                {/if}
                                {#if file.removed > 0}
                                    <span class="diff-stat-removed">-{file.removed}</span>
                                {/if}
                            </span>
                        </button>

                        {#if !collapsed}
                            <div class="diff-file-slide" transition:slide={{ duration: 200 }}>
                                {#if file.rows.length === 0}
                                {#if file.isBinary}
                                    <div class="diff-binary-notice">
                                        {t('diff.binaryFile')}
                                        {#if image}
                                            <button type="button" class="chip-btn diff-view-image-btn" onclick={() => { imageModal = image }}>{t('diff.viewImage')}</button>
                                        {/if}
                                        {#if archive}
                                            <button type="button" class="chip-btn diff-list-contents-btn" onclick={() => { archiveModal = archive }}>{t('diff.listContents')}</button>
                                        {/if}
                                    </div>
                                {:else if file.isDeleted}
                                    <div class="diff-deleted-notice">{t('diff.deletedFile')}</div>
                                {:else if file.isNewFile}
                                    <div class="diff-empty-file-notice">{t('diff.emptyFile')}</div>
                                {:else}
                                    <div class="diff-binary-notice">
                                        {t('diff.binaryFile')}
                                        {#if image}
                                            <button type="button" class="chip-btn diff-view-image-btn" onclick={() => { imageModal = image }}>{t('diff.viewImage')}</button>
                                        {/if}
                                        {#if archive}
                                            <button type="button" class="chip-btn diff-list-contents-btn" onclick={() => { archiveModal = archive }}>{t('diff.listContents')}</button>
                                        {/if}
                                    </div>
                                {/if}
                            {:else if useUnifiedView}
                                {@const unifiedRows = isExpanded(file.path) ? file.rows : file.rows.slice(0, truncateIndex(file.rows))}
                                <div class="diff-unified-body">
                                    <div class="diff-unified-scroll" role="button" tabindex="0" onclick={() => handleFileClick(file.path)} onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); handleFileClick(file.path); } }}>
                                        {#each unifiedRows as row}
                                            <div class={`diff-row diff-row-${row.variant}`}>
                                                <span class="diff-line-num">{row.lineNumber ?? ''}</span>
                                                <span class="diff-line-content">
                                                    {#if row.variant === 'added'}<span class="diff-prefix">+</span>{/if}
                                                    {#if row.variant === 'removed'}<span class="diff-prefix">-</span>{/if}
                                                    {#if row.variant === 'context'}<span class="diff-prefix"> </span>{/if}
                                                    {#if row.segments}
                                                        <span class="diff-text">
                                                            {#each row.segments as seg}
                                                                <span class={`diff-segment diff-segment-${seg.tone}`}>{seg.text}</span>
                                                            {/each}
                                                        </span>
                                                    {:else}
                                                        <span class="diff-text">{@html getHighlighted(file.path, row.text ?? '') || escapeHtml(row.text ?? '')}</span>
                                                    {/if}
                                                </span>
                                            </div>
                                        {/each}
                                    </div>
                                </div>
                                {#if isTruncated(file.rows) && !isExpanded(file.path)}
                                    <button type="button" class="diff-expand-btn" onclick={(e) => { e.stopPropagation(); toggleExpand(file.path); }}>
                                        {t('diff.showAllChanges')}
                                    </button>
                                {/if}
                            {:else}
                                {@const rows = fileRows[file.path]}
                                <div class="diff-sbs-body">
                                    <div class="diff-sbs-header-row">
                                        <div class="diff-sbs-col-header">
                                            <span class="diff-sbs-label">{t('diff.oldSide')}</span>
                                        </div>
                                        <div class="diff-sbs-col-header">
                                            <span class="diff-sbs-label">{t('diff.newSide')}</span>
                                        </div>
                                    </div>
                                    <div class="diff-sbs-columns" role="button" tabindex="0" onclick={() => handleFileClick(file.path)} onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); handleFileClick(file.path); } }}>
                                    <!-- Left column (old) -->
                                    <div class="diff-sbs-column diff-sbs-left">
                                        <div class="diff-sbs-scroll" bind:this={scrollLefts[file.path]}>
                                            {#each rows as row}
                                                <div class="diff-sbs-line" class:removed={row.leftVariant === 'removed'}>
                                                    <span class="diff-line-num">{row.leftLineNum ?? ''}</span>
                                                    <span class="diff-line-content">
                                                        {@html getHighlighted(file.path, row.leftText ?? '') || escapeHtml(row.leftText ?? '')}
                                                    </span>
                                                </div>
                                            {/each}
                                        </div>
                                    </div>
                                    <!-- Right column (new) -->
                                    <div class="diff-sbs-column diff-sbs-right">
                                        <div class="diff-sbs-scroll" bind:this={scrollRights[file.path]}>
                                            {#each rows as row}
                                                <div class="diff-sbs-line" class:added={row.rightVariant === 'added'}>
                                                    <span class="diff-line-num">{row.rightLineNum ?? ''}</span>
                                                    <span class="diff-line-content">
                                                        {@html getHighlighted(file.path, row.rightText ?? '') || escapeHtml(row.rightText ?? '')}
                                                    </span>
                                                </div>
                                            {/each}
                                        </div>
                                    </div>
                                </div>
                                </div>
                                {#if isTruncated(file.rows) && !isExpanded(file.path)}
                                    <button type="button" class="diff-expand-btn" onclick={(e) => { e.stopPropagation(); toggleExpand(file.path); }}>
                                        {t('diff.showAllChanges')}
                                    </button>
                                {/if}
                            {/if}
                            </div>
                        {/if}
                    </section>
                {/each}
            </div>
        {/if}
    </div>
</div>

{#if imageModal}
    <ImageDiffModal
        project={projectId}
        task={taskId ?? ''}
        path={imageModal.path}
        displayPath={imageModal.displayPath}
        oldPath={imageModal.oldPath}
        oldRef={imageModal.oldRef}
        newRef={imageModal.newRef}
        onClose={() => { imageModal = null; }}
    />
{/if}

{#if archiveModal}
    <ArchiveModal
        project={projectId}
        task={taskId ?? ''}
        path={archiveModal.path}
        displayPath={archiveModal.displayPath}
        ref={archiveModal.ref}
        onClose={() => { archiveModal = null; }}
    />
{/if}

<style>
    /* This block holds only what the commit overlay draws differently from `DiffViewer`. The rules
       the two share come from `styles/diff-viewer.css`, imported above, and a rule kept in both files
       drifts, because the scoped copy out-specifies the shared one. */

    .commit-diff-overlay {
        display: flex;
        flex-direction: column;
        height: 100%;
        width: 100%;
        background: var(--color-surface-1);
        overflow: hidden;
    }

    .diff-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        padding: 8px 16px;
        border-bottom: 1px solid var(--color-border);
        flex-shrink: 0;
        background: var(--color-surface-2);
        gap: 12px;
    }
    .diff-header-left {
        flex: 1;
        min-width: 0;
        display: flex;
        align-items: center;
        gap: 12px;
    }
    .diff-commit-info {
        display: flex;
        align-items: center;
        gap: 8px;
        min-width: 0;
        flex-wrap: wrap;
        position: relative;
    }
    .diff-commit-subject-btn {
        display: inline-flex;
        align-items: center;
        gap: 4px;
        padding: 2px 4px;
        border: none;
        border-radius: var(--radius-sm);
        background: transparent;
        cursor: pointer;
        text-align: left;
        flex-shrink: 0;
        max-width: 300px;
        min-width: 0;
    }
    .diff-commit-subject-btn:hover {
        opacity: 1;
        background: var(--color-surface-3);
    }
    .diff-commit-subject-btn.expanded {
        background: var(--color-surface-3);
    }
    .diff-commit-subject {
        font-size: var(--text-sm);
        font-weight: 500;
        color: var(--color-text-primary);
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
    }
    .diff-subject-caret {
        flex-shrink: 0;
        transition: transform var(--dur-base) ease;
        color: var(--color-text-tertiary);
    }
    .diff-commit-subject-btn.expanded .diff-subject-caret {
        transform: rotate(180deg);
    }
    .diff-commit-body-tooltip {
        position: absolute;
        top: calc(100% + 6px);
        left: 0;
        z-index: var(--z-dropdown);
        min-width: 280px;
        max-width: 480px;
        padding: 8px 12px;
        background: var(--color-surface-3);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        box-shadow: var(--shadow-popover);
    }
    .diff-commit-body-tooltip::before {
        content: '';
        position: absolute;
        top: -6px;
        left: 16px;
        width: 10px;
        height: 10px;
        background: var(--color-surface-3);
        border-left: 1px solid var(--color-border);
        border-top: 1px solid var(--color-border);
        transform: rotate(45deg);
    }
    .diff-commit-body-tooltip pre {
        margin: 0;
        font-size: var(--text-xs);
        font-family: var(--font-mono, monospace);
        color: var(--color-text-secondary);
        line-height: 1.5;
        white-space: pre-wrap;
        word-break: break-word;
        max-height: 200px;
        overflow-y: auto;
    }
    .diff-commit-hash-wrapper {
        display: inline-flex;
        align-items: center;
        gap: 4px;
        flex-shrink: 0;
    }
    .diff-commit-hash {
        font-size: var(--text-xs);
        font-family: var(--font-mono, monospace);
        color: var(--color-text-tertiary);
        flex-shrink: 0;
    }
    .diff-hash-copy-btn {
        background: none;
        border: none;
        color: var(--color-text-tertiary);
        cursor: pointer;
        padding: 0;
        border-radius: var(--radius-sm);
        display: inline-flex;
        align-items: center;
        justify-content: center;
        width: 16px;
        height: 16px;
        flex-shrink: 0;
        position: relative;
        transition: color var(--dur-base) ease;
    }
    .diff-hash-copy-btn:hover {
        color: var(--color-text-primary);
    }
    .diff-hash-copy-btn .icon {
        transition: opacity var(--dur-md) ease;
    }
    .diff-hash-copy-btn.copied .icon {
        opacity: 0;
    }
    .diff-hash-copy-btn .check {
        position: absolute;
        opacity: 0;
        font-size: var(--text-3xs);
        font-weight: 700;
        line-height: 1;
        transition: opacity var(--dur-md) ease;
        pointer-events: none;
        color: var(--color-status-green);
    }
    .diff-hash-copy-btn.copied .check {
        opacity: 1;
    }
    .diff-commit-date {
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
        opacity: 0.7;
        flex-shrink: 0;
    }
    .diff-summary {
        display: flex;
        align-items: center;
        gap: 6px;
        flex-shrink: 0;
        font-size: var(--text-xs);
        font-weight: 500;
        padding: 2px 4px;
        border-radius: var(--radius-sm);
    }
    .diff-stat-added {
        color: var(--color-status-green);
    }
    .diff-stat-removed {
        color: var(--color-status-red);
    }
    .diff-file-count {
        color: var(--color-text-tertiary);
        font-weight: 400;
    }
    .close-btn {
        width: 24px;
        height: 24px;
        padding: 0;
    }
    .close-btn:focus-visible {
        outline: 2px solid var(--color-accent);
        outline-offset: 1px;
    }

    .diff-body {
        flex: 1;
        display: flex;
        overflow: hidden;
    }
    .diff-loading-center,
    .diff-empty-center {
        flex: 1;
        display: flex;
        align-items: center;
        justify-content: center;
        padding: 20px;
        color: var(--color-text-tertiary);
        font-size: var(--text-sm);
    }

    .diff-files-scroll {
        flex: 1;
        overflow-y: auto;
        overflow-x: hidden;
        padding: 0 16px 24px 16px;
    }

    .diff-file-section {
        margin-bottom: 16px;
        margin-top: 12px;
    }
    .diff-file-section:last-child {
        margin-bottom: 0;
    }

    /* File header — card header with rounded top, sticky */
    .diff-file-header {
        display: flex;
        align-items: center;
        gap: 8px;
        width: 100%;
        padding: 8px 12px;
        background: var(--color-surface-2);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md) var(--radius-md) 0 0;
        cursor: pointer;
        font-size: var(--text-sm);
        color: var(--color-text-secondary);
        text-align: left;
        position: sticky;
        top: 0;
        z-index: var(--z-sticky);
        opacity: 1;
    }

    /* Diff body: column headers + columns, shares border with file header */
    .diff-sbs-body {
        border: 1px solid var(--color-border);
        border-top: none;
        border-radius: 0 0 var(--radius-md) var(--radius-md);
    }
    .diff-file-header:hover {
        opacity: 1;
        background: var(--color-surface-3);
    }
    .diff-file-header:focus-visible {
        outline: 2px solid var(--color-accent);
        outline-offset: -2px;
    }
    .diff-file-path {
        flex: 1;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        font-family: var(--font-mono);
        font-size: var(--text-xs);
        color: var(--color-text-primary);
    }
    .diff-file-stats {
        display: flex;
        gap: 6px;
        flex-shrink: 0;
        font-size: var(--text-xs);
        font-weight: 500;
    }
    .diff-stat-added {
        color: var(--color-status-green);
    }
    .diff-stat-removed {
        color: var(--color-status-red);
    }

    .diff-binary-notice {
        margin-top: 2px;
        border: 1px solid var(--color-border);
        border-top: none;
        border-radius: 0 0 var(--radius-md) var(--radius-md);
        padding: 12px 12px 12px 42px;
        color: var(--color-text-tertiary);
        font-size: var(--text-sm);
        font-style: italic;
    }

    .diff-deleted-notice {
        margin-top: 2px;
        border: 1px solid var(--color-border);
        border-top: none;
        border-radius: 0 0 var(--radius-md) var(--radius-md);
        padding: 12px 16px;
        color: var(--color-status-red);
        font-size: var(--text-sm);
        font-style: italic;
        opacity: 0.8;
    }

    .diff-empty-file-notice {
        margin-top: 2px;
        border: 1px solid var(--color-border);
        border-top: none;
        border-radius: 0 0 var(--radius-md) var(--radius-md);
        padding: 12px 16px;
        color: var(--color-text-tertiary);
        font-size: var(--text-sm);
        font-style: italic;
    }

    .diff-sbs-header-row {
        display: flex;
        border-bottom: 1px solid var(--color-border);
        background: var(--color-surface-0);
    }
    .diff-sbs-col-header {
        flex: 1;
        padding: 5px 12px;
        font-size: var(--text-xs);
        font-weight: 600;
        color: var(--color-text-tertiary);
        text-transform: uppercase;
        letter-spacing: 0.05em;
        background: var(--color-surface-0);
    }

    .diff-sbs-columns {
        display: flex;
        overflow: hidden;
        cursor: pointer;
    }
    .diff-sbs-column {
        flex: 1;
        min-width: 0;
        border-right: 1px solid var(--color-border);
    }
    .diff-sbs-column:last-child {
        border-right: none;
    }

    .diff-sbs-scroll {
        overflow-x: auto;
    }

    .diff-sbs-line {
        display: flex;
        font-size: var(--text-sm);
        font-family: var(--font-mono, monospace);
        line-height: 1.75rem;
    }
    .diff-sbs-line.added .diff-line-num,
    .diff-sbs-line.added .diff-line-content,
    .diff-sbs-line.removed .diff-line-num,
    .diff-sbs-line.removed .diff-line-content {
        color: var(--color-text-primary);
    }
    .diff-line-num {
        width: 3.5rem;
        flex-shrink: 0;
        text-align: right;
        padding: 0 10px;
        color: var(--color-text-tertiary);
        opacity: 0.5;
        user-select: none;
        border-right: 1px solid var(--color-border);
    }
    .diff-line-content {
        flex: 1;
        min-width: 0;
        padding: 0 12px;
        white-space: pre;
        color: var(--color-text-secondary);
        cursor: text;
        overflow: visible;
    }
    .diff-sbs-line.added .diff-line-content {
        background: rgb(from var(--color-git-added) r g b / 0.15);
        min-width: max-content;
    }
    .diff-sbs-line.removed .diff-line-content {
        background: rgb(from var(--color-git-deleted) r g b / 0.15);
        min-width: max-content;
    }

    .diff-expand-btn {
        display: block;
        width: 100%;
        padding: 8px 12px;
        background: var(--color-surface-2);
        border: none;
        border-radius: 0 0 var(--radius-md) var(--radius-md);
        color: var(--color-accent);
        font-size: var(--text-sm);
        font-weight: 500;
        cursor: pointer;
        text-align: center;
    }
    .diff-expand-btn:hover {
        opacity: 1;
        background: var(--color-surface-3);
    }
    .diff-expand-btn:focus-visible {
        outline: 2px solid var(--color-accent);
        outline-offset: -2px;
    }

    @media (max-width: 768px) {
        .diff-header {
            flex-wrap: wrap;
            gap: 6px;
            padding: 6px 8px;
        }
        .diff-commit-date {
            display: none;
        }
    }

    .diff-mode-toggle {
        display: flex;
        align-items: center;
        justify-content: center;
        width: 28px;
        height: 28px;
        padding: 0;
        border: none;
        background: transparent;
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-radius: var(--radius-sm);
        flex-shrink: 0;
    }
    /* The header's two buttons share one hover and focus answer. */
    .diff-mode-toggle,
    .diff-summary {
        transition: background var(--dur-fast) ease, color var(--dur-fast) ease;
    }
    .diff-mode-toggle:hover,
    .diff-summary:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .diff-mode-toggle:focus-visible,
    .diff-summary:focus-visible {
        outline: 2px solid var(--color-accent);
        outline-offset: -2px;
    }

    .diff-unified-body {
        border: 1px solid var(--color-border);
        border-top: none;
        border-radius: 0 0 var(--radius-md) var(--radius-md);
        overflow: hidden;
    }
    .diff-unified-scroll {
        overflow-x: auto;
        cursor: pointer;
    }
    .diff-row {
        display: flex;
        font-size: var(--text-sm);
        font-family: var(--font-mono, monospace);
        line-height: 1.75rem;
        min-width: max-content;
    }
    .diff-row .diff-line-num {
        width: 3.5rem;
        flex-shrink: 0;
        text-align: right;
        padding: 0 10px;
        color: var(--color-text-tertiary);
        opacity: 0.5;
        user-select: none;
        border-right: 1px solid var(--color-border);
        border-left: 1px solid var(--color-border);
    }
    .diff-row .diff-line-content {
        flex: 1;
        min-width: 0;
        padding: 0 8px;
        white-space: pre;
        tab-size: 4;
        color: var(--color-text-secondary);
        display: flex;
        align-items: center;
    }
    .diff-row .diff-prefix {
        flex-shrink: 0;
        width: 1rem;
        text-align: center;
        user-select: none;
    }
    .diff-row .diff-text {
        white-space: pre;
        tab-size: 4;
        flex: 1;
    }
    /* Token and bracket-pair colors: styles/token-colors.css, imported above — the same table the
       diff viewer paints from. */
</style>
