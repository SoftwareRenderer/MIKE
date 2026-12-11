<script lang="ts">
    import type { OpenFileTab } from '$lib/utils/editor-tabs';
    import { useLazyComponent } from '$lib/composables/use-lazy-component.svelte';
    import { observeSize, onEvent } from '$lib/composables/attachments';
    import { revealInScrollerX } from '$lib/utils/scroll-visibility';
    import { t } from '$lib/i18n';
    import { baseName } from '$lib/utils/path';
    import type { LSPSymbol } from '$lib/utils/lsp-symbols';
    import { appStore } from '$lib/stores';
    import { fullscreenToggleTitle } from '$lib/utils/keyboard';
    // Type-only: the tab bar must not statically reach the editor chunk (scripts/boot-graph.ts).
    import type { EditorHistory } from '$lib/utils/editor-history';
    import EditorHistoryButtons from './EditorHistoryButtons.svelte';
    import { untrack } from 'svelte';
    import { isArchiveViewPath } from '$lib/utils/archive-file';
    import Icon from './Icon.svelte';
    import fsExitIcon from '$lib/assets/icons/fullscreen-exit.svg?raw';
    import fsEnterIcon from '$lib/assets/icons/fullscreen-enter.svg?raw';

    let { projectId, projectPath, containerPath, taskId, openFiles, activeFilePath, unsavedFiles, pinnedFiles, onFocused, onSymbolsUpdate, onHasChanges,
        onSelectTab, onCloseTab, onPinTab, onSave, saving, onToggleFullscreen, mobileFullscreen, pendingFsEvent = null,
        onLinesSelected = null, scrollTops, onScrollTop, isMobile = false, focusRequest = null }: {
        projectId: string;
        projectPath?: string;
        /** The container root this tree is listed by, for a sandboxed project. */
        containerPath?: string;
        taskId?: string;
        openFiles: OpenFileTab[];
        activeFilePath: string;
        unsavedFiles: Set<string>;
        pinnedFiles: Set<string>;
        pendingFsEvent?: { op: 'create' | 'delete'; path: string } | null;
        onFocused: (focused: boolean) => void;
        /** The outline of the **active** file only — never another tab's. */
        onSymbolsUpdate: (symbols: LSPSymbol[]) => void;
        onHasChanges: (filePath: string, hasChanges: boolean) => void;
        onSelectTab: (path: string) => void;
        onCloseTab: (path: string) => void | Promise<void>;
        onPinTab: (path: string) => void;
        onSave?: () => void;
        saving?: boolean;
        onToggleFullscreen?: () => void;
        mobileFullscreen?: boolean;
        /** Gutter line selection (explorer-mode FileEditor only). */
        onLinesSelected?: ((sel: { relativePath: string; startLine: number; lines: string[] }) => void) | null;
        /** Persisted per-file editor scroll offsets (full path → scrollTop). */
        scrollTops?: Record<string, number>;
        /** Report a file's scroller offset (throttled upstream). */
        onScrollTop?: (path: string, top: number) => void;
        /** Narrow layout: the tab bar shows the active file's undo/redo pair. */
        isMobile?: boolean;
        /** The tab that owes the caret — see `ExplorerCore.focusRequest`. */
        focusRequest?: { path: string; nonce: number } | null;
    } = $props();

    const fullscreenTitle = $derived(fullscreenToggleTitle(appStore.config));

    const fileEditor = useLazyComponent(() => import('./FileEditor.svelte'));
    const archiveViewer = useLazyComponent(() => import('./ArchiveViewer.svelte'));

    /**
     * An archive tab lists its members instead of editing them. One split decides both panes, and each
     * pane's chunk loads only when a tab needs it.
     */
    const textTabs = $derived(openFiles.filter(f => !isArchiveViewPath(f.path)));
    const archiveTabs = $derived(openFiles.filter(f => isArchiveViewPath(f.path)));

    $effect(() => {
        if (archiveTabs.length > 0) archiveViewer.load();
    });

    $effect(() => {
        if (textTabs.length > 0) fileEditor.load();
    });

    function getFileName(path: string): string {
        return baseName(path) || path;
    }

    /** The caret ask belonging to this tab; 0 for another tab's. */
    function focusNonceFor(path: string): number {
        return focusRequest && focusRequest.path === path ? focusRequest.nonce : 0;
    }

    function handleEditorFocused(filePath: string, focused: boolean) {
        if (filePath === activeFilePath) {
            onFocused(focused);
        }
    }

    const NO_OUTLINE: LSPSymbol[] = [];
    let outlineByFile = $state.raw(new Map<string, LSPSymbol[]>());
    /** Files with a symbol extraction running. An unfinished pass has nothing to report, and
     *  publishing that would blank the outline column for a moment. */
    let pendingOutline = $state.raw(new Set<string>());
    /** Every open editor's undo stack, keyed by path: the pair acts on the active file, so an
     *  inactive editor's report must not light it. */
    let historyByFile = $state.raw(new Map<string, EditorHistory>());

    /** The outline to publish, or null while an extraction for this file is unfinished. */
    const activeOutline = $derived.by(() => {
        const outline = outlineByFile.get(activeFilePath) ?? NO_OUTLINE;
        if (outline.length === 0 && pendingOutline.has(activeFilePath)) return null;
        return outline;
    });

    $effect(() => {
        const outline = activeOutline;
        if (!outline) return;
        untrack(() => onSymbolsUpdate(outline));
    });

    $effect(() => {
        const open = new Set(openFiles.map(f => f.path));
        const stale = [...untrack(() => outlineByFile).keys()].filter(p => !open.has(p));
        const abandoned = [...untrack(() => pendingOutline)].filter(p => !open.has(p));
        const unheld = [...untrack(() => historyByFile).keys()].filter(p => !open.has(p));
        if (stale.length === 0 && abandoned.length === 0 && unheld.length === 0) return;
        const next = new Map(outlineByFile);
        for (const p of stale) next.delete(p);
        outlineByFile = next;
        const nextPending = new Set(pendingOutline);
        for (const p of abandoned) nextPending.delete(p);
        pendingOutline = nextPending;
        const nextHistory = new Map(historyByFile);
        for (const p of unheld) nextHistory.delete(p);
        historyByFile = nextHistory;
    });

    function handleSymbolsPending(filePath: string) {
        if (pendingOutline.has(filePath)) return;
        const next = new Set(pendingOutline);
        next.add(filePath);
        pendingOutline = next;
    }

    function handleSymbolsUpdate(filePath: string, symbols: LSPSymbol[]) {
        const next = new Map(outlineByFile);
        next.set(filePath, symbols);
        outlineByFile = next;
        if (pendingOutline.has(filePath)) {
            const nextPending = new Set(pendingOutline);
            nextPending.delete(filePath);
            pendingOutline = nextPending;
        }
    }

    function handleHasChanges(filePath: string, hasChanges: boolean) {
        onHasChanges(filePath, hasChanges);
    }

    /** No report yet, and both directions are dim. */
    const activeHistory = $derived(historyByFile.get(activeFilePath));

    let barEl = $state<HTMLElement | null>(null);
    let actionsEl = $state<HTMLElement | null>(null);
    /** Whether tabs sit past the bar's right edge. The fade and its ellipsis report this. */
    let moreToTheRight = $state(false);

    function measureOverflow() {
        const bar = barEl;
        if (!bar) return;
        moreToTheRight = bar.scrollWidth - bar.scrollLeft - bar.clientWidth > 1;
    }

    /**
     * The bar reveals the active tab clear of the pinned block, so a file opened from the tree does not land
     * out of sight. It asks only when the active tab changes, so it never moves the bar under the operator.
     */
    $effect(() => {
        void activeFilePath;
        untrack(() => {
            const bar = barEl;
            if (!bar) return;
            const tab = bar.querySelector<HTMLElement>('[aria-selected="true"]');
            if (!tab) return;
            revealInScrollerX(bar, tab, actionsEl?.offsetWidth ?? 0);
        });
    });

    function handleHistoryChange(filePath: string, history: EditorHistory) {
        const current = historyByFile.get(filePath);
        // An editor reports per update; a Map per keystroke would rebuild the tab bar.
        if (current && current.canUndo === history.canUndo && current.canRedo === history.canRedo) return;
        const next = new Map(historyByFile);
        next.set(filePath, history);
        historyByFile = next;
    }
</script>

<div class="editor-tabs-container branch-editor">
    <div class="editor-tab-bar" role="tablist" aria-label={t('editor.tabsAria')} bind:this={barEl}
        {@attach measureOverflow} {@attach observeSize(measureOverflow)}
        {@attach onEvent('scroll', measureOverflow, { passive: true })}>
        {#each openFiles as file (file.path)}
            <div
                class="editor-tab"
                class:active={file.path === activeFilePath}
                class:unsaved={unsavedFiles.has(file.path)}
                role="tab"
                tabindex="0"
                aria-selected={file.path === activeFilePath}
                aria-controls="editor-panel-{file.path.replace(/[^a-zA-Z0-9]/g, '-')}"
                onclick={() => onSelectTab(file.path)}
                onmousedown={(e) => { if (e.button === 1) { e.preventDefault(); onCloseTab(file.path); } }}
                ondblclick={() => { if (!pinnedFiles.has(file.path)) onPinTab(file.path); }}
                onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); onSelectTab(file.path); } }}
            >
                <span class="editor-tab-icon">
                    <svg width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                        <path d="M3 2h6l4 4v8a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V3a1 1 0 0 1 1-1z" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"/>
                        <path d="M9 2v4h4" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"/>
                    </svg>
                </span>
                <span class="editor-tab-name" class:preview={!pinnedFiles.has(file.path)} title={file.path}>{getFileName(file.path)}</span>
                <button
                    class="btn-close-tab"
                    onclick={(e) => { e.stopPropagation(); onCloseTab(file.path); }}
                    ondblclick={(e) => { e.stopPropagation(); if (!pinnedFiles.has(file.path)) onPinTab(file.path); }}
                    aria-label={t('editor.closeFileNamedAria', { name: getFileName(file.path) })}
                    title={t('editor.closeFileAria')}
                >
                    {#if unsavedFiles.has(file.path)}
                        <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                            <circle cx="8" cy="8" r="5" fill="currentColor"/>
                        </svg>
                    {:else}
                        <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                            <path d="M4 4l8 8M12 4l-8 8" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
                        </svg>
                    {/if}
                </button>
            </div>
        {/each}

        {#if openFiles.length > 0}
            <div class="editor-tab-actions" class:fading={moreToTheRight} bind:this={actionsEl}>
                {#if moreToTheRight}
                    <span class="editor-tab-more" aria-hidden="true">…</span>
                {/if}
                <EditorHistoryButtons history={activeHistory} isMobile={isMobile} />
                {#if onToggleFullscreen}
                    <button type="button" class="editor-icon-btn" onclick={onToggleFullscreen} title={fullscreenTitle} aria-label={t('app.shortcut.toggleFullscreen')}>
                        {#if mobileFullscreen}
                            <Icon src={fsExitIcon} width={14} height={14} />
                        {:else}
                            <Icon src={fsEnterIcon} width={14} height={14} />
                        {/if}
                    </button>
                {/if}
                {#if onSave}
                    <button
                        type="button"
                        class="editor-save-btn"
                        disabled={!unsavedFiles.has(activeFilePath) || saving}
                        onclick={onSave}
                        title={t('editor.saveTitle')}
                    >
                        {saving ? t('editor.saving') : t('app.save')}
                    </button>
                {/if}
            </div>
        {/if}
    </div>

    <div class="editor-panels">
        {#if archiveViewer.component}
            {@const ArchiveViewer = archiveViewer.component}
            {#each archiveTabs as file (file.path)}
                <div class="archive-pane" class:active={file.path === activeFilePath}>
                    <ArchiveViewer projectId={projectId} taskId={taskId} path={file.path} />
                </div>
            {/each}
        {/if}
        {#if textTabs.length > 0}
            {#if fileEditor.loading}
                <div class="file-editor-loading">{t('editor.loadingEditor')}</div>
            {:else if fileEditor.component}
                {@const FileEditor = fileEditor.component}
                {#each textTabs as file (file.path)}
                    <FileEditor
                        projectId={projectId}
                        projectPath={projectPath}
                        containerPath={containerPath}
                        taskId={taskId}
                        filePath={file.path}
                        targetLine={file.targetLine}
                        reveal={file.reveal}
                        active={file.path === activeFilePath}
                        focusRequest={focusNonceFor(file.path)}
                        onFocused={(focused: boolean) => handleEditorFocused(file.path, focused)}
                        onSymbolsUpdate={(symbols) => handleSymbolsUpdate(file.path, symbols)}
                        onSymbolsPending={() => handleSymbolsPending(file.path)}
                        onHasChanges={(path: string, hasChanges: boolean) => handleHasChanges(path, hasChanges)}
                        onHistoryChange={(history: EditorHistory) => handleHistoryChange(file.path, history)}
                        onClose={() => onCloseTab(file.path)}
                        pendingFsEvent={pendingFsEvent}
                        onLinesSelected={onLinesSelected}
                        initialScrollTop={scrollTops?.[file.path] ?? 0}
                        onScrollTop={(top: number) => onScrollTop?.(file.path, top)}
                    />
                {/each}
            {/if}
        {/if}
    </div>
</div>

<style>
    .editor-tabs-container {
        display: flex;
        flex-direction: column;
        height: 100%;
        overflow: hidden;
    }

    .editor-tab-bar {
        display: flex;
        align-items: stretch;
        overflow-x: auto;
        overflow-y: hidden;
        flex-shrink: 0;
        background: var(--color-surface-0);
        border-bottom: 1px solid var(--color-border);
        min-height: 36px;
        scrollbar-width: none;
        -ms-overflow-style: none;
    }
    .editor-tab-bar::-webkit-scrollbar {
        display: none;
    }

    .editor-tab {
        display: flex;
        align-items: center;
        gap: 6px;
        padding: 6px 10px;
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-right: 1px solid var(--color-border);
        white-space: nowrap;
        flex-shrink: 0;
        max-width: 200px;
        position: relative;
        user-select: none;
        transition: background var(--dur-fast), color var(--dur-fast);
    }
    .editor-tab:hover {
        background: var(--color-surface-1);
        color: var(--color-text-secondary);
    }
    .editor-tab.active {
        background: var(--color-surface-1);
        color: var(--color-text-primary);
        border-bottom: 2px solid var(--color-accent);
        margin-bottom: -1px;
    }
    .editor-tab.unsaved .editor-tab-name {
        font-weight: 500;
    }

    .editor-tab-icon {
        flex-shrink: 0;
        opacity: 0.5;
        display: flex;
        align-items: center;
    }
    .editor-tab.active .editor-tab-icon {
        opacity: 0.8;
    }

    .editor-tab-name {
        flex: 1;
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        font-family: var(--font-mono);
    }
    .editor-tab-name.preview {
        font-style: italic;
    }

    .btn-close-tab {
        flex-shrink: 0;
        display: flex;
        align-items: center;
        justify-content: center;
        width: 18px;
        height: 18px;
        padding: 0;
        border: none;
        background: transparent;
        color: currentColor;
        cursor: pointer;
        border-radius: var(--radius-sm);
        opacity: 0.5;
        transition: opacity var(--dur-fast), background var(--dur-fast);
    }
    .btn-close-tab:hover {
        opacity: 1;
        background: var(--color-surface-3);
    }
    .editor-tab.unsaved .btn-close-tab {
        color: var(--color-status-yellow);
    }

    .editor-tab-actions {
        display: flex;
        align-items: center;
        gap: 2px;
        padding: 0 4px;
        flex-shrink: 0;
        margin-left: auto;
        /* Tabs at their full width leave no free space for `margin-left: auto`, so an unpinned block lands
           after the last tab and scrolls away with it. */
        position: sticky;
        right: 0;
        z-index: var(--z-sticky);
        background: var(--color-surface-0);
    }

    /* A tab fades into the pinned block instead of clipping against it. The gradient ends on the block's own
       background, so the two meet without a seam, and it is drawn only while tabs remain off-screen. */
    .editor-tab-actions.fading::before {
        content: '';
        position: absolute;
        top: 0;
        bottom: 0;
        right: 100%;
        width: 28px;
        pointer-events: none;
        background: linear-gradient(to right, transparent, var(--color-surface-0));
    }

    .editor-tab-more {
        flex-shrink: 0;
        width: 14px;
        text-align: center;
        font-size: var(--text-sm);
        line-height: 1;
        color: var(--color-text-tertiary);
        opacity: 0.6;
        user-select: none;
    }

    .editor-icon-btn {
        display: flex;
        align-items: center;
        justify-content: center;
        width: 28px;
        height: 28px;
        border: none;
        background: transparent;
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-radius: var(--radius-sm);
        flex-shrink: 0;
    }
    .editor-icon-btn:hover:not(:disabled) {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }

    .editor-save-btn {
        display: flex;
        align-items: center;
        padding: 3px 10px;
        border: none;
        border-radius: var(--radius-md);
        background: var(--color-accent-dark);
        color: var(--color-btn-text);
        font-size: var(--text-xs);
        font-family: inherit;
        font-weight: 500;
        flex-shrink: 0;
        transition: opacity var(--dur-base);
    }
    .editor-save-btn:hover:not(:disabled) {
        opacity: 0.85;
    }
    .editor-save-btn:disabled {
        /* Greyed, not just dimmed: the icon is the only label, so its colour is what says "nothing to save". */
        filter: grayscale(1);
    }

    .editor-panels {
        flex: 1;
        position: relative;
        overflow: hidden;
        min-height: 0;
    }

    .editor-panels :global(> .file-editor) {
        position: absolute;
        inset: 0;
        display: none;
    }
    .editor-panels :global(> .file-editor.active) {
        display: flex;
    }

    /* An archive's pane sits in the same stack as an editor's, and only the active one shows. */
    .archive-pane {
        position: absolute;
        inset: 0;
        display: none;
    }
    .archive-pane.active {
        display: flex;
    }

    .file-editor-loading {
        display: flex;
        align-items: center;
        justify-content: center;
        padding: 48px 24px;
        color: var(--color-text-tertiary);
        font-size: var(--text-sm);
        flex: 1;
    }
</style>
