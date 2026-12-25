<script lang="ts">
    import { untrack } from 'svelte';
    import { getTaskGitLog, getTaskCommitDiffFiles, initTask } from '$lib/api';
    import { toHomeRelative, toExplorerPath, sandboxMountPath, parentDir } from '$lib/utils/path';
    import { taskTerminalHref, parseExplorerFile } from '$lib/utils/app-link';
    import { useIsMobile } from '$lib/composables/use-is-mobile.svelte';
    import { fromPersistedTabs, mergeRestoredTabs } from '$lib/utils/editor-tabs';
    import { explorerRecordKey } from '$lib/storage';
    import { ExplorerCore, type ExplorerProps } from '$lib/services/explorer-core.svelte';
    import { ExplorerLayout } from '$lib/services/explorer-layout.svelte';
    import { urlRouter } from '$lib/services/url-router.svelte';
    import { t } from '$lib/i18n';
    import ExplorerHeader from './ExplorerHeader.svelte';
    import ExplorerWorkspace from './ExplorerWorkspace.svelte';
    import TaskFileBrowser from './TaskFileBrowser.svelte';

    let { projectId, projectName, taskId, taskPath, taskBranch, taskStatus, initialFile, sandboxEnabled, onClose, fsEventQueue, onOpenTerminal, onUpdateFile, changesOpen, onChangesOpen }: ExplorerProps & {
        projectName: string;
        taskId: string;
        taskPath: string;
        taskBranch: string;
        taskStatus: string;
        /** The path the URL names: inside this task's worktree, or its container mount. */
        initialFile: string;
    } = $props();

    const isMobileCtx = useIsMobile();

    // Sandbox mount path for this task: /home/sandbox/<projectName>
    let mountPath = $derived(sandboxEnabled ? sandboxMountPath(projectName) : '');

    let selectedBranch = $state('');

    const core = new ExplorerCore({
        storageKey: () => explorerRecordKey(projectId, taskId),
        // Task worktree and, when sandboxed, the mount the same directory appears under.
        pathRoots: () => (sandboxEnabled ? [taskPath, mountPath] : [taskPath]),
        isMobile: isMobileCtx,
        fsEvents: () => fsEventQueue,
        lineSelectionParent: () => taskId,
        updateFile: (path) => onUpdateFile(path),
        changesOpen: () => changesOpen,
        setChangesOpen: (open) => onChangesOpen(open),
        closeView: () => onClose(),
        fetchLog: (offset, limit) => getTaskGitLog(projectId, taskId, { limit, offset }),
        fetchCommitDiff: (baseHash, headHash) => getTaskCommitDiffFiles(projectId, taskId, baseHash, headHash),
        prepareFileOpen: ensureWorktree,
    });

    const layout = new ExplorerLayout(isMobileCtx);

    /** What the URL hands this explorer: a path inside the worktree, and whether it names a folder. */
    let urlTarget = $derived.by(() => {
        const target = parseExplorerFile(initialFile);
        return core.isPathSafe(target.path) ? target : { path: '', isDir: false };
    });
    let urlFolder = $derived(urlTarget.isDir ? urlTarget.path : parentDir(urlTarget.path));
    /** currentFolderPath is the folder the address bar names, or the task's root when it names no file. */
    let currentFolderPath = $derived(urlFolder || (sandboxEnabled ? mountPath : taskPath));

    /** An unassigned task has no worktree yet, and there is nothing to read until it gets one. */
    async function ensureWorktree(): Promise<boolean> {
        if (taskBranch) return true;
        try {
            await initTask(projectId, taskId);
            return true;
        } catch (e) {
            console.error('[task-explorer] Failed to initialize task:', e);
            return false;
        }
    }

    let statusColor = $derived(
        taskStatus === 'backlog' ? 'var(--color-column-backlog)' :
        taskStatus === 'in_progress' ? 'var(--color-column-in-progress)' :
        taskStatus === 'review' ? 'var(--color-column-review)' :
        taskStatus === 'done' ? 'var(--color-column-done)' :
        'var(--color-text-secondary)'
    );

    // Seed-on-change: the selector writes this when the reader picks another branch.
    $effect(() => {
        if (taskBranch) selectedBranch = taskBranch;
    });

    // Clear open files when task changes, then restore from IndexedDB. A jump can be what opens the
    // explorer, so the tabs a restore races with are merged in, and only the ones inside this task's
    // worktree are worth having.
    $effect(() => {
        core.resetTabs(taskId);
        core.loadSavedTabs().then((saved) => {
            if (!saved) return;
            core.adoptScroll(saved);
            if (saved.openFiles.length === 0) return;
            const openWas = core.activeFilePath;
            const restored = mergeRestoredTabs(core.openFiles, fromPersistedTabs(saved.openFiles.filter(f => core.isPathSafe(f.path))));
            const active = openWas || saved.openFiles.find(f => f.path === saved.activeFilePath && core.isPathSafe(f.path))?.path || '';
            core.applyTabs(restored, active, new Set(saved.pinnedFiles.filter(p => restored.some(f => f.path === p))));
            if (!openWas) core.updateFile(active || null);
        }).catch(() => {});
    });

    // Sync selected file from URL on mount and when initialFile updates. A folder link opens no tab:
    // it only seeds the listing, which currentFolderPath does. Through handleFileSelected, so the open
    // waits for the worktree a task that has never run has yet to be given one.
    $effect(() => {
        const file = urlTarget.path;
        if (file && !urlTarget.isDir && core.openFiles.length === 0) {
            core.handleFileSelected(file);
            core.activeTab = 'editor';
        }
    });

    // window listeners: keydown and open-file, removed when the explorer unmounts.
    $effect(() => {
        untrack(() => {
            core.mount();
            void (async () => {
                await ensureWorktree();
                await core.loadCommits();
                if (core.openFiles.length > 0) {
                    core.activeTab = 'editor';
                }
            })();
        });
        window.addEventListener('keydown', core.handleKeydown);
        window.addEventListener('open-file', handleOpenFile);
        return () => {
            window.removeEventListener('keydown', core.handleKeydown);
            window.removeEventListener('open-file', handleOpenFile);
            core.unmount();
        };
    });

    // open-file dispatch (go-to-definition / search results, and a tool call's file)
    function handleOpenFile(e: Event) {
        const detail = (e as CustomEvent<{ path: string; line?: number; taskId?: string }>).detail;
        if (detail.taskId && detail.taskId !== taskId) return;
        core.handleFileSelected(toExplorerPath(detail.path, sandboxEnabled ? mountPath : taskPath), detail.line);
    }

</script>

<div class={["explorer-view", (core.editorFullscreen && core.activeFilePath) && 'fullscreen']} role="dialog" aria-label={t('explorer.taskView.aria')}>
    <ExplorerHeader
        pathLabel={toHomeRelative(taskPath)}
        pathClamped
        closeAria={t('explorer.taskView.closeAria')}
        branch={selectedBranch}
        projectId={projectId}
        statusColor={statusColor}
        changesOpen={changesOpen}
        onChangesOpen={onChangesOpen}
        onCloseRequest={() => { core.editorFullscreen = false; core.closeCommitDiff(); onClose(); }}
        onOpenTerminal={onOpenTerminal}
        terminalHref={taskTerminalHref(projectId, taskId)}
    />

    <ExplorerWorkspace
        {core}
        {layout}
        isMobile={isMobileCtx.isMobile}
        branch={selectedBranch}
        projectId={projectId}
        projectPath={taskPath}
        containerPath={mountPath}
        taskId={taskId}
        folderPath={currentFolderPath}
        changesOpen={changesOpen}
        onChangesOpen={onChangesOpen}
    >
        {#snippet browser()}
            <TaskFileBrowser
                projectId={projectId}
                projectName={projectName}
                taskId={taskId}
                taskPath={taskPath}
                initialPath={currentFolderPath}
                sandboxEnabled={sandboxEnabled}
                unsavedFiles={[...core.unsavedFiles]}
                pendingFsEvent={core.pendingFsEvent}
                onFileSelected={core.handleFileSelected}
                onFileCreated={core.handleFileCreated}
                onDeleted={core.handleFilesDeleted}
                onPathChange={(p) => urlRouter.navigateFolder(projectId, p)}
                onToggleFind={core.toggleFind}
            />
        {/snippet}
    </ExplorerWorkspace>
</div>

<style>
    @import '$lib/styles/explorer.css';
</style>
