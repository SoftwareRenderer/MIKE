<script lang="ts">
    import type { Snippet } from 'svelte';
    import type { ExplorerCore } from '$lib/services/explorer-core.svelte';
    import type { ExplorerLayout } from '$lib/services/explorer-layout.svelte';
    import BranchGitGraph from './BranchGitGraph.svelte';
    import BranchSymbols from './BranchSymbols.svelte';
    import EditorTabs from './EditorTabs.svelte';
    import EmptyState from './EmptyState.svelte';
    import FileSearchPanel from './FileSearchPanel.svelte';
    import GitStatusPanel from './GitStatusPanel.svelte';
    import ResizeHandle from './ResizeHandle.svelte';
    import { useLazyComponent } from '$lib/composables/use-lazy-component.svelte';
    import { t } from '$lib/i18n';
    import { baseName, folderName } from '$lib/utils/path';

    /**
     * Everything an explorer screen shows below its header. The file browser is the one piece each
     * screen still writes for itself, so it arrives as a snippet.
     */
    let { core, layout, isMobile, branch, projectId, projectPath, containerPath, taskId,
        changesOpen, onChangesOpen, folderPath, onReviewUpdated, browser }: {
        core: ExplorerCore;
        layout: ExplorerLayout;
        isMobile: boolean;
        branch: string;
        projectId: string;
        projectPath: string;
        /** The container root the listing opens files by, for a sandboxed project. */
        containerPath?: string;
        taskId?: string;
        changesOpen: boolean;
        onChangesOpen: (open: boolean) => void;
        /** What the mobile tab bar labels the listing tab. */
        folderPath: string;
        onReviewUpdated?: () => void;
        browser: Snippet;
    } = $props();

    const commitDiff = useLazyComponent(() => import('./CommitDiffOverlay.svelte'));

    $effect(() => {
        if (core.diffCommit) commitDiff.load();
    });

    // Starts the language servers this project's own files need, in the background; the rules are in
    // $lib/services/lsp-warmth.ts. The import is dynamic: statically this screen reaches CodeMirror through
    // the LSP client, and scripts/boot-graph.ts refuses that in an entry chunk.
    // Component-scoped — a workspace held with the LSP service; the release goes with the project, not an
    // element.
    $effect(() => {
        const id = projectId;
        const path = projectPath;
        if (!id || !path) return;
        let release: (() => void) | null = null;
        let cancelled = false;
        import('$lib/services/lsp-warmth')
            .then(warmth => {
                if (cancelled) return;
                release = warmth.warmWorkspace({ projectId: id, taskId, projectPath: path, containerPath });
            })
            .catch(() => {});
        return () => {
            cancelled = true;
            release?.();
        };
    });

</script>

{#if isMobile && !changesOpen && !core.editorFullscreen}
    <div class="mobile-tab-bar">
        <button
            class="tab-btn {core.activeTab === 'files' ? 'active' : ''}"
            onclick={() => core.activeTab = 'files'}
            title={t('explorer.shared.fileBrowser')}
        >
            <svg width="12" height="12" viewBox="0 0 16 16" fill="none"><path d="M2 3h4l1.5 2H13l1.5 2.5V13a1 1 0 0 1-1 1H2a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1z" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"/></svg>
            <span class="tab-label">{folderName(folderPath)}</span>
        </button>
        <button
            class="tab-btn {core.activeTab === 'editor' ? 'active' : ''}"
            onclick={() => core.activeTab = 'editor'}
            title={t('explorer.shared.editor')}
        >
            <svg width="12" height="12" viewBox="0 0 16 16" fill="none"><path d="M3 2h6l4 4v8a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V3a1 1 0 0 1 1-1z" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"/><path d="M9 2v4h4" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"/></svg>
            {core.activeFilePath ? baseName(core.activeFilePath) : t('explorer.shared.editor')}
        </button>
        <button
            class="tab-btn {core.activeTab === 'symbols' ? 'active' : ''}"
            onclick={() => core.activeTab = 'symbols'}
            title={t('explorer.shared.symbols')}
        >
            <svg width="12" height="12" viewBox="0 0 16 16" fill="none"><path d="M3 4h10M3 8h10M3 12h6" stroke="currentColor" stroke-width="1.2" stroke-linecap="round"/></svg>
            {t('explorer.shared.symbols')}
        </button>
    </div>
{/if}

<div class="explorer-body">
    {#if changesOpen}
    <div class="explorer-changes-column">
        <GitStatusPanel
            projectId={projectId}
            projectPath={projectPath}
            onClose={() => onChangesOpen(false)}
            isMobile={isMobile}
            onEditFile={core.handleEditFromChanges}
            onCommitted={onReviewUpdated}
            onUpdated={onReviewUpdated}
        />
    </div>
    {:else}
        <div class="explorer-left-column" class:hidden={isMobile && core.activeTab !== 'files'} style="width: {layout.leftWidth}px">
            {#if core.showFind}
                <FileSearchPanel
                    projectId={projectId}
                    taskId={taskId}
                    onFileSelected={core.handleFileSelected}
                    onClose={core.closeFind}
                />
            {:else}
                <div class="explorer-split-container">
                    <div class="explorer-file-browser" class:mobile={isMobile} style:height={isMobile ? undefined : layout.splitRatio * 100 + '%'} bind:this={core.fileBrowserEl}>
                        {@render browser()}
                    </div>

                    {#if !isMobile}
                    <ResizeHandle
                        axis="horizontal"
                        ariaLabel={t('explorer.shared.resizeSplitAria')}
                        onDragStart={layout.handleSplitDragStart}
                        onDragMove={layout.handleSplitDragMove}
                        onDragEnd={layout.handleSplitDragEnd}
                    />
                    {/if}

                    <div class="explorer-git-graph" class:mobile={isMobile} style:height={isMobile ? undefined : (1 - layout.splitRatio) * 100 + '%'}>
                        <BranchGitGraph
                            currentBranch={branch}
                            commits={core.commits}
                            originTip={core.originTip}
                            loading={core.loadingCommits || core.loadingMoreCommits}
                            hasMore={core.hasMoreCommits}
                            onCommitSelected={core.handleCommitSelected}
                            onLoadMore={core.loadMoreCommits}
                            selectedCommitHash={core.diffCommit?.hash}
                        />
                    </div>
                </div>
            {/if}
        </div>

        {#if !isMobile}
        <ResizeHandle
            ariaLabel={t('explorer.shared.resizeLeftAria')}
            onDragStart={layout.handleLeftDragStart}
            onDragMove={layout.handleLeftDragMove}
            onDragEnd={layout.handleLeftDragEnd}
        />
        {/if}

        <div class="explorer-center-column" class:hidden={isMobile && core.activeTab !== 'editor'}>
            {#if core.diffCommit}
                {#if commitDiff.component}
                    {@const CommitDiffOverlay = commitDiff.component}
                    <CommitDiffOverlay
                        commit={core.diffCommit}
                        files={core.diffCommitFiles}
                        loading={core.diffLoading}
                        projectId={projectId}
                        taskId={taskId}
                        onClose={core.closeCommitDiff}
                        onNavigate={core.handleDiffNavigate}
                        onFileSelected={core.handleFileSelected}
                        hasPrev={core.diffCommitIndex < core.commits.length - 1}
                        hasNext={core.diffCommitIndex > 0}
                        isMobile={isMobile}
                    />
                {:else}
                    <EmptyState class="pane-fill" title={t('git.loadingDiffViewer')} />
                {/if}
            {:else}
                {#if core.openFiles.length > 0}
                    <EditorTabs
                        projectId={projectId}
                        projectPath={projectPath}
                        containerPath={containerPath}
                        taskId={taskId}
                        openFiles={core.openFiles}
                        activeFilePath={core.activeFilePath}
                        unsavedFiles={core.unsavedFiles}
                        pinnedFiles={core.pinnedFiles}
                        focusRequest={core.focusRequest}
                        onFocused={core.handleEditorFocused}
                        onSymbolsUpdate={core.handleSymbolsUpdate}
                        onHasChanges={core.handleHasChanges}
                        onSelectTab={core.handleSelectTab}
                        onCloseTab={core.handleCloseTab}
                        onPinTab={core.pinTab}
                        onSave={core.handleEditorSave}
                        saving={core.editorSaving}
                        onToggleFullscreen={core.toggleEditorFullscreen}
                        mobileFullscreen={core.editorFullscreen}
                        isMobile={isMobile}
                        pendingFsEvent={core.pendingFsEvent}
                        onLinesSelected={core.handleLinesSelected}
                        scrollTops={core.scrollTops}
                        onScrollTop={core.handleEditorScrollTop}
                    />
                {:else}
                    <div class="file-editor-placeholder">
                        <svg width="32" height="32" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1" opacity="0.3" aria-hidden="true">
                            <path d="M3 1h6l4 4v8a1 1 0 01-1 1H3a1 1 0 01-1-1V2a1 1 0 011-1z"/>
                            <polyline points="9,1 9,5 13,5"/>
                        </svg>
                        <p>{t('explorer.shared.selectFileToEdit')}</p>
                    </div>
                {/if}
            {/if}
        </div>

        {#if !isMobile && core.symbols.length > 0 && !core.diffCommit}
        <ResizeHandle
            ariaLabel={t('explorer.shared.resizeRightAria')}
            onDragStart={layout.handleRightDragStart}
            onDragMove={layout.handleRightDragMove}
            onDragEnd={layout.handleRightDragEnd}
        />
        {/if}

        <div class="explorer-right-column" class:hidden={(core.symbols.length === 0 && !isMobile) || (isMobile && core.activeTab !== 'symbols') || !!core.diffCommit} style="width: {layout.rightWidth}px">
            <BranchSymbols
                symbols={core.symbols}
                filePath={core.activeFilePath}
                onSymbolClick={core.revealSymbol}
            />
        </div>
    {/if}
</div>
