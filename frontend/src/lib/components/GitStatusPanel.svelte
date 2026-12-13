<script lang="ts">
    import { onMount, onDestroy } from 'svelte';
    import type { DiffBlock, DiffFile, DiffImageSource } from '$lib/types/diff';
    import { gitStatusLabel, gitStatusAbsentFromHead, gitStatusColor } from '$lib/utils/git-status';
    import { discardReport } from '$lib/utils/git-discard';
    import { blockKey } from '$lib/utils/diff-parser';
    import { confirmList } from '$lib/utils/file-selection';
    import { sortPathsRootLast } from '$lib/utils/sort-paths';
    import { t } from '$lib/i18n';
    import { getGitStatus, getProjectDiffFiles, getCommitDiffFiles, getProjectDiffFile, stageProjectPaths, commitProject, discardProjectPaths, revertProjectBlocks, revertProjectUndo, pullProject, pushProject, fetchProjectRemote, getGitLogFull } from '$lib/api';
    import type { GitBatchResult, RevertResult } from '$lib/api';
    import type { GitCommit } from '$lib/types';
    import { dialogStore } from '$lib/stores';
    import { loadAppSetting, saveAppSetting } from '$lib/storage';
    import { useFileSelection } from '$lib/composables/use-file-selection.svelte';
    import { useLazyComponent } from '$lib/composables/use-lazy-component.svelte';
    import FileContextMenu, { type FileMenuItem } from './FileContextMenu.svelte';
    import SelectionActionBar from './SelectionActionBar.svelte';
    import Icon from './Icon.svelte';
    import StageSign from './StageSign.svelte';
    import EmptyState from './EmptyState.svelte';
    import Spinner from './Spinner.svelte';
    import closeIcon from '$lib/assets/icons/close.svg?raw';
    import fileTextIcon from '$lib/assets/icons/file-text.svg?raw';
    import ResizeHandle from './ResizeHandle.svelte';
    import DiscardSign from './DiscardSign.svelte';

    const diffViewer = useLazyComponent(() => import('./DiffViewer.svelte'));

    let { projectId, projectPath, onClose, isMobile, onCommitted, onUpdated, onEditFile }: {
        projectId: string;
        projectPath: string;
        onClose: () => void;
        isMobile: boolean;
        onCommitted?: () => void;
        onUpdated?: () => void;
        onEditFile?: (path: string, line?: number) => void;
    } = $props();

    interface StatusEntry {
        path: string;
        status: string; // M, A, D, ?, R, U, C
    }

    interface UntrackedEntry {
        path: string;
        fileSize?: number;
        isBinary?: boolean;
        truncated?: boolean;
        origAdded?: number;
        loading?: boolean;
        file: DiffFile;
    }

    let stagedEntries = $state<StatusEntry[]>([]);
    let unstagedEntries = $state<StatusEntry[]>([]);

    let stagedDiffFiles = $state<DiffFile[]>([]);
    let unstagedDiffFiles = $state<DiffFile[]>([]);
    let unstagedUntracked = $state<UntrackedEntry[]>([]);

    let loading = $state(true);
    let selectedPath = $state('');
    let headHash = $state('');
    // The git author identity the server reports for this project; the commit request sends it back.
    let authorName = $state('');
    let authorEmail = $state('');

    const EMPTY_TREE = '4b825dc642cb6eb9a060e54bf899d69f826635b6';
    // "Current" (the working tree) in the From dropdown.
    const CURRENT_TREE = '__current__';
    let commits = $state<GitCommit[]>([]);
    let fromCommit = $state('');
    let toCommit = $state('');
    let compareDiff = $state<DiffFile[]>([]);
    // Each of the panel's two comparisons names the refs the viewer reads its sides from; a side with no ref
    // is the file on disk, which is what `new: ''` means to GET /api/fs/read.
    let workingImageSource = $derived<DiffImageSource>({ project: projectId, working: { old: 'HEAD' } });
    let compareImageSource = $derived<DiffImageSource>({ project: projectId, committed: { old: fromCommit, new: toCommit } });
    let compareLoading = $state(false);
    let compareError = $state('');
    let showFromDropdown = $state(false);
    let showToDropdown = $state(false);
    // svelte-ignore non_reactive_update — DOM refs via bind:this
    let fromDropdownEl: HTMLDivElement | null = null;
    // svelte-ignore non_reactive_update — DOM refs via bind:this
    let toDropdownEl: HTMLDivElement | null = null;
    let fromInputValue = $state('');
    let fromInputFocused = $state(false);
    // svelte-ignore non_reactive_update — DOM ref via bind:this
    let fromInputEl: HTMLInputElement | null = null;
    let filteredFromCommits = $derived.by(() => {
        const query = fromInputValue.trim().toLowerCase();
        if (!query) return commits;
        // If query matches the current selection's short hash, show all commits
        const currentFrom = commits.find(c => c.hash === fromCommit);
        if (currentFrom && query === currentFrom.short.toLowerCase()) return commits;
        return commits.filter(c =>
            c.hash.toLowerCase().includes(query) ||
            c.short.toLowerCase().includes(query) ||
            c.subject.toLowerCase().includes(query)
        );
    });
    let toInputValue = $state('');
    // svelte-ignore non_reactive_update — DOM ref via bind:this
    let toInputEl: HTMLInputElement | null = null;
    let toInputFocused = $state(false);
    let filteredToCommits = $derived.by(() => {
        const query = toInputValue.trim().toLowerCase();
        if (!query) return commits;
        // If query matches the current selection's short hash, show all commits
        const currentTo = commits.find(c => c.hash === toCommit);
        if (currentTo && query === currentTo.short.toLowerCase()) return commits;
        return commits.filter(c =>
            c.hash.toLowerCase().includes(query) ||
            c.short.toLowerCase().includes(query) ||
            c.subject.toLowerCase().includes(query)
        );
    });

    function toggleFromDropdown() {
        showFromDropdown = !showFromDropdown;
        showToDropdown = false;
        if (showFromDropdown) fromInputEl?.focus();
    }
    function toggleToDropdown() {
        showToDropdown = !showToDropdown;
        showFromDropdown = false;
        if (showToDropdown) toInputEl?.focus();
    }
    function closeDropdowns() {
        showFromDropdown = false;
        showToDropdown = false;
    }

    // Arrow Up/Down, Enter and Escape move through the dropdown listboxes.
    let activeFromIndex = $state(-1);
    let activeToIndex = $state(-1);

    function handleFromKeydown(e: KeyboardEvent) {
        const items = fromDropdownEl?.querySelectorAll('.commit-dropdown-item') as NodeListOf<HTMLButtonElement> | undefined;
        if (e.key === 'Enter') {
            e.preventDefault();
            if (items && activeFromIndex >= 0 && activeFromIndex < items.length) {
                items[activeFromIndex]?.click();
            } else {
                const trimmed = fromInputValue.trim();
                if (trimmed) {
                    if (trimmed.toLowerCase() === 'current') {
                        fromCommit = CURRENT_TREE;
                    } else {
                        const matched = commits.find(c => c.hash === trimmed || c.short === trimmed);
                        fromCommit = matched ? matched.hash : trimmed;
                    }
                }
                closeDropdowns();
                fromInputEl?.blur();
            }
            return;
        }
        if (!items || items.length === 0) {
            if (e.key === 'ArrowDown') {
                e.preventDefault();
                showFromDropdown = true;
                showToDropdown = false;
            }
            return;
        }
        if (e.key === 'ArrowDown') {
            e.preventDefault();
            showFromDropdown = true;
            showToDropdown = false;
            activeFromIndex = (activeFromIndex + 1) % items.length;
            items[activeFromIndex]?.focus();
        } else if (e.key === 'ArrowUp') {
            e.preventDefault();
            showFromDropdown = true;
            showToDropdown = false;
            activeFromIndex = (activeFromIndex - 1 + items.length) % items.length;
            items[activeFromIndex]?.focus();
        } else if (e.key === 'Escape') {
            e.preventDefault();
            closeDropdowns();
            fromInputEl?.focus();
        }
    }

    function handleToKeydown(e: KeyboardEvent) {
        const items = toDropdownEl?.querySelectorAll('.commit-dropdown-item') as NodeListOf<HTMLButtonElement> | undefined;
        if (e.key === 'Enter') {
            e.preventDefault();
            if (items && activeToIndex >= 0 && activeToIndex < items.length) {
                items[activeToIndex]?.click();
            } else {
                const trimmed = toInputValue.trim();
                if (trimmed) {
                    const matched = commits.find(c => c.hash === trimmed || c.short === trimmed);
                    toCommit = matched ? matched.hash : trimmed;
                }
                closeDropdowns();
                toInputEl?.blur();
            }
            return;
        }
        if (!items || items.length === 0) {
            if (e.key === 'ArrowDown') {
                e.preventDefault();
                showToDropdown = true;
                showFromDropdown = false;
            }
            return;
        }
        if (e.key === 'ArrowDown') {
            e.preventDefault();
            showToDropdown = true;
            showFromDropdown = false;
            activeToIndex = (activeToIndex + 1) % items.length;
            items[activeToIndex]?.focus();
        } else if (e.key === 'ArrowUp') {
            e.preventDefault();
            showToDropdown = true;
            showFromDropdown = false;
            activeToIndex = (activeToIndex - 1 + items.length) % items.length;
            items[activeToIndex]?.focus();
        } else if (e.key === 'Escape') {
            e.preventDefault();
            closeDropdowns();
            toInputEl?.focus();
        }
    }

    function handleListItemFocus(index: number, dropdown: 'from' | 'to') {
        if (dropdown === 'from') {
            activeFromIndex = index >= 0 ? index + 1 : 0; // +1 for "Current" button offset
        } else {
            activeToIndex = index;
        }
    }

    function handleFromInput(e: Event) {
        const value = (e.target as HTMLInputElement).value;
        fromInputValue = value;
        showFromDropdown = true;
        showToDropdown = false;
        activeFromIndex = -1;
    }

    function handleFromInputBlur() {
        fromInputFocused = false;
        // The delay lets a click on a dropdown item arrive first.
        setTimeout(() => {
            // The dropdown stays open when focus moved to one of its items (arrow-key navigation).
            if (fromDropdownEl && fromDropdownEl.contains(document.activeElement)) return;
            showFromDropdown = false;
            const trimmed = fromInputValue.trim();
            if (!trimmed) return;
            // Handle "Current" sentinel
            if (trimmed.toLowerCase() === 'current') {
                fromCommit = CURRENT_TREE;
                return;
            }
            // A value no commit matches stays as a raw hash.
            const matched = commits.find(c => c.hash === trimmed || c.short === trimmed);
            fromCommit = matched ? matched.hash : trimmed;
        }, 150);
    }

    function handleFromInputFocus() {
        fromInputFocused = true;
        showFromDropdown = true;
        showToDropdown = false;
    }

    function handleToInput(e: Event) {
        const value = (e.target as HTMLInputElement).value;
        toInputValue = value;
        showToDropdown = true;
        showFromDropdown = false;
        activeToIndex = -1;
    }

    function handleToInputBlur() {
        toInputFocused = false;
        // The delay lets a click on a dropdown item arrive first.
        setTimeout(() => {
            // The dropdown stays open when focus moved to one of its items (arrow-key navigation).
            if (toDropdownEl && toDropdownEl.contains(document.activeElement)) return;
            showToDropdown = false;
            // A value no commit matches stays as a raw hash.
            const trimmed = toInputValue.trim();
            if (trimmed) {
                const matched = commits.find(c => c.hash === trimmed || c.short === trimmed);
                toCommit = matched ? matched.hash : trimmed;
            }
        }, 150);
    }

    function handleToInputFocus() {
        toInputFocused = true;
        showToDropdown = true;
        showFromDropdown = false;
    }
    // Component-scoped — one document listener covers the two dropdown elements, so it is gated on the
    // pair rather than on either one.
    $effect(() => {
        function handleClick(e: MouseEvent) {
            if (fromDropdownEl && !fromDropdownEl.contains(e.target as Node) &&
                toDropdownEl && !toDropdownEl.contains(e.target as Node)) {
                closeDropdowns();
            }
        }
        if (showFromDropdown || showToDropdown) {
            document.addEventListener('click', handleClick);
            return () => document.removeEventListener('click', handleClick);
        }
    });

    async function loadCommits() {
        try {
            const resp = await getGitLogFull(projectId, { limit: 50 });
            commits = resp.commits;
            // To is HEAD; From is decided by updateCompareMode().
            if (commits.length > 0) {
                toCommit = commits[0].hash;
            }
        } catch (e) {
            console.error('Failed to load commits:', e);
        }
    }

    async function fetchCompareDiff() {
        if (!fromCommit || !toCommit) return;
        // Skip fetch when "Current" (working tree) is selected — working tree diff is shown directly
        if (fromCommit === CURRENT_TREE) return;
        compareLoading = true;
        compareError = '';
        compareDiff = [];
        diffViewer.load();
        try {
            compareDiff = await getCommitDiffFiles(projectId, fromCommit, toCommit);
        } catch (e: any) {
            compareError = e.message || t('git.fetchDiffFailed');
            compareDiff = [];
        } finally {
            compareLoading = false;
        }
    }

    $effect(() => {
        fromCommit;
        toCommit;
        if (fromCommit && toCommit) {
            fetchCompareDiff();
        }
    });

    // An input that is not focused follows its commit hash, so a reload can update it; a focused one is
    // left alone, because typing a hash is the person's.
    // Seed-on-change: the field holds what the person typed while the focus is in it.
    $effect(() => {
        fromCommit;
        if (!fromInputFocused) {
            if (fromCommit === CURRENT_TREE) {
                fromInputValue = t('git.current');
            } else {
                const commit = commits.find(c => c.hash === fromCommit);
                fromInputValue = commit ? commit.short : fromCommit.substring(0, 7);
            }
        }
    });
    // Seed-on-change: the field holds what the person typed while the focus is in it.
    $effect(() => {
        toCommit;
        if (!toInputFocused) {
            const commit = commits.find(c => c.hash === toCommit);
            toInputValue = commit ? commit.short : toCommit.substring(0, 7);
        }
    });

    // The sidebar width is persisted through storage.ts.
    const DEFAULT_SIDEBAR_WIDTH = 240;
    const MIN_SIDEBAR = 160;
    const MAX_SIDEBAR = 500;
    let sidebarWidth = $state(DEFAULT_SIDEBAR_WIDTH);

    loadAppSetting('kanban:changes:sidebarWidth', DEFAULT_SIDEBAR_WIDTH).then(v => {
        const val = Number.parseInt(String(v), 10);
        if (!isNaN(val) && val >= MIN_SIDEBAR && val <= MAX_SIDEBAR) {
            sidebarWidth = val;
        }
    }).catch(() => {});

    function handleDragStart(_e: MouseEvent | TouchEvent, startX: number) {
        dragStartX = startX;
        dragStartWidth = sidebarWidth;
    }
    let dragStartX = 0;
    let dragStartWidth = 0;
    function handleDragMove(pointerX: number) {
        const delta = pointerX - dragStartX;
        sidebarWidth = Math.max(MIN_SIDEBAR, Math.min(MAX_SIDEBAR, dragStartWidth + delta));
    }
    function handleDragEnd() {
        saveAppSetting('kanban:changes:sidebarWidth', sidebarWidth).catch(() => {});
    }

    // Replace-only: toggleSection assigns a new `Set`, so the proxy would only cost.
    let collapsedSections = $state.raw(new Set<string>());

    let hasContent = $derived(
        stagedDiffFiles.length > 0 ||
        unstagedDiffFiles.length > 0 ||
        stagedEntries.length > 0 ||
        unstagedEntries.length > 0 ||
        unstagedUntracked.length > 0 ||
        compareDiff.length > 0 ||
        compareLoading
    );

    let sortedStagedEntries = $derived(sortPathsRootLast(stagedEntries));
    let sortedUnstagedEntries = $derived(sortPathsRootLast(unstagedEntries));
    let sortedStagedFiles = $derived(sortPathsRootLast(stagedDiffFiles));
    let sortedUnstagedFiles = $derived(sortPathsRootLast(unstagedDiffFiles));

    // ── The sidebar's rows, their selection, and the menu that acts on them ──

    // loadData lists a path in one section only, so a path names one row and can key the selection.

    type ChangesSection = 'staged' | 'unstaged';

    interface ChangesRow {
        path: string;
        status: string;
        /** Also the boundary a shift range stops at. */
        group: ChangesSection;
        /** Position in the flat row order; the selection addresses rows by index. */
        index: number;
        /** Always true: the row type is shared with the Explorer, whose listing has a `..` row. */
        selectable: true;
    }

    interface ChangesGroup {
        id: ChangesSection;
        label: string;
        allLabel: string;
        run: () => void;
        rows: ChangesRow[];
    }

    let groups = $derived.by((): ChangesGroup[] => {
        const flat: ChangesRow[] = [];
        const sections: [ChangesSection, StatusEntry[]][] = [
            ['staged', sortedStagedEntries],
            ['unstaged', sortedUnstagedEntries],
        ];
        return sections.map(([id, entries]) => {
            const list = entries.map(entry => {
                const row: ChangesRow = { path: entry.path, status: entry.status, group: id, index: flat.length, selectable: true };
                flat.push(row);
                return row;
            });
            return {
                id,
                label: t(id === 'staged' ? 'diff.staged' : 'diff.unstaged'),
                allLabel: t(id === 'staged' ? 'git.unstageAll' : 'git.stageAll'),
                run: () => handleStagePaths(list.map(row => row.path), id !== 'staged', 'section', id),
                rows: list,
            };
        });
    });

    /** In render order, which is the order a shift range runs across. */
    let rows = $derived(groups.flatMap(group => group.rows));

    const selection = useFileSelection({ rows: () => rows });

    let selectedRows = $derived(rows.filter(row => selection.isSelected(row.path)));
    /** Stage takes the working-tree rows, Unstage the indexed ones; a mixed selection has both. */
    let selectedBySection = $derived.by(() => {
        const of = (group: ChangesSection) => selectedRows.filter(row => row.group === group).map(row => row.path);
        return { staged: of('staged'), unstaged: of('unstaged') };
    });

    let menu = $state<{ x: number; y: number; onRow: boolean } | null>(null);

    function handleRowClick(e: MouseEvent, row: ChangesRow): void {
        // A plain click moves the diff; ctrl and shift only change the selection.
        if (selection.handleClick(e, row.index)) selectedPath = row.path;
    }

    function openMenuAt(e: MouseEvent | KeyboardEvent, x: number, y: number, row: ChangesRow): void {
        if (selection.handleContextmenu(e)) return;
        e.preventDefault();
        selection.selectRow(row.index);
        menu = { x, y, onRow: true };
    }

    // The space below the rows is where the section-wide actions live.
    function handleListContextmenu(e: MouseEvent): void {
        if ((e.target as HTMLElement).closest('.changes-file-row')) return;
        e.preventDefault();
        menu = { x: e.clientX, y: e.clientY, onRow: false };
    }

    const menuItems = $derived.by((): FileMenuItem[] => {
        const asked = menu;
        if (!asked) return [];
        if (!asked.onRow) {
            return groups
                .filter(group => group.rows.length > 0)
                .map((group): FileMenuItem => ({
                    label: group.allLabel,
                    icon: group.id === 'staged' ? 'unstage' : 'stage',
                    run: group.run,
                }));
        }
        return [
            {
                label: t('git.stage'),
                icon: 'stage',
                disabled: selectedBySection.unstaged.length === 0,
                run: () => handleStagePaths(selectedBySection.unstaged, true),
            },
            {
                label: t('git.unstage'),
                icon: 'unstage',
                disabled: selectedBySection.staged.length === 0,
                run: () => handleStagePaths(selectedBySection.staged, false),
            },
            {
                label: t('explorer.shared.discard'),
                icon: 'discard',
                destructive: true,
                disabled: selectedRows.length === 0,
                run: () => handleDiscardRows(selectedRows),
            },
        ];
    });

    function handleListKeydown(e: KeyboardEvent): void {
        const key = selection.handleKeydown(e);
        if (key?.kind === 'handled') return;
        if (key?.kind === 'menu') {
            const row = rows[key.index];
            if (row) openMenuAt(e, key.at.x, key.at.y, row);
        }
    }

    async function loadData(silent = false): Promise<boolean> {
        // Silent reloads (triggered by stage/unstage) update the panel in place
        if (!silent) loading = true;
        diffViewer.load();
        try {
            const { status, head, authorName: author, authorEmail: email, ahead, behind } = await getGitStatus(projectId);
            headHash = head;
            authorName = author;
            authorEmail = email;
            aheadCommits = ahead;
            behindCommits = behind;
            const staged: StatusEntry[] = [];
            const unstaged: StatusEntry[] = [];
            const untrackedPaths: string[] = [];

            for (const line of status.split('\n').filter(l => l.trim())) {
                const indexChar = line[0];
                const workChar = line[1];
                const pathPart = line.substring(3).trim();

                const arrowIdx = pathPart.indexOf(' -> ');
                const filePath = arrowIdx >= 0 ? pathPart.substring(arrowIdx + 4) : pathPart;

                if (indexChar !== ' ' && indexChar !== '?') {
                    staged.push({ path: filePath, status: indexChar });
                }
                if (workChar === '?') {
                    unstaged.push({ path: filePath, status: '?' });
                    untrackedPaths.push(filePath);
                } else if (workChar !== ' ' && workChar !== indexChar) {
                    const existing = staged.find(s => s.path === filePath);
                    if (!existing) {
                        unstaged.push({ path: filePath, status: workChar });
                    }
                }
            }

            stagedEntries = staged;
            unstagedEntries = unstaged;

            const [stagedFiles, unstagedFiles, untrackedMeta] = await Promise.all([
                getProjectDiffFiles(projectId, { cached: true }).catch(() => []),
                getProjectDiffFiles(projectId).catch(() => []),
                Promise.all(untrackedPaths.map(async (path) => {
                    try {
                        return { path, meta: await getProjectDiffFile(projectId, path, { meta: true }) };
                    } catch {
                        return { path, meta: undefined };
                    }
                })),
            ]);

            stagedDiffFiles = stagedFiles;
            unstagedDiffFiles = unstagedFiles;
            unstagedUntracked = untrackedMeta.flatMap(({ path, meta }) => {
                if (!meta) return [];
                const added = meta.line_count ?? 0;
                return [{
                    path,
                    fileSize: meta.file_size,
                    isBinary: meta.isBinary,
                    origAdded: added,
                    file: { path, rows: [], added, removed: 0 },
                }];
            });

            return stagedEntries.length > 0 || unstagedEntries.length > 0;
        } catch (e) {
            console.error('Failed to load git status:', e);
            return false;
        } finally {
            if (!silent) loading = false;
        }
    }

    /**
     * updateCompareMode sets the default From/To from whether the working tree has changes: with changes,
     * "Current" (the working tree) against the latest commit; clean, the previous commit against the
     * latest.
     */
    async function updateCompareMode(hasChanges: boolean) {
        if (commits.length === 0) {
            await loadCommits();
        }
        if (hasChanges) {
            fromCommit = CURRENT_TREE;
            fromInputValue = t('git.current');
        } else {
            if (fromCommit === CURRENT_TREE || !fromCommit) {
                fromCommit = commits[0]?.parents?.[0] || (commits.length > 1 ? commits[1].hash : EMPTY_TREE);
                fromInputValue = commits.find(c => c.hash === fromCommit)?.short || fromCommit.substring(0, 7);
            }
        }
        toInputValue = commits.find(c => c.hash === toCommit)?.short || toCommit.substring(0, 7);
    }

    /** Load the full content of an untracked file on-demand for the DiffViewer. */
    async function loadUntrackedFile(path: string) {
        const entry = unstagedUntracked.find(e => e.path === path);
        if (!entry || entry.loading) return;
        entry.loading = true;
        try {
            const data = await getProjectDiffFile(projectId, path);
            if (data.lines?.length) {
                entry.file = {
                    path,
                    rows: data.lines.map((line, i) => ({ lineNumber: i + 1, variant: 'added' as const, text: line })),
                    added: data.line_count ?? data.lines.length,
                    removed: 0,
                    isBinary: false,
                };
            } else if (data.isBinary) {
                entry.file = { path, rows: [], added: data.line_count ?? 0, removed: 0, isBinary: true, fileSize: data.file_size };
            }
        } catch (e) {
            console.error('Failed to load untracked file:', e);
        } finally {
            entry.loading = false;
        }
    }

    function toggleSection(id: string) {
        const next = new Set(collapsedSections);
        if (next.has(id)) next.delete(id);
        else next.add(id);
        collapsedSections = next;
    }

    /** splitPath answers { folder, name }: folder is the parent directories, name is the basename. */
    function splitPath(path: string): { folder: string; name: string } {
        const idx = path.lastIndexOf('/');
        if (idx < 0) return { folder: '', name: path };
        return { folder: path.substring(0, idx), name: path.substring(idx + 1) };
    }

    // Serialize the panel's git writes: each one reloads the panel, so two in flight would read each
    // other's half-applied state.
    let gitWriteQueue: Promise<void> = Promise.resolve();
    function enqueueGitWrite(task: () => Promise<void>): void {
        gitWriteQueue = gitWriteQueue.then(task).catch(() => {});
    }

    /** Reread the panel after a git write, and move the compare selectors to what git now reports. */
    async function refreshAfterWrite(): Promise<void> {
        const hasChanges = await loadData(true);
        await updateCompareMode(hasChanges);
    }

    /** Where a batch git write was pressed from, and what kind of write it was. */
    type WriteOrigin = 'row' | 'section' | 'bar';
    type WriteKind = 'stage' | 'unstage' | 'discard' | 'revert';

    /**
     * The write currently running: the control that was pressed and carries the spinner, the paths it named,
     * and the group header it was pressed in. Every staging and discard control is dead while this is set — a
     * later click would be judged against an index the first write is still moving.
     */
    let gitWrite = $state<{ origin: WriteOrigin; kind: WriteKind; paths: string[]; section: ChangesSection | null } | null>(null);
    let writeBusy = $derived(!!gitWrite);
    /** writeBusyLabel gives the words the spinner waits for. */
    let writeBusyLabel = $derived.by(() => {
        if (!gitWrite) return '';
        return t(gitWrite.kind === 'stage' ? 'git.stageBusy'
            : gitWrite.kind === 'unstage' ? 'git.unstageBusy'
                : gitWrite.kind === 'revert' ? 'git.revertBusy' : 'git.discardBusy');
    });
    const writeBusyId = 'git-write-busy';

    /** What the embedded diff viewer spins for: its rows are the same paths and sections. A block revert is
     *  the exception — its own control carries the spinner. */
    let writePaths = $derived(new Set<string>(gitWrite?.paths ?? []));
    let viewerPendingPaths = $derived(gitWrite?.kind === 'revert' ? new Set<string>() : writePaths);
    let writeSection = $derived(gitWrite?.origin === 'section' ? gitWrite.section : null);

    /** rowRings is true when the running write is the one this row button, group-header action or
     * selection-bar button started, so only that control shows a spinner. A block revert rings no row
     * button: it pressed none of them, and every control is dead meanwhile anyway. */
    function rowRings(path: string, kind: 'stage' | 'discard'): boolean {
        if (!gitWrite || gitWrite.origin !== 'row' || gitWrite.kind === 'revert' || !gitWrite.paths.includes(path)) return false;
        return (gitWrite.kind === 'discard') === (kind === 'discard');
    }

    function sectionRings(section: ChangesSection): boolean {
        return gitWrite?.origin === 'section' && gitWrite.section === section;
    }

    function barRings(kind: WriteKind): boolean {
        return gitWrite?.origin === 'bar' && gitWrite.kind === kind;
    }

    /** Runs one batch git write with its spinner in place. A request that got no answer is reported as a
     *  refusal on every path it named, so the caller always has counts to work from. `A` is the answer a
     *  write carries beyond the counts — a revert's undo token, and nothing else so far. */
    async function withWriteRing<A extends GitBatchResult = GitBatchResult>(
        origin: WriteOrigin,
        kind: WriteKind,
        paths: string[],
        section: ChangesSection | null,
        write: () => Promise<A>,
    ): Promise<A> {
        gitWrite = { origin, kind, paths, section };
        try {
            return await write();
        } catch (e) {
            // No answer means nothing moved, so the counts are all the caller has; whatever else `A` carries
            // is absent, as it must be when nothing was written.
            return { status: 'error', action: kind, applied: [], failed: paths.map(path => ({ path, error: e instanceof Error ? e.message : '' })) } as unknown as A;
        } finally {
            gitWrite = null;
        }
    }

    /** Stage or unstage every path given in one request, then reload once. Refusals are reported by count
     *  and git's first reason. */
    function handleStagePaths(paths: string[], stage: boolean, origin: WriteOrigin = 'row', section: ChangesSection | null = null): void {
        if (paths.length === 0) return;
        enqueueGitWrite(async () => {
            const answer = await withWriteRing(origin, stage ? 'stage' : 'unstage', paths, section, () => stageProjectPaths(projectId, paths, stage));
            if (answer.applied.length > 0) await refreshAfterWrite();
            if (answer.failed.length > 0) {
                dialogStore.showToast(t(stage ? 'git.stageFailed' : 'git.unstageFailed', { count: answer.failed.length, error: answer.failed[0].error }), 'error');
            }
        });
    }

    function pathsOf(section: ChangesSection): string[] {
        return groups.find(group => group.id === section)?.rows.map(row => row.path) ?? [];
    }

    /** Revert every row to HEAD, or delete the ones HEAD never held. A discard cannot be undone, so the
     * confirm dialog is the only guard. */
    async function handleDiscardRows(targets: ChangesRow[], origin: WriteOrigin = 'row'): Promise<void> {
        if (targets.length === 0) return;
        const paths = targets.map(row => row.path);
        // A batch whose every letter sits in HEAD only rewrites files, so it takes the tracked wording at any size.
        const message = targets.every(row => !gitStatusAbsentFromHead(row.status))
            ? t('git.discardTrackedMessage', { count: targets.length })
            : targets.length > 1
                ? t('git.discardBatchMessage')
                : t('git.discardUntrackedMessage');
        const proceed = await dialogStore.showConfirm({
            title: t('git.discardTitle'),
            message,
            items: confirmList(paths, count => t('explorer.shared.deleteMore', { count })),
            confirmText: t('explorer.shared.discard'),
            cancelText: t('app.cancel'),
            variant: 'destructive',
        });
        if (!proceed) return;
        enqueueGitWrite(async () => {
            const answer = await withWriteRing(origin, 'discard', paths, null, () => discardProjectPaths(projectId, paths));
            const report = discardReport(answer);
            if (answer.applied.length === 0) {
                // Nothing moved, so there is nothing to reread.
                dialogStore.showToast(report.message, report.type);
                return;
            }
            // The diff being shown may be one of these.
            if (paths.includes(selectedPath)) selectedPath = '';
            await refreshAfterWrite();
            dialogStore.showToast(report.message, report.type);
        });
    }

    /** The block revert running, as `blockKey` names it. Its own control carries the spinner, and no other
     *  write starts while it runs. */
    let revertingBlock = $state('');

    /** handleRevertBlock takes one run of changed rows back to HEAD — the panel's answer to "not that
     *  change". No confirmation stands in front of it, unlike a whole-file discard: the run is the one the
     *  reader is looking at, and the toast that reports it carries the Undo.
     */
    function handleRevertBlock(path: string, block: DiffBlock, staged: boolean): void {
        if (revertingBlock) return;
        revertingBlock = blockKey(path, block);
        enqueueGitWrite(async () => {
            try {
                const answer = await withWriteRing<RevertResult>('row', 'revert', [path], staged ? 'staged' : 'unstaged',
                    () => revertProjectBlocks(projectId, { path, staged, blocks: [block] }));
                if (answer.applied.length === 0) {
                    // Nothing moved, so there is nothing to reread and nothing to put back.
                    dialogStore.showToast(answer.failed[0]?.error || t('git.revertFailed'), 'error');
                    return;
                }
                // The file being edited may be the one that just lost a change.
                if (path === selectedPath) selectedPath = '';
                await refreshAfterWrite();
                const token = answer.undo_token;
                dialogStore.showToast(t('git.revertedBlock'), 'success', undefined,
                    token ? { label: t('git.undo'), run: () => { undoRevert(token, path, staged); } } : undefined);
            } finally {
                revertingBlock = '';
            }
        });
    }

    /** undoRevert is the toast's button: the lines the revert took come back and the panel reads git again.
     *  The server spends the token on success alone, so a refusal leaves the offer standing. */
    function undoRevert(token: string, path: string, staged: boolean): void {
        if (gitWrite) return;
        enqueueGitWrite(async () => {
            const answer = await withWriteRing('row', 'revert', [path], staged ? 'staged' : 'unstaged',
                () => revertProjectUndo(projectId, token));
            if (answer.applied.length === 0) {
                dialogStore.showToast(answer.failed[0]?.error || t('git.undoFailed'), 'error');
                return;
            }
            await refreshAfterWrite();
            dialogStore.showToast(t('git.revertedBlockUndone'), 'success');
        });
    }

    let pulling = $state(false);
    let pushing = $state(false);

    let aheadCommits = $state(0);
    let behindCommits = $state(0);
    // Counted off the remote-tracking ref, so the pair means "now" only once something has spoken to the
    // remote. Until then, and after a fetch that could not run, the badge is a dash.
    let remoteCountKnown = $state(false);

    const pullLabel = $derived(
        `${t('git.pullFromRemote')} (${remoteCountKnown ? t('git.commitsBehind', { count: behindCommits }) : t('git.commitsUnknown')})`,
    );
    const pushLabel = $derived(`${t('git.pushToRemote')} (${t('git.commitsAhead', { count: aheadCommits })})`);

    /** Ask the server what the remote holds now and take the pair it answers with. It runs after the
     *  opening status read, so the fetched pair is always the one that wrote last, and no silent reload
     *  asks again. */
    async function refreshRemoteCount(): Promise<void> {
        try {
            const { ok, ahead, behind } = await fetchProjectRemote(projectId);
            remoteCountKnown = ok;
            if (ok) {
                aheadCommits = ahead;
                behindCommits = behind;
            }
        } catch {
            remoteCountKnown = false;
        }
    }

    /** Pull from the remote, then refresh the panel in place. */
    async function handlePull() {
        if (pulling || pushing) return;
        pulling = true;
        try {
            await pullProject(projectId);
            remoteCountKnown = true;
            dialogStore.showToast(t('git.pulledFromRemote'), 'success');
            const hasChanges = await loadData(true);
            await updateCompareMode(hasChanges);
            onUpdated?.();
        } catch (e: any) {
            dialogStore.showToast(e.message || t('git.pullFailed'), 'error');
        } finally {
            pulling = false;
        }
    }

    /** Push to the remote, then refresh the panel in place. */
    async function handlePush() {
        if (pulling || pushing) return;
        pushing = true;
        try {
            await pushProject(projectId);
            // A push the remote did not reject proves the branch is not behind and leaves nothing ahead.
            remoteCountKnown = true;
            dialogStore.showToast(t('git.pushedToRemote'), 'success');
            const hasChanges = await loadData(true);
            await updateCompareMode(hasChanges);
            onUpdated?.();
        } catch (e: any) {
            dialogStore.showToast(e.message || t('git.pushFailed'), 'error');
        } finally {
            pushing = false;
        }
    }

    /** Open the commit dialog, with HEAD staleness check first. */
    async function openCommitDialog() {
        // HEAD is checked first, because the panel's HEAD may be out of date.
        if (headHash) {
            try {
                const { head: currentHead } = await getGitStatus(projectId);
                if (currentHead !== headHash) {
                    const proceed = await dialogStore.showConfirm({
                        title: t('git.repoChangedTitle'),
                        message: t('git.repoChangedMessage'),
                        confirmText: t('git.refreshAndCommit'),
                        cancelText: t('git.commitAnyway'),
                    });
                    if (proceed) {
                        const hasChanges = await loadData();
                        await updateCompareMode(hasChanges);
                    }
                }
            } catch {
                // If status check fails, proceed with commit anyway
            }
        }
        const message = await dialogStore.showCommitDialog({
            message: '',
            confirmText: t('git.commit'),
            cancelText: t('app.cancel'),
            authorName: authorName,
            authorEmail: authorEmail,
        });
        if (!message) return;
        try {
            await commitProject(projectId, message.trim());
            onCommitted?.();
            onClose();
        } catch (e: any) {
            dialogStore.showToast(e.message || t('git.commitFailed'), 'error');
        }
    }

    /** Handle line click from DiffViewer — open file in the shared file editor via the explorer. */
    function handleLineClick(filePath: string, lineNumber: number) {
        // The absolute path is the project root plus the relative diff path.
        const absPath = projectPath.endsWith('/') ? projectPath + filePath : projectPath + '/' + filePath;
        if (onEditFile) onEditFile(absPath, lineNumber);
    }

    function handleKeydown(e: KeyboardEvent) {
        if (e.key !== 'Escape') return;
        // Rows a person is holding get the key first: giving them back is not "close the panel".
        if (selection.releaseSelection()) return;
        onClose();
    }

    onMount(() => {
        loadData().then(async (hasChanges) => {
            await updateCompareMode(hasChanges);
            await refreshRemoteCount();
        });
        window.addEventListener('keydown', handleKeydown);
    });

    onDestroy(() => {
        window.removeEventListener('keydown', handleKeydown);
    });
</script>

<div class="git-status-panel">
    <div class="panel-header">
        <button class="close-btn" onclick={onClose} aria-label={t('git.closePanelAria')} title={t('explorer.shared.closeEscape')}>
            <Icon src={closeIcon} width={12} height={12} />
        </button>
        <span class="panel-title">{t('git.changes')}</span>
        <div class="commit-selectors" role="group" aria-label={t('git.compareAria')}>
            {#snippet commitList(commits: GitCommit[], selected: string, idBase: string, query: string, onPick: (commit: GitCommit) => void, onKeydown: (e: KeyboardEvent) => void, onFocusItem: (index: number) => void)}
                {#each commits as commit, i}
                    <button
                        id={`${idBase}-item-${i}`}
                        class="commit-dropdown-item"
                        class:active={commit.hash === selected}
                        onclick={() => onPick(commit)}
                        onkeydown={onKeydown}
                        onfocus={() => onFocusItem(i)}
                        role="option"
                        aria-selected={commit.hash === selected}
                    >
                        {#if commit.hash === selected}
                            <svg width="8" height="8" viewBox="0 0 8 8" fill="none" aria-hidden="true">
                                <polyline points="1.5,4 3,5.5 6.5,2" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                            </svg>
                        {:else}
                            <span class="commit-check-empty"></span>
                        {/if}
                        <span class="commit-dropdown-hash">{commit.short}</span>
                        <span class="commit-dropdown-subject" title={commit.subject}>{commit.subject}</span>
                    </button>
                {/each}
                {#if commits.length === 0 && query.trim()}
                    <div class="commit-dropdown-empty">{t('git.noMatchingCommits')}</div>
                {/if}
            {/snippet}
            <div class="commit-selector" class:open={showFromDropdown} bind:this={fromDropdownEl}>
                <div class="commit-combobox">
                    <svg class="commit-combobox-icon" width="10" height="10" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                        <circle cx="8" cy="8" r="5" stroke="currentColor" stroke-width="1.5"/>
                        <path d="M8 5v6M5 8h6" stroke="currentColor" stroke-width="1.2" stroke-linecap="round"/>
                    </svg>
                    <input
                        id="compare-from-input"
                        bind:this={fromInputEl}
                        type="text"
                        class="commit-combobox-input"
                        placeholder={t('git.commitQueryPlaceholder')}
                        value={fromInputValue}
                        oninput={handleFromInput}
                        onkeydown={handleFromKeydown}
                        onblur={handleFromInputBlur}
                        onfocus={handleFromInputFocus}
                        aria-label={t('git.fromCommitAria')}
                        aria-expanded={showFromDropdown}
                        aria-controls="compare-from-listbox"
                        aria-autocomplete="list"
                        role="combobox"
                        autocomplete="off"
                    />
                    <button
                        type="button"
                        class="commit-combobox-toggle"
                        onclick={toggleFromDropdown}
                        aria-label={showFromDropdown ? t('git.hideSuggestionsAria') : t('git.showSuggestionsAria')}
                    >
                        <svg width="8" height="8" viewBox="0 0 8 8" fill="none" aria-hidden="true">
                            <polyline points="1.5,2.5 4,5.5 6.5,2.5" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                        </svg>
                    </button>
                </div>
                {#if showFromDropdown}
                    <div id="compare-from-listbox" class="commit-dropdown-list" role="listbox" aria-labelledby="compare-from-input">
                        <button
                            id="compare-from-item-current"
                            class="commit-dropdown-item"
                            class:active={fromCommit === CURRENT_TREE}
                            onclick={() => { fromCommit = CURRENT_TREE; fromInputValue = t('git.current'); showFromDropdown = false; fromInputEl?.blur(); }}
                            onkeydown={handleFromKeydown}
                            onfocus={() => handleListItemFocus(-1, 'from')}
                            role="option"
                            aria-selected={fromCommit === CURRENT_TREE}
                        >
                            {#if fromCommit === CURRENT_TREE}
                                <svg width="8" height="8" viewBox="0 0 8 8" fill="none" aria-hidden="true">
                                    <polyline points="1.5,4 3,5.5 6.5,2" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                                </svg>
                            {:else}
                                <span class="commit-check-empty"></span>
                            {/if}
                            <span class="commit-dropdown-hash" style="color: var(--color-status-green)">●</span>
                            <span class="commit-dropdown-subject">{t('git.current')}</span>
                        </button>
                        {@render commitList(filteredFromCommits, fromCommit, 'compare-from', fromInputValue,
                            (commit) => { fromCommit = commit.hash; fromInputValue = commit.short; showFromDropdown = false; fromInputEl?.blur(); },
                            handleFromKeydown, (i) => handleListItemFocus(i, 'from'))}
                    </div>
                {/if}
            </div>

            <svg class="commit-arrow-icon" width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true" role="presentation">
                <path d="M4 8h8M10 5l3 3-3 3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
            </svg>

            <div class="commit-selector" class:open={showToDropdown} bind:this={toDropdownEl}>
                <div class="commit-combobox">
                    <svg class="commit-combobox-icon" width="10" height="10" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                        <circle cx="8" cy="8" r="5" stroke="currentColor" stroke-width="1.5"/>
                        <path d="M8 5v6M5 8h6" stroke="currentColor" stroke-width="1.2" stroke-linecap="round"/>
                    </svg>
                    <input
                        id="compare-to-input"
                        bind:this={toInputEl}
                        type="text"
                        class="commit-combobox-input"
                        placeholder={t('git.commitQueryPlaceholder')}
                        value={toInputValue}
                        oninput={handleToInput}
                        onkeydown={handleToKeydown}
                        onblur={handleToInputBlur}
                        onfocus={handleToInputFocus}
                        aria-label={t('git.toCommitAria')}
                        aria-expanded={showToDropdown}
                        aria-controls="compare-to-listbox"
                        aria-autocomplete="list"
                        role="combobox"
                        autocomplete="off"
                    />
                    <button
                        type="button"
                        class="commit-combobox-toggle"
                        onclick={toggleToDropdown}
                        aria-label={showToDropdown ? t('git.hideSuggestionsAria') : t('git.showSuggestionsAria')}
                    >
                        <svg width="8" height="8" viewBox="0 0 8 8" fill="none" aria-hidden="true">
                            <polyline points="1.5,2.5 4,5.5 6.5,2.5" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                        </svg>
                    </button>
                </div>
                {#if showToDropdown}
                    <div id="compare-to-listbox" class="commit-dropdown-list" role="listbox" aria-labelledby="compare-to-input">
                        {@render commitList(filteredToCommits, toCommit, 'compare-to', toInputValue,
                            (commit) => { toCommit = commit.hash; toInputValue = commit.short; showToDropdown = false; toInputEl?.blur(); },
                            handleToKeydown, (i) => handleListItemFocus(i, 'to'))}
                    </div>
                {/if}
            </div>
        </div>

        <!-- The screen-reader live region for diff updates -->
        <div class="sr-only" aria-live="polite" aria-atomic="true">
            {#if compareLoading}{t('git.loadingCommitDiff')}{:else if compareError}{t('git.diffError')} {compareError}{:else if compareDiff.length > 0}{t('git.showingDiffWith')} {t('diff.shared.file', { count: compareDiff.length })}{/if}
        </div>

        <div class="panel-actions">
            <!-- Each of the two sync buttons is dead because the other one is running, and a button's name
                 says only what it would do. The wait lives here so it is read, not hovered. -->
            <span id="git-sync-busy" class="sr-only">{pulling ? t('git.pullBusy') : pushing ? t('git.pushBusy') : ''}</span>
            <button class="panel-icon-btn" onclick={handlePull} disabled={pulling || pushing} title={pulling ? t('git.pullBusy') : pullLabel} aria-label={pullLabel} aria-describedby={pulling || pushing ? 'git-sync-busy' : undefined}>
                {#if pulling}
                    <Spinner size={12} decorative />
                {:else}
                    <svg width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                        <path d="M8 3v7M5 7l3 3 3-3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                        <path d="M3 13h10" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
                    </svg>
                {/if}
                <span class="panel-count" aria-hidden="true">{remoteCountKnown ? behindCommits : '—'}</span>
            </button>
            <button class="panel-icon-btn" onclick={handlePush} disabled={pulling || pushing} title={pushing ? t('git.pushBusy') : pushLabel} aria-label={pushLabel} aria-describedby={pulling || pushing ? 'git-sync-busy' : undefined}>
                {#if pushing}
                    <Spinner size={12} decorative />
                {:else}
                    <svg width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                        <path d="M8 10V3M5 6l3-3 3 3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                        <path d="M3 13h10" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
                    </svg>
                {/if}
                <span class="panel-count" aria-hidden="true">{aheadCommits}</span>
            </button>
            <button
                class="panel-commit-btn"
                disabled={stagedEntries.length === 0}
                onclick={openCommitDialog}
                title={stagedEntries.length > 0 ? t('git.commitStagedAria') : t('git.nothingStagedAria')}
                aria-label={stagedEntries.length > 0 ? t('git.commitStagedAria') : t('git.nothingStagedAria')}
            >
                <svg width="12" height="12" viewBox="0 0 16 16" fill="none">
                    <circle cx="8" cy="8" r="6" stroke="currentColor" stroke-width="1.2"/>
                    <path d="M5.5 8l2 2 3.5-4" stroke="currentColor" stroke-width="1.2" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
                <span>{t('git.commit')}</span>
            </button>
        </div>
    </div>

    {#if loading}
        <div class="panel-loading">
            <Spinner size={20} decorative />
            <span>{t('diff.loadingChanges')}</span>
        </div>
    {:else if !hasContent}
        <EmptyState class="pane-fill" title={t('diff.noChanges')} icon={fileTextIcon} />
    {:else}
        <div class="panel-body">
            <div class="changes-sidebar" class:hidden={isMobile} style="width: {sidebarWidth}px">
                <!-- Names the wait; each disabled control points here. -->
                {#if writeBusy}
                    <span id={writeBusyId} class="sr-only">{writeBusyLabel}</span>
                {/if}
                <!-- svelte-ignore a11y_interactive_supports_focus — its rows are what a keyboard reaches. -->
                <div
                    class="changes-scroll"
                    role="tree"
                    aria-label={t('git.changesListAria')}
                    oncontextmenu={handleListContextmenu}
                    onkeydown={handleListKeydown}
                >
                    {#each groups as group}
                        {#if group.rows.length > 0}
                        <div class="changes-section">
                            <button class="changes-section-header" type="button" onclick={() => toggleSection(group.id)} aria-expanded={!collapsedSections.has(group.id)}>
                                <svg class="changes-chevron" class:expanded={!collapsedSections.has(group.id)} width="10" height="10" viewBox="0 0 16 16" fill="none">
                                    <path d="M6 4l4 4-4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                                </svg>
                                <span>{group.label}</span>
                                <span class="changes-section-count">{group.rows.length}</span>
                                <span class="changes-section-action" role="button" tabindex="0" aria-busy={sectionRings(group.id) || undefined} aria-describedby={writeBusy ? writeBusyId : undefined} onclick={(e) => { e.stopPropagation(); if (!writeBusy) group.run(); }} onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); e.stopPropagation(); if (!writeBusy) group.run(); } }} title={group.allLabel} aria-label={group.allLabel}>
                                    {#if sectionRings(group.id)}
                                        <Spinner size={12} decorative />
                                    {:else}
                                        <StageSign stage={group.id !== 'staged'} size={10} />
                                    {/if}
                                </span>
                            </button>
                            {#if !collapsedSections.has(group.id)}
                            <div class="changes-section-body" role="group" aria-label={group.label}>
                                {#each group.rows as row}
                                    {@const { folder, name } = splitPath(row.path)}
                                    {@const indexed = row.group === 'staged'}
                                    <div class="changes-file-row">
                                        <button
                                            class="changes-file-item"
                                            class:selected={selectedPath === row.path || selection.isSelected(row.path)}
                                            role="treeitem"
                                            aria-selected={selection.isSelected(row.path)}
                                            data-index={row.index}
                                            onclick={(e) => handleRowClick(e, row)}
                                            oncontextmenu={(e) => openMenuAt(e, e.clientX, e.clientY, row)}
                                            onpointerdown={(e) => selection.handlePointerDown(e, row.index)}
                                            onpointermove={selection.handlePointerMove}
                                            onpointerup={selection.cancelLongPress}
                                            onpointercancel={selection.cancelLongPress}
                                            title={row.path}
                                        >
                                            <span class="changes-file-basename">{name}</span>
                                            {#if folder}<span class="changes-file-folder">{folder}</span>{/if}
                                            <span class="changes-file-badge" style="color: {gitStatusColor(row.status)}" title={gitStatusLabel(row.status)}>
                                                {row.status === '?' ? '??' : row.status}
                                            </span>
                                        </button>
                                        <button
                                            class="changes-stage-btn"
                                            type="button"
                                            disabled={writeBusy}
                                            aria-busy={rowRings(row.path, 'stage') || undefined}
                                            aria-describedby={writeBusy ? writeBusyId : undefined}
                                            onclick={() => handleStagePaths([row.path], !indexed)}
                                            title={t(indexed ? 'git.unstageFile' : 'git.stageFile', { path: row.path })}
                                            aria-label={t(indexed ? 'git.unstageFile' : 'git.stageFile', { path: row.path })}
                                        >
                                            {#if rowRings(row.path, 'stage')}
                                                <Spinner size={12} decorative />
                                            {:else}
                                                <StageSign stage={!indexed} size={10} />
                                            {/if}
                                        </button>
                                        <button
                                            class="changes-discard-btn"
                                            type="button"
                                            disabled={writeBusy}
                                            aria-busy={rowRings(row.path, 'discard') || undefined}
                                            aria-describedby={writeBusy ? writeBusyId : undefined}
                                            onclick={() => handleDiscardRows([row])}
                                            title={t('git.discardFile', { path: row.path })}
                                            aria-label={t('git.discardFile', { path: row.path })}
                                        >
                                            {#if rowRings(row.path, 'discard')}
                                                <Spinner size={12} decorative />
                                            {:else}
                                                <DiscardSign size={10} />
                                            {/if}
                                        </button>
                                    </div>
                                {/each}
                            </div>
                            {/if}
                        </div>
                        {/if}
                    {/each}
                </div>

                {#if selection.showActionBar}
                    <SelectionActionBar count={selectedRows.length} onClear={selection.clear}>
                        {#snippet actions()}
                            <button
                                type="button"
                                class="selection-btn btn-ghost"
                                disabled={writeBusy || selectedBySection.unstaged.length === 0}
                                aria-busy={barRings('stage') || undefined}
                                aria-describedby={writeBusy ? writeBusyId : undefined}
                                title={t('git.stage')}
                                aria-label={t('git.stage')}
                                onclick={() => handleStagePaths(selectedBySection.unstaged, true, 'bar')}
                            >
                                {#if barRings('stage')}
                                    <Spinner size={14} decorative />
                                {:else}
                                    <StageSign stage size={14} />
                                {/if}
                            </button>
                            <button
                                type="button"
                                class="selection-btn btn-ghost"
                                disabled={writeBusy || selectedBySection.staged.length === 0}
                                aria-busy={barRings('unstage') || undefined}
                                aria-describedby={writeBusy ? writeBusyId : undefined}
                                title={t('git.unstage')}
                                aria-label={t('git.unstage')}
                                onclick={() => handleStagePaths(selectedBySection.staged, false, 'bar')}
                            >
                                {#if barRings('unstage')}
                                    <Spinner size={14} decorative />
                                {:else}
                                    <StageSign stage={false} size={14} />
                                {/if}
                            </button>
                            <button
                                type="button"
                                class="selection-btn btn-ghost destructive"
                                disabled={writeBusy}
                                aria-busy={barRings('discard') || undefined}
                                aria-describedby={writeBusy ? writeBusyId : undefined}
                                title={t('explorer.shared.discard')}
                                aria-label={t('explorer.shared.discard')}
                                onclick={() => handleDiscardRows(selectedRows, 'bar')}
                            >
                                {#if barRings('discard')}
                                    <Spinner size={14} decorative />
                                {:else}
                                    <DiscardSign size={14} />
                                {/if}
                            </button>
                        {/snippet}
                    </SelectionActionBar>
                {/if}

                {#if menu}
                    <FileContextMenu
                        x={menu.x}
                        y={menu.y}
                        items={menuItems}
                        ariaLabel={t('explorer.shared.menuAria')}
                        onClose={() => menu = null}
                    />
                {/if}
            </div>

            {#if !isMobile}
            <ResizeHandle
                ariaLabel={t('git.resizeSidebarAria')}
                onDragStart={handleDragStart}
                onDragMove={handleDragMove}
                onDragEnd={handleDragEnd}
            />
            {/if}

            <div class="changes-diff">
                {#if fromCommit !== CURRENT_TREE}
                    {#if diffViewer.component}
                        {@const DiffViewer = diffViewer.component}
                        <DiffViewer
                            committedFiles={compareDiff}
                            stagedFiles={[]}
                            unstagedFiles={[]}
                            loading={compareLoading}
                            collapseScope="compare"
                            imageSource={compareImageSource}
                        />
                    {:else}
                        <div class="diff-viewer-loading">{t('git.loadingDiffViewer')}</div>
                    {/if}
                    {#if compareError}
                        <div class="compare-error" role="alert">{compareError}</div>
                    {/if}
                {:else if stagedEntries.length > 0 || unstagedEntries.length > 0 || unstagedUntracked.length > 0 || fromCommit === CURRENT_TREE}
                    {#if diffViewer.component}
                        {@const DiffViewer = diffViewer.component}
                        <DiffViewer
                            stagedFiles={sortedStagedFiles}
                            unstagedFiles={sortedUnstagedFiles}
                            unstagedUntracked={unstagedUntracked}
                            selectedPath={selectedPath}
                            collapseScope="project"
                            onStageFile={(path, stage) => handleStagePaths([path], stage)}
                            onStageAll={() => handleStagePaths(pathsOf('unstaged'), true, 'section', 'unstaged')}
                            onUnstageAll={() => handleStagePaths(pathsOf('staged'), false, 'section', 'staged')}
                            onRevertBlock={handleRevertBlock}
                            revertingBlock={revertingBlock}
                            pendingPaths={viewerPendingPaths}
                            busySection={writeSection}
                            busyLabel={writeBusyLabel}
                            onExpandUntracked={loadUntrackedFile}
                            onLineClick={handleLineClick}
                            imageSource={workingImageSource}
                        />
                    {:else}
                        <div class="diff-viewer-loading">{t('git.loadingDiffViewer')}</div>
                    {/if}
                {/if}
            </div>
        </div>
    {/if}
</div>

<style>
    .git-status-panel {
        display: flex;
        flex-direction: column;
        flex: 1;
        min-height: 0;
        overflow: hidden;
        background: var(--color-surface-1);
    }

    .panel-header {
        display: flex;
        align-items: center;
        gap: 6px;
        padding: 6px 10px;
        border-bottom: 1px solid var(--color-border);
        flex-shrink: 0;
        background: var(--color-surface-2);
        flex-wrap: wrap;
    }
    .panel-title {
        font-size: var(--text-xs);
        font-weight: 600;
        color: var(--color-text-secondary);
        text-transform: uppercase;
        letter-spacing: 0.05em;
        flex-shrink: 0;
    }
    .close-btn {
        padding: 4px;
        border: none;
        background: transparent;
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-radius: var(--radius-sm);
        display: flex;
        align-items: center;
        justify-content: center;
        flex-shrink: 0;
    }
    .close-btn:focus-visible {
        outline: 2px solid var(--color-accent);
        outline-offset: -1px;
    }

    .commit-selectors {
        display: flex;
        align-items: center;
        gap: 4px;
        flex-shrink: 0;
    }
    .panel-actions {
        display: flex;
        align-items: center;
        gap: 6px;
        margin-left: auto;
        flex-shrink: 0;
    }
    .commit-arrow-icon {
        color: var(--color-text-tertiary);
        flex-shrink: 0;
    }
    .commit-selector {
        position: relative;
    }
    .commit-combobox {
        display: flex;
        align-items: center;
        gap: 3px;
        padding: 1px 4px;
        border: 1px solid var(--color-border);
        background: var(--color-surface-1);
        border-radius: var(--radius-sm);
        max-width: 220px;
    }
    .commit-selector.open .commit-combobox-input {
        border-bottom-left-radius: 0;
        border-bottom-right-radius: 0;
    }
    .commit-combobox-icon {
        color: var(--color-text-tertiary);
        flex-shrink: 0;
    }
    .commit-combobox-input {
        flex: 1;
        min-width: 0;
        padding: 2px 4px;
        border: none;
        background: transparent;
        color: var(--color-text-secondary);
        font-size: var(--text-xs);
        font-family: var(--font-mono);
        width: 100%;
    }
    .commit-combobox-input:focus-visible {
        outline: 2px solid var(--color-accent);
        outline-offset: -1px;
    }
    .commit-combobox-input::placeholder {
        color: var(--color-text-tertiary);
        font-style: italic;
    }
    .commit-combobox-toggle {
        display: flex;
        align-items: center;
        justify-content: center;
        padding: 2px;
        border: none;
        background: transparent;
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-radius: var(--radius-sm);
        flex-shrink: 0;
    }
    .commit-combobox-toggle:hover {
        opacity: 1;
        color: var(--color-text-primary);
        background: var(--color-surface-3);
    }
    .commit-combobox-toggle:focus-visible {
        outline: 2px solid var(--color-accent);
        outline-offset: -1px;
    }
    .commit-dropdown-empty {
        padding: 6px 10px;
        color: var(--color-text-tertiary);
        font-size: var(--text-xs);
        font-style: italic;
    }
    .commit-dropdown-list {
        position: absolute;
        top: 100%;
        left: 0;
        z-index: var(--z-dropdown);
        min-width: 260px;
        max-height: 240px;
        overflow-y: auto;
        background: var(--color-surface-2);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        box-shadow: var(--shadow-popover);
        margin-top: 2px;
    }
    .commit-dropdown-item {
        display: flex;
        align-items: center;
        gap: 6px;
        width: 100%;
        padding: 5px 8px;
        border: none;
        background: transparent;
        color: var(--color-text-primary);
        font-size: var(--text-xs);
        text-align: left;
        cursor: pointer;
    }
    .commit-dropdown-item:hover {
        opacity: 1;
        background: var(--color-surface-3);
    }
    .commit-dropdown-item:focus-visible {
        outline: 2px solid var(--color-accent);
        outline-offset: -2px;
        background: var(--color-surface-3);
    }
    .commit-dropdown-item.active {
        color: var(--color-accent-light);
        font-weight: 600;
    }
    .commit-check-empty {
        display: inline-block;
        width: 8px;
    }
    .commit-dropdown-hash {
        font-family: var(--font-mono);
        font-size: var(--text-xs);
        color: var(--color-text-secondary);
        flex-shrink: 0;
        min-width: 3.5rem;
        white-space: nowrap;
    }
    .commit-dropdown-subject {
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        flex: 1;
        min-width: 0;
    }

    .compare-error {
        padding: 8px 12px;
        color: var(--color-status-red);
        font-size: var(--text-xs);
        background: rgb(from var(--color-git-deleted) r g b / 0.1);
        border-top: 1px solid var(--color-border);
        display: flex;
        align-items: center;
        gap: 6px;
    }
    .panel-icon-btn {
        display: flex;
        align-items: center;
        justify-content: center;
        gap: 3px;
        min-width: 22px;
        height: 22px;
        padding: 0 4px;
        border: none;
        background: transparent;
        color: var(--color-text-secondary);
        border-radius: var(--radius-sm);
        flex-shrink: 0;
    }
    .panel-icon-btn:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .panel-icon-btn:disabled,
    .panel-icon-btn:disabled:hover {
        background: transparent;
        color: var(--color-text-secondary);
    }

    .panel-commit-btn {
        display: inline-flex;
        align-items: center;
        gap: 4px;
        padding: 3px 8px;
        border: none;
        background: var(--color-accent-dark);
        color: var(--color-btn-text);
        font-size: var(--text-xs);
        font-weight: 500;
        border-radius: var(--radius-sm);
        white-space: nowrap;
    }
    .panel-count {
        font-family: var(--font-mono);
        font-size: var(--text-2xs);
        line-height: 1;
    }

    .panel-loading {
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        gap: 12px;
        padding: 48px 24px;
        color: var(--color-text-secondary);
        font-size: var(--text-base);
        flex: 1;
        min-height: 0;
    }
    .panel-body {
        display: flex;
        flex: 1;
        overflow: hidden;
        min-height: 0;
    }

    .changes-sidebar {
        flex-shrink: 0;
        /* The selection bar is placed against this box. */
        position: relative;
        border-right: 1px solid var(--color-border);
        background: var(--color-surface-1);
        display: flex;
        flex-direction: column;
        overflow: hidden;
    }
    .changes-scroll {
        flex: 1;
        overflow-y: auto;
        overflow-x: hidden;
        padding: 4px 0;
    }

    .changes-section {
        margin-bottom: 2px;
    }
    .changes-section-header {
        display: flex;
        align-items: center;
        gap: 4px;
        width: 100%;
        padding: 4px 8px;
        border: none;
        background: transparent;
        color: var(--color-text-secondary);
        font-size: var(--text-xs);
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        cursor: pointer;
        text-align: left;
    }
    .changes-section-header:hover {
        color: var(--color-text-primary);
    }
    .changes-chevron {
        flex-shrink: 0;
        color: var(--color-text-tertiary);
        transition: transform var(--dur-base) ease;
    }
    .changes-chevron.expanded {
        transform: rotate(90deg);
    }
    .changes-section-count {
        margin-left: auto;
        font-size: var(--text-xs);
        font-weight: 500;
        color: var(--color-text-tertiary);
    }
    .changes-section-action {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        width: 18px;
        height: 18px;
        padding: 0;
        border: none;
        background: transparent;
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-radius: var(--radius-sm);
        flex-shrink: 0;
    }
    .changes-section-action:hover {
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .changes-section-action:focus-visible {
        outline: 1px solid var(--color-accent);
        outline-offset: 1px;
    }
    .changes-section-body {
        padding: 0 4px;
    }

    .changes-file-row {
        display: flex;
        align-items: center;
        gap: 2px;
    }

    .changes-file-item {
        display: flex;
        align-items: center;
        gap: 6px;
        flex: 1;
        min-width: 0;
        padding: 3px 6px;
        border: none;
        background: transparent;
        color: var(--color-text-primary);
        font-size: var(--text-xs);
        cursor: pointer;
        text-align: left;
        border-radius: var(--radius-sm);
    }
    .changes-file-item:hover {
        opacity: 1;
        background: var(--color-surface-3);
    }
    .changes-file-item.selected {
        background: var(--color-surface-4);
    }
    .changes-file-basename {
        color: var(--color-text-primary);
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        font-family: var(--font-mono);
        flex: 0 1 auto;
        min-width: 0;
    }
    /* The secondary half of the row: the larger factor makes the folder path give way first,
       so a long name ellipsizes instead of pushing the letter out of a clipped row. */
    .changes-file-folder {
        color: var(--color-text-tertiary);
        opacity: 0.6;
        font-family: var(--font-mono);
        flex: 1 3 auto;
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        text-align: right;
        padding: 0 6px;
    }
    /* `margin-left: auto` is what makes one column: a top-level path has no folder span left
       to grow and push the letter right. `review-changes-badge-column.spec.ts` measures it. */
    .changes-file-badge {
        font-size: var(--text-xs);
        font-weight: 700;
        font-family: var(--font-mono);
        flex: 0 0 auto;
        margin-left: auto;
        width: 1.5rem;
        text-align: center;
        user-select: none;
    }

    .changes-stage-btn,
    .changes-discard-btn {
        display: flex;
        align-items: center;
        justify-content: center;
        width: 20px;
        height: 20px;
        padding: 0;
        border: none;
        background: transparent;
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-radius: var(--radius-sm);
        flex-shrink: 0;
        opacity: 0;
        transition: opacity var(--dur-fast) ease;
    }
    .changes-file-row:hover .changes-stage-btn,
    .changes-file-row:hover .changes-discard-btn,
    .changes-stage-btn:focus-visible,
    .changes-discard-btn:focus-visible {
        opacity: 1;
    }
    .changes-stage-btn:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .changes-discard-btn:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-status-red);
    }

    .changes-diff {
        flex: 1;
        min-width: 0;
        display: flex;
        flex-direction: column;
        overflow: hidden;
    }

    .changes-sidebar.hidden {
        display: none;
    }

    @media (max-width: 768px) {
        .changes-sidebar {
            display: none;
        }
        .changes-sidebar:not(.hidden) {
            display: flex;
        }
        .panel-body {
            flex-direction: column;
        }
        .panel-icon-btn {
            width: 44px;
            height: 44px;
        }
        .panel-commit-btn {
            padding: 8px 14px;
            min-height: 44px;
        }
        /* Header: the actions share the "Changes" row (right-aligned), the
           commit comparison selectors drop to their own full-width row. */
        .panel-actions {
            order: 1;
        }
        .commit-selectors {
            order: 2;
            flex-basis: 100%;
        }
        .commit-selector {
            flex: 1;
            min-width: 0;
        }
    }
</style>
