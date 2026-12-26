<script lang="ts">
    import { t } from '$lib/i18n';
    import { baseName, sandboxMountFromPath, taskWorktreeRoot } from '$lib/utils/path';
    import { readFsFile, writeFsFile, imageFileURL, FsReadRefused, isTransientError, statFsPaths } from '$lib/api';
    import { isDisplayableImage } from '$lib/utils/diff-image';
    import { getEditorDraft, setEditorDraft, clearEditorDraft, loadEditorHistory, saveEditorHistory, loadAppSetting, saveAppSetting } from '$lib/storage';
    import { EditorState, Transaction, Compartment, StateField, StateEffect, RangeSet, Range, type Extension, type Text } from '@codemirror/state';
    import { EditorView, keymap } from '@codemirror/view';
    import { defaultKeymap, history, historyKeymap, indentWithTab, redo, undo } from '@codemirror/commands';
    import { bracketMatching, foldGutter, indentOnInput, foldKeymap, defaultHighlightStyle, syntaxHighlighting, indentUnit } from '@codemirror/language';
    import { autocompletion, completionKeymap, closeBrackets, closeBracketsKeymap } from '@codemirror/autocomplete';
    import { LSPClient, serverCompletion, signatureHelp, serverDiagnostics, formatKeymap, renameKeymap, findReferencesKeymap } from '@codemirror/lsp-client';
    import { lspDefinitionActions, failureSentence } from '$lib/utils/lsp-hover-actions';
    import { isInsideWorkspace, relativeToRoot, type DefinitionTarget } from '$lib/utils/lsp-definition';
    import { requestLSPChannel, type LSPTransportOptions, type VirtualTransport } from '$lib/utils/lsp-connection-manager';
    import { lspClientConfig } from '$lib/utils/lsp-client-config';
    import { isLSPAvailable, onServerBusyChange, serverBusy } from '$lib/utils/lsp-connection-manager';
    import { SaveController, EDITOR_SAVE_SETTLED, saveRetryDelayMs } from '$lib/utils/save-state';
    import { errorText } from '$lib/utils/error-text';
    import { restoreScrollTop, restoresSavedOffset } from '$lib/utils/editor-scroll';
    import { connectionStore } from '$lib/stores/connection.svelte';
    import { extensionManager } from '$lib/services/extension-manager.svelte';
    import { uiInjector, INJECTION_POINTS } from '$lib/services/ui-injector.svelte';
    import { isExtensionContentSet } from '$lib/extensions/handlers/editor';
    import BinaryPreviewModal from './BinaryPreviewModal.svelte';
    import PathTooltip from './PathTooltip.svelte';
    import { usePathTooltip } from '$lib/composables/use-path-tooltip.svelte';
    import { previewableBinary } from '$lib/utils/binary-preview';
    import { formatBytes } from '$lib/utils/format';
    let extAnchorEl = $state<HTMLDivElement | null>(null);

    /**
     * The extension frame's home is the anchor: rendered into it on attach, torn out when it leaves the
     * DOM. Reading the point version is what re-mounts the frame when the installed set changes. `taskId`
     * lets a host capability such as preview.serve resolve the task worktree.
     */
    function mountEditorFrame() {
        void uiInjector.getPointVersion(INJECTION_POINTS.FILE_EDITOR);
        return (anchorEl: HTMLElement) => {
            uiInjector.renderSlot(INJECTION_POINTS.FILE_EDITOR, { component: 'FileEditor', filePath, projectId, taskId }, anchorEl);
            return () => uiInjector.teardownSlot(INJECTION_POINTS.FILE_EDITOR, anchorEl);
        };
    }
    import { highlightSelectionMatches } from '@codemirror/search';
    import { drawSelection, dropCursor, highlightActiveLineGutter, highlightActiveLine, rectangularSelection, crosshairCursor, highlightSpecialChars, gutterLineClass, GutterMarker, Decoration, ViewPlugin, type ViewUpdate, type DecorationSet } from '@codemirror/view';
    import { gitGutter, type GitGutterState } from '$lib/utils/git-gutter';
    import { darkTheme, darkSyntax, lightTheme, lightSyntax, lspDocsTheme, isLightTheme } from '$lib/utils/codemirror-theme';
    import { stickyScroll, updateHeadersEffect, sectionHeadersField, buildSectionHeaders, type SectionHeader } from '$lib/utils/sticky-scroll';
    import { keepViewportParsed } from '$lib/utils/keep-viewport-parsed';
    import { closeHoverOnScroll } from '$lib/utils/close-hover-on-scroll';
    import { requestLSPSymbols, flattenSymbols, type LSPSymbol } from '$lib/utils/lsp-symbols';
    import { resolveGutterClickRange, toProjectRelative } from '$lib/utils/line-selection';
    import CustomSearchPanel from './CustomSearchPanel.svelte';
    import EditorFooter from './EditorFooter.svelte';
    import EditorHistoryButtons from './EditorHistoryButtons.svelte';
    import Spinner from './Spinner.svelte';
    import { mount, unmount } from 'svelte';
    import { appStore, dialogStore } from '$lib/stores';
    import { fullscreenToggleTitle } from '$lib/utils/keyboard';
    import { adoptDraft, minimalReplace, reconcileExternalChange } from '$lib/utils/editor-merge';
    import { conflictHighlight, countConflicts, nextConflictLine } from '$lib/utils/editor-conflict';
    import { fsEventConcernsFile, type FsEvent } from '$lib/utils/fs-event';
    import { getLanguageSupport, resolveFile } from '$lib/utils/editor-language';
    import { fileSuffix } from '$lib/utils/file-suffix';
    import { getOutline } from '$lib/utils/editor-outline';
    import { historyDepths, replayDeltas, type EditorHistory } from '$lib/utils/editor-history';
    import { colorPicker, type ColorTarget } from '$lib/utils/editor-color-picker';
    import ColorPicker from './FileEditor/ColorPicker.svelte';
    import Icon from './Icon.svelte';
    import fsExitIcon from '$lib/assets/icons/fullscreen-exit.svg?raw';
    import fsEnterIcon from '$lib/assets/icons/fullscreen-enter.svg?raw';

    let {
        projectId,
        projectPath,
        containerPath,
        taskId,
        filePath,
        targetLine,
        reveal,
        active = true,
        onFocused = () => {},
        onSymbolsUpdate = () => {},
        onSymbolsPending = () => {},
        onHasChanges = () => {},
        onHistoryChange = () => {},
        onClose,
        // mode is 'explorer' (the tab bar's chrome) or 'diff' (the task view's diff-panel editor, with its own header and confirm overlay).
        mode = 'explorer',
        baseRef,
        workspaceDir,
        displayPath: displayPathProp,
        onToggleFullscreen,
        mobileFullscreen,
        isMobile = false,
        closeOnEscape = false,
        pendingFsEvent = null,
        onLinesSelected = null,
        initialScrollTop = 0,
        onScrollTop = () => {},
        focusRequest = 0,
    }: {
        projectId: string;
        projectPath?: string;
        /** The container root this editor's tree is listed by — `/home/sandbox/<project name>` — for a
         *  sandboxed project, where the explorer opens files by their container path. */
        containerPath?: string;
        taskId?: string;
        filePath: string;
        targetLine: number;
        /** Count of reveal requests for this file (see the reveal effect below). */
        reveal?: number;
        active?: boolean;
        pendingFsEvent?: { op: 'create' | 'delete'; path: string } | null;
        onFocused?: (focused: boolean) => void;
        onSymbolsUpdate?: (symbols: LSPSymbol[]) => void;
        /** Called when a symbol extraction starts, so the outline can hold what it shows. */
        onSymbolsPending?: () => void;
        onHasChanges?: (filePath: string, hasChanges: boolean) => void;
        /** This editor's undo stack, reported whenever it changes; see `EditorHistoryButtons`. */
        onHistoryChange?: (history: EditorHistory) => void;
        onClose: (saved: boolean) => void;
        mode?: 'explorer' | 'diff';
        baseRef?: string;
        workspaceDir?: string;
        displayPath?: string;
        onToggleFullscreen?: () => void;
        mobileFullscreen?: boolean;
        /** Narrow layout: the header shows the undo/redo pair. */
        isMobile?: boolean;
        closeOnEscape?: boolean;
        /** Explorer-mode only: invoked with the gutter line selection so the
         *  caller can open a Create Task modal prefilled with the lines. */
        onLinesSelected?: ((sel: { relativePath: string; startLine: number; lines: string[] }) => void) | null;
        /** Restored editor scroll offset, in explorer mode. A `targetLine` jump outranks it. */
        initialScrollTop?: number;
        /** Called (throttled) with the scroller's current scrollTop. */
        onScrollTop?: (top: number) => void;
        /** The caret was asked for on this buffer; 0 is no ask. See the effect that spends it. */
        focusRequest?: number;
    } = $props();

    const fullscreenTitle = $derived(fullscreenToggleTitle(appStore.config));

    let content = $state('');
    let loadedPath = $state('');
    let loading = $derived(!!filePath && filePath !== loadedPath);
    let saving = $state(false);
    const saveController = new SaveController();
    let error = $state('');
    let fileTooLarge = $state(false);
    let fileNotFound = $state(false);
    /** The read refused the bytes as text (415); the suffix decides what is shown instead. */
    let fileBinary = $state(false);
    let imageFailed = $state(false);
    /** Bytes the read refused as text, from GET /api/fs/stat — the notice states a size beside the button. */
    let fileBytes = $state<number | undefined>();
    let binaryPreviewOpen = $state(false);
    /** The states in which this editor holds no text: no CodeMirror, no draft, no save. Bytes the browser
     *  never held cannot be written back, so the save path closes on the same test. */
    const noBuffer = $derived(fileTooLarge || fileNotFound || fileBinary);
    /**
     * The host side of the root this editor's tree is listed by, which the language server is rooted at and
     * from which the file route's name is cut. A diff panel lists the task's own worktree, not the checkout
     * the project row names — so the language server analyzes the task's working files rather than HEAD, and
     * the read names the file the way that repository does; the explorer lists the checkout, or the
     * container's mount for a sandboxed project, which `containerPath` strips instead.
     */
    const treeHostRoot = $derived.by(() => {
        if (mode === 'diff') {
            const taskRoot = taskWorktreeRoot(workspaceDir || '', projectId, taskId || '');
            if (taskRoot) return taskRoot;
        }
        return projectPath || '';
    });
    /** What this file's tree calls it: the name the read route takes and a line selection names. */
    const treeRelative = $derived(toProjectRelative(filePath || '', treeHostRoot, containerPath || ''));
    /** A refused image still has its bytes: the read route's image kind serves them from disk. */
    const imageSrc = $derived(
        fileBinary && !imageFailed && isDisplayableImage(filePath || '')
            ? imageFileURL({ project: projectId, task: taskId, path: treeRelative })
            : ''
    );
    /** Whether an installed extension renders this file; without one this stays the plain notice. */
    const binaryPreviewable = $derived(
        fileBinary && !imageSrc
        && previewableBinary(filePath || '', uiInjector.getRegistrations(INJECTION_POINTS.BINARY_PREVIEW, {
            component: 'FileEditor',
            projectId,
            taskId,
            repoPath: treeRelative,
            filePath: filePath || '',
        }))
    );
    /** The size of a file the read refused as text — one stat, asked only once a file is known binary. */
    async function measureRefusedBytes() {
        if (!filePath) return;
        try {
            const rows = await statFsPaths({ project: projectId, task: taskId || undefined, paths: [filePath] });
            fileBytes = rows[0]?.bytes;
        } catch {
            // A notice without a size still says what it needs to: the file is not text.
        }
    }

    let baselineContent = $state('');       // disk content at load time (for gutter delta tracking)
    let gutterMarkers = $state.raw<Map<number, string[]> | null>(null); // pre-computed markers from server
    let savedContent = $state('');          // disk content for unsaved-changes tracking

    // hasChanges is tracked incrementally: comparing the whole document on every edit costs O(n).
    let hasChanges = $state(false);
    /** Unresolved merge blocks in the buffer. Read from the text, which is the record: a person who
     *  deletes the markers has resolved it. */
    const conflicts = $derived(countConflicts(content));
    let lineCount = $state(0);
    let charCount = $state(0);
    let cursorLine = $state(1);
    let cursorCol = $state(1);

    // The undo stack saveEditorHistory persists: historyBase is the first snapshot, historyDeltas the
    // ordered (from, to, insert) edits applied over it.
    let historyBase = $state('');
    let historyDeltas = $state.raw<{ from: number; to: number; insert: string }[]>([]);
    let canUndo = $state(false);
    let canRedo = $state(false);

    let lspClient: LSPClient | null = null;
    let lspTransport: VirtualTransport | null = null;
    let lspReady = $state(false);
    let lspConnecting = $state(false); // prevents duplicate connections
    /** The backend said this channel has no language server. Only a new channel brings one back, and
     *  `client.connected` cannot say so: the shared socket outlives any one language server. */
    let lspServerGone = $state(false);
    /** Which channel this editor's channel callbacks belong to; every connect takes the next number. */
    let lspChannelEpoch = 0;
    /** Recoveries since this file's server last answered anything. Each chase starts another container, so a
     *  server that dies again is reported rather than chased. Nothing waits on this count. */
    let lspReconnects = 0;
    const maxLSPReconnects = 3;
    let lspError = $state('');
    let lspLanguage = $state(''); // language name for display (e.g., "Go", "TypeScript")
    let lspServerName = $state(''); // server name from LSP (e.g., "gopls")
    let lspServerVersion = $state(''); // server version from LSP (e.g., "v0.15.0")
    let lspMessages = $state.raw<string[]>([]); // LSP server messages for tooltip
    const lspMessageLog = $derived(lspMessages.join('\n'));
    let fileUri = $state('');
    let lspCompartment = new Compartment();
    let wrapCompartment = new Compartment();
    let lspAvailable = $state(false);
    let wordWrap = $state(false);

    loadAppSetting('editor-word-wrap', false).then((saved) => {
        wordWrap = saved;
    });
    let lspWorkspace = $state(''); // workspace path the LSP client is connected to

    let displayPath = $state('');
    let showConfirm = $state(false);
    let filePathSpanEl = $state<HTMLSpanElement | null>(null);
    let filePathTipEl = $state<HTMLDivElement | null>(null);
    const fullDisplayPath = $derived(displayPathProp || baseName(filePath) || filePath);
    const pathTooltip = usePathTooltip({
        text: () => fullDisplayPath,
        isMobile: () => mode === 'diff' && isMobile,
        anchor: () => filePathSpanEl,
        tooltip: () => filePathTipEl,
    });

    $effect(() => {
        onHasChanges(filePath, hasChanges);
    });

    // An fs_event naming another file still gets a delayed reconcile: the watcher reports one path per
    // 500 ms window and drops the rest, so that event is not evidence that this file is unchanged.
    const UNRELATED_EVENT_RECONCILE_MS = 2000;
    let lastHandledEvent: FsEvent | null = null;
    let unrelatedEventTimer: ReturnType<typeof setTimeout> | null = null;

    function clearUnrelatedEventTimer() {
        if (!unrelatedEventTimer) return;
        clearTimeout(unrelatedEventTimer);
        unrelatedEventTimer = null;
    }

    $effect(() => {
        const evt = pendingFsEvent;
        if (!evt) return;
        if (!active) return;
        if (loading || !editorReady || noBuffer) return;
        if (lastHandledEvent === evt) return;
        lastHandledEvent = evt;
        clearUnrelatedEventTimer();
        if (fsEventConcernsFile(evt, filePath, { projectId, taskId, rootPath: projectPath })) {
            void checkExternalChange();
            return;
        }
        unrelatedEventTimer = setTimeout(() => {
            unrelatedEventTimer = null;
            if (!active || loading || noBuffer) return;
            void checkExternalChange();
        }, UNRELATED_EVENT_RECONCILE_MS);
    });

    /**
     * Re-read the file and reconcile it with the buffer, the same way `loadFile` treats a draft the file
     * moved under. A region both sides changed is written into the buffer, so neither side is dropped.
     */
    async function checkExternalChange() {
        const readPath = filePath;
        // The request names the file the way the repository does; the identity this component keys its
        // drafts and its file-switch check by stays the path the explorer handed over.
        const relPath = treeRelative;
        try {
            const disk = await readFsFile({ path: relPath, project: projectId, task: taskId });
            // A file switch during that read: this buffer belongs to whoever is open now.
            if (filePath !== readPath) return;
            // A reload blanks `content` for the length of its read, and merging against that would store
            // what is left of the buffer as a draft.
            if (loading) return;
            const theirs: string = disk.content ?? '';
            const result = reconcileExternalChange(savedContent, content, theirs);
            if (result.kind === 'no-op') return;
            applyDiskContent(result.content, theirs, readPath, parseGutterMarkers(disk.gutter_markers));
            if (result.kind === 'conflict') reportConflict(readPath);
        } catch {
            // A transient read failure leaves the buffer untouched.
        }
    }

    function reportConflict(path: string) {
        dialogStore.showToast(t('editor.externalConflict', { name: baseName(path) || path }), 'error');
    }

    /** Gutter markers as the server reports them: line number to change types. Null when the
     *  response carries none. */
    function parseGutterMarkers(raw: unknown): Map<number, string[]> | null {
        if (!raw || typeof raw !== 'object') return null;
        const m = new Map<number, string[]>();
        for (const [ln, types] of Object.entries(raw as Record<string, unknown>)) {
            if (Array.isArray(types)) m.set(parseInt(ln, 10), types);
        }
        return m;
    }

    /**
     * Move the buffer onto reconciled content and re-baseline to the file's bytes. The path travels with
     * it: the file open when the read began may not be the one open now.
     */
    function applyDiskContent(newContent: string, diskContent: string, path: string, markers: Map<number, string[]> | null = null) {
        if (mode === 'explorer') {
            // The markers the server computed against HEAD replace ones keyed to content that no
            // longer exists, and the baseline moves with them. Assign them before the dispatch: the
            // gutter recomputes inside it, and only when the document changes.
            if (markers) {
                if (gitGutterState) gitGutterState.initialMarkers = markers;
                gutterMarkers = markers;
            }
            if (gitGutterState) gitGutterState.baselineContent = diskContent;
        }
        // The baseline moves before the dispatch: the wait it arms writes a draft, and that has to carry
        // the bytes the buffer now sits on.
        savedContent = diskContent;
        baselineContent = diskContent;
        if (view) {
            // Only what changed is dispatched: replacing the whole document rebuilds every visible
            // line and gutter marker.
            const change = minimalReplace(view.state.doc.toString(), newContent);
            if (change.from !== change.to || change.insert) {
                view.dispatch({ changes: change });
            }
            clearTimeout((view as any)._symbolTimer);
            (view as any)._symbolTimer = setTimeout(extractSymbols, 300);
        }
        content = newContent;
        hasChanges = content !== savedContent;
        // Disk already says what the buffer says, so a waiting write has nothing left to carry.
        if (!hasChanges) cancelSaveRetry();
        lineCount = content ? content.split('\n').length : 0;
        charCount = content.length;
        recordDraft(path, content, diskContent);
    }

    /** The draft record is the buffer plus the bytes it sits on; equal bytes leave no record. Every draft
     *  write comes through here, including the wait that runs after a reconcile cleared the record. */
    function recordDraft(path: string, text: string, base: string) {
        const write = text === base ? clearEditorDraft(path) : setEditorDraft(path, text, base);
        write.catch(() => {});
    }

    // svelte-ignore non_reactive_update — DOM ref via bind:this
    let editorEl: HTMLDivElement | null = null;
    /** The `.file-editor` root — the identity an extension-scoped save request
     * is matched against (see handlers/editor.ts `saveFile`). */
    let rootEl: HTMLDivElement | null = null;
    // svelte-ignore non_reactive_update — DOM ref via bind:this
    let searchContainerEl: HTMLDivElement | null = null;
    // svelte-ignore non_reactive_update — DOM ref via bind:this
    let view: EditorView | null = null;
    // editorReady says the editor view exists; the LSP effect below depends on it.
    let editorReady = $state(false);
    /** The color token the pointer chose, and where it is; the card opens on it and nothing else. */
    let colorCard = $state<ColorTarget | null>(null);
    // A `documentSymbol` request that got no answer is usually the server still loading a cold project, so
    // asking again is armed by what the server says about itself, not by a timer of ours: gopls ends its
    // "Loading packages…" report when the load is done, and the same request answers then. The wait and the
    // cap are for a server that says nothing at all.
    const SYMBOL_LOAD_RETRIES = 3;
    const SYMBOL_LOAD_WAIT_MS = 20000;
    let symbolRetryWatch: (() => void) | null = null;
    let symbolRetryTimer: ReturnType<typeof setTimeout> | null = null;
    let symbolRetries = 0;
    /** The buffer the server last answered symbols for, with the client that answered it: another client is
     *  another server, and it has answered nothing yet. */
    let symbolsAnsweredFor: { uri: string; doc: Text; client: LSPClient; symbols: LSPSymbol[] } | null = null;

    function clearSymbolRetry() {
        symbolRetryWatch?.();
        symbolRetryWatch = null;
        if (symbolRetryTimer) {
            clearTimeout(symbolRetryTimer);
            symbolRetryTimer = null;
        }
    }

    /** armSymbolRetry asks the server once more once it reports it has stopped working, or, if it never
     *  says anything, after a wait longer than a cold project takes to load. */
    function armSymbolRetry() {
        if (symbolRetryWatch || symbolRetries >= SYMBOL_LOAD_RETRIES) return;
        symbolRetries++;
        // A report from another workspace's server is not this one's news, so this waits for the document's
        // own server to say it began and then stopped.
        let said = serverBusy(fileUri ?? '') !== '';
        symbolRetryWatch = onServerBusyChange(() => {
            if (serverBusy(fileUri ?? '') !== '') {
                said = true;
                return;
            }
            if (!said) return;
            clearSymbolRetry();
            extractSymbols();
        });
        symbolRetryTimer = setTimeout(() => {
            symbolRetryTimer = null;
            clearSymbolRetry();
            extractSymbols();
        }, SYMBOL_LOAD_WAIT_MS);
    }

    function resetSymbolRetry() {
        clearSymbolRetry();
        symbolRetries = 0;
        symbolsAnsweredFor = null;
    }
    let searchApp: any = null;
    // svelte-ignore non_reactive_update — focus callback registered by CustomSearchPanel
    let searchFocusFind: (() => void) | null = null;
    let editorCreating = $state(false); // prevent race between loadFile() and $effect
    let gitGutterState: GitGutterState | null = null; // mutable ref for git gutter

    async function extractSymbols() {
        if (!view) return;
        // The outline and the sticky headers read one answer, so a re-extract of bytes the server already
        // answered (a save, a view reconfigure) reuses it. CodeMirror's Text is persistent, so one instance
        // of it is one content.
        const last = symbolsAnsweredFor;
        const reuse = !!last && last.client === lspClient && last.uri === fileUri && last.doc === view.state.doc;
        // `onSymbolsPending` puts the panel back to waiting; an answer already held needs no waiting.
        if (!reuse) onSymbolsPending();
        // LSP document symbols are the primary source for both the outline panel and the sticky-scroll headers.
        const lspSymbols = reuse ? last.symbols : await requestLSPSymbols(lspClient, lspFilePath);
        if (lspSymbols !== null) {
            clearSymbolRetry();
            symbolRetries = 0;
            lspReconnects = 0;
            symbolsAnsweredFor =
                lspClient && fileUri ? { uri: fileUri, doc: view.state.doc, client: lspClient, symbols: lspSymbols } : null;
        }
        // Outline panel: LSP symbols, falling back to Lezer tree analysis
        // when LSP is unavailable for this file or a request failed —
        // the panel must still refresh after edits, and a fresh heuristic
        // beats stale LSP data.
        let symbols = lspSymbols;
        if (!symbols || symbols.length === 0) {
            const visibleKinds = new Set(['function', 'method', 'class', 'struct', 'enum', 'interface', 'type', 'namespace', 'package', 'module', 'file', 'property', 'field', 'constructor', 'constant', 'event', 'heading']);
            symbols = getOutline(filePath, view.state.doc).filter(s => visibleKinds.has(s.kind));
        }
        onSymbolsUpdate(symbols);
        if (lspSymbols === null && lspClient) {
            // LSP is connected but the request failed or timed out
            if (fileUri) {
                try {
                    lspClient.notification('textDocument/didClose', { textDocument: { uri: fileUri } });
                    lspClient.notification('textDocument/didOpen', {
                        textDocument: {
                            uri: fileUri,
                            languageId: resolveFile(filePath).languageId,
                            version: 0,
                            text: view.state.doc.toString(),
                        },
                    });
                } catch {
                    /* ignore — the retry below covers it */
                }
            }
            armSymbolRetry();
            return;
        }

        const flat = flattenSymbols(lspSymbols ?? []);
        const declarations = flat
            .filter((s) => s.kind === 'function' || s.kind === 'class' || s.kind === 'method' || s.kind === 'struct' || s.kind === 'enum' || s.kind === 'interface')
            .map((s) => ({ line: s.line, endLine: s.endLine }));
        const headers: SectionHeader[] = buildSectionHeaders(declarations);
        // Dispatch only when the headers change; a cursor move must not rewrite the field.
        const prev = (view.state.field(sectionHeadersField, false) || []);
        if (
            prev.length !== headers.length ||
            prev.some((h, i) => h.line !== headers[i].line || h.endLine !== headers[i].endLine || h.depth !== headers[i].depth)
        ) {
            view.dispatch({ effects: updateHeadersEffect.of(headers) });
        }
    }

    function openSearchPanel() {
        if (searchApp) {
            // The panel is already open, as after Ctrl+F in the code editor: the ask refocuses the find input.
            searchFocusFind?.();
            return;
        }
        if (!view || !searchContainerEl) return;
        const editorView = view;
        requestAnimationFrame(() => {
            if (searchContainerEl && !searchApp) {
                searchApp = mount(CustomSearchPanel, {
                    target: searchContainerEl,
                    props: {
                        view: editorView,
                        onFocusFind: (fn) => { searchFocusFind = fn; },
                        onClose: () => {
                            unmount(searchApp);
                            searchApp = null;
                            searchFocusFind = null;
                            editorView?.focus();
                        },
                    },
                });
            }
        });
    }

    // Keymap that replaces the default search key with the app's panel and adds the save shortcut
    const searchKeymapOverride = keymap.of([
        {
            key: 'Ctrl-f',
            macKey: 'Cmd-f',
            run: () => {
                openSearchPanel();
                return true;
            },
        } as any,
        {
            key: 'Ctrl-h',
            macKey: 'Cmd-h',
            run: () => {
                openSearchPanel();
                return true;
            },
        } as any,
        {
            key: 'Ctrl-s',
            macKey: 'Cmd-s',
            run: () => {
                if (saveIsNeeded()) {
                    handleSave();
                }
                return true;
            },
        } as any,
    ]);

    // Scroll tracking: the explorer persists the offset
    let scrollTrackView: EditorView | null = null;
    let scrollReportTimer: ReturnType<typeof setTimeout> | null = null;
    function handleScrollTopEvent() {
        if (!scrollTrackView) return;
        if (scrollReportTimer) clearTimeout(scrollReportTimer);
        scrollReportTimer = setTimeout(() => {
            scrollReportTimer = null;
            if (scrollTrackView) onScrollTop?.(scrollTrackView.scrollDOM.scrollTop);
        }, 200);
    }

    /** The flags come off the view rather than off `hasChanges`: a save empties neither branch, and a
     *  reopened file arrives with its persisted deltas already on the stack. */
    function syncHistory() {
        if (!view) {
            canUndo = false;
            canRedo = false;
            return;
        }
        const depths = historyDepths(view.state);
        canUndo = depths.canUndo;
        canRedo = depths.canRedo;
    }

    /** The view is read at click time: a reload hands the buttons a new one. */
    function runHistory(direction: 'undo' | 'redo') {
        if (!view) return;
        (direction === 'undo' ? undo : redo)(view);
    }

    const editorHistory = $derived<EditorHistory>({
        canUndo,
        canRedo,
        undo: () => runHistory('undo'),
        redo: () => runHistory('redo'),
    });

    $effect(() => {
        onHistoryChange(editorHistory);
    });

    /**
     * A throttled persistence write: the wait, and the write it runs. Each holds the file and buffer the edit
     * belonged to, because the diff editor hands one instance from file to file — a write that read `filePath`
     * when it ran would store this buffer under the arriving file.
     */
    interface ArmedWrite { timer: ReturnType<typeof setTimeout> | null; write: (() => void) | null }
    const armedDraft: ArmedWrite = { timer: null, write: null };
    const armedHistory: ArmedWrite = { timer: null, write: null };

    function armWrite(armed: ArmedWrite, delayMs: number, write: () => void) {
        if (armed.timer) clearTimeout(armed.timer);
        armed.write = write;
        armed.timer = setTimeout(() => {
            armed.timer = null;
            armed.write?.();
            armed.write = null;
        }, delayMs);
    }

    /** Deliver an armed write to the file it was armed for, and discharge the wait. */
    function deliverWrite(armed: ArmedWrite) {
        if (armed.timer) { clearTimeout(armed.timer); armed.timer = null; }
        armed.write?.();
        armed.write = null;
    }

    function destroyView() {
        if (scrollTrackView) {
            scrollTrackView.scrollDOM.removeEventListener('scroll', handleScrollTopEvent);
            if (scrollReportTimer) onScrollTop?.(scrollTrackView.scrollDOM.scrollTop);
            scrollTrackView = null;
        }
        if (scrollReportTimer) {
            clearTimeout(scrollReportTimer);
            scrollReportTimer = null;
        }
        // The document is changing hands, and the wait belongs to the file it was armed for.
        deliverWrite(armedDraft);
        deliverWrite(armedHistory);
        colorCard = null;
        view?.destroy();
        view = null;
        syncHistory();
    }

    function closeColorCard() {
        colorCard = null;
    }

    /** The card answers with the whole replacement token; the write is an ordinary edit, so the dirty tab,
     *  the draft and undo all take it. */
    function applyColor(token: string) {
        const target = colorCard;
        colorCard = null;
        if (!view || !target || target.color === token) return;
        view.dispatch({
            changes: { from: target.from, to: target.to, insert: token },
            selection: { anchor: target.from + token.length },
            userEvent: 'input.color',
        });
        view.focus();
    }

    function createEditor() {
        if (!editorEl || editorCreating) return;
        editorCreating = true;
        const langSupport = getLanguageSupport(filePath);
        // With a kept chain the document starts at its base and the replay reaches the buffer; with none it
        // starts as the buffer. Either way the screen holds what `content` holds, which is what a save writes.
        const initialDoc = historyDeltas.length > 0 ? historyBase : content;
        // Hover tooltip on the gutter rows. Read per row build, so an editor that outlives a
        // language switch shows the current one.
        const gutterTitle = () =>
            mode === 'explorer' && onLinesSelected
                ? (taskId ? t('editor.createSubtaskFromLines') : t('editor.createTaskFromLines'))
                : '';
        const gitGutterExt = gitGutter({ title: gutterTitle });
        gitGutterState = gitGutterExt.state;
        // The explorer takes the server's gutter markers; the diff panel computes the gutter against
        // the baseline ref, so initialMarkers stays null.
        gitGutterExt.state.initialMarkers = mode === 'diff' ? null : gutterMarkers;
        gitGutterExt.state.baselineContent = baselineContent;
        const extensions = [
            // The setup is written out so searchKeymap stays out of it.
            stickyScroll(),
            keepViewportParsed(),
            closeHoverOnScroll(),
            // A declared syntax profile builds no parse tree, so a style block inside one is found by
            // reading its tags; a grammar reports its own colors.
            ...colorPicker({
                mode: resolveFile(filePath).spec ? 'style-block' : 'grammar',
                onPick: (target) => { colorCard = target; },
                onClose: closeColorCard,
            }),
            sectionHeadersField,
            gitGutterExt.extension,
            highlightActiveLineGutter(),
            highlightSpecialChars(),
            history(),
            foldGutter({
                markerDOM: (open) => {
                    const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
                    svg.setAttribute('width', '12');
                    svg.setAttribute('height', '12');
                    svg.setAttribute('viewBox', '0 0 16 16');
                    svg.setAttribute('fill', 'none');
                    const transform = open ? 'translateY(2px)' : 'translateY(2px) rotate(-90deg)';
                    svg.style.cssText =
                        'cursor:pointer;opacity:0.8;transition:transform var(--dur-base) ease;transform:' + transform;
                    svg.style.transformOrigin = 'center';
                    const path = document.createElementNS('http://www.w3.org/2000/svg', 'path');
                    path.setAttribute('d', 'M4 6l4 4 4-4');
                    path.setAttribute('stroke', 'currentColor');
                    path.setAttribute('stroke-width', '1.5');
                    path.setAttribute('stroke-linecap', 'round');
                    path.setAttribute('stroke-linejoin', 'round');
                    svg.appendChild(path);
                    return svg as unknown as HTMLElement;
                },
            }),
            drawSelection(),
            dropCursor(),
            EditorState.allowMultipleSelections.of(true),
            indentOnInput(),
            syntaxHighlighting(defaultHighlightStyle, { fallback: true }),
            bracketMatching(),
            closeBrackets(),
            lspCompartment.of(autocompletion()),
            rectangularSelection(),
            crosshairCursor(),
            highlightActiveLine(),
            highlightSelectionMatches({ style: true } as any),
            ...(mode === 'explorer' && onLinesSelected ? lineSelectionExtensions() : []),
            searchKeymapOverride,
            keymap.of([
                indentWithTab,
                ...closeBracketsKeymap,
                ...defaultKeymap,
                ...historyKeymap,
                ...foldKeymap,
                ...completionKeymap,
            ]),
            isLightTheme() ? lightTheme : darkTheme,
            isLightTheme() ? lightSyntax : darkSyntax,
            // Markdown spacing inside LSP tooltips (hover card, completion info,
            // signature help) — the browser's page-sized block margins are too much
            // whitespace in a 12px card.
            lspDocsTheme,
            // The footer already names the server a waiting card should name.
            lspDefinitionActions({ canJump: canJumpTo, onJump: openDefinition, serverLabel: () => lspServerName }),
            EditorView.updateListener.of((update) => {
                if (update.docChanged) {
                    // Content is synced first: hasChanges is computed against it.
                    content = update.state.doc.toString();
                    hasChanges = content !== savedContent;
                    lineCount = update.state.doc.lines;
                    charCount = update.state.doc.length;
                    if (!isExtensionContentSet(update.transactions.map(tr => tr.annotation(Transaction.userEvent)))) {
                        uiInjector.forwardEvent(INJECTION_POINTS.FILE_EDITOR, 'editor.contentChange', { content }, extAnchorEl);
                    }
                    // The throttled writes carry the file this edit happened in and the bytes the buffer
                    // sat on, which are the merge base of everything typed after.
                    const editedPath = filePath;
                    const editedDoc = update.state.doc.toString();
                    const editedBase = savedContent;
                    // Only a user edit is captured; a programmatic change during the restore replays later.
                    if (!(view as any).__restoring) {
                        const deltas: { from: number; to: number; insert: string }[] = [];
                        update.changes.iterChanges((fromA, toA, _fromB, _toB, inserted) => {
                            deltas.push({ from: fromA, to: toA, insert: inserted.toString() });
                        });
                        if (deltas.length > 0) {
                            historyDeltas = [...historyDeltas, ...deltas];
                            const base = historyBase;
                            const pending = historyDeltas;
                            armWrite(armedHistory, 500, () => saveEditorHistory(editedPath, base, pending).catch(() => {}));
                        }
                    }
                    armWrite(armedDraft, 200, () => recordDraft(editedPath, editedDoc, editedBase));
                }
                if (update.selectionSet) {
                    // The cursor position feeds the status bar only: symbol extraction runs on load,
                    // save and external change.
                    const pos = update.state.selection.main.head;
                    const line = update.state.doc.lineAt(pos);
                    cursorLine = line.number;
                    cursorCol = pos - line.from + 1;
                }
                // Read per update, not per document change: undoing a selection moves a branch
                // without changing the text.
                syncHistory();
            }),
            ...conflictHighlight(),
            EditorState.tabSize.of(4),
            indentUnit.of('    '),
            ...(langSupport ? [langSupport] : []),
            wrapCompartment.of(wordWrap ? EditorView.lineWrapping : []),
        ];

        const state = EditorState.create({ doc: initialDoc, extensions });
        view = new EditorView({ state, parent: editorEl });
        editorReady = true;
        // The e2e specs read the view off __view on the DOM node.
        (view.dom as any).__view = view;

        // Each persisted delta is dispatched, so the undo stack is built as well as the text.
        if (historyDeltas.length > 0) {
            (view as any).__restoring = true;
            for (const delta of historyDeltas) {
                view.dispatch({
                    changes: { from: delta.from, to: delta.to, insert: delta.insert },
                    userEvent: 'internal.restore',
                });
            }
            (view as any).__restoring = false;
            content = view.state.doc.toString();
            hasChanges = content !== savedContent;
        }

        if (view.dom) {
            view.dom.addEventListener('focus', () => {
                onFocused(true);
            }, true);
            view.dom.addEventListener('blur', () => {
                onFocused(false);
            }, true);
        }

        scrollTrackView = view;
        view.scrollDOM.addEventListener('scroll', handleScrollTopEvent, { passive: true });

        setTimeout(extractSymbols, 500);
        if (targetLine >= 1) {
            requestAnimationFrame(() => jumpToLine(targetLine));
        }
    }

    async function loadFile() {
        // The load records its own path, so an overlapping load cannot mark this instance loaded.
        const requestPath = filePath;
        resetSymbolRetry();
        // Close the current document on the LSP server BEFORE dropping the
        // client: the sandboxed server outlives this client, and a document
        // it keeps holding with stale content makes the next didOpen for the
        // same URI get ignored (gopls re-opens nothing), so documentSymbol
        // would keep answering from the old text.
        if (lspClient && fileUri) {
            try {
                lspClient.notification('textDocument/didClose', { textDocument: { uri: fileUri } });
            } catch {
                /* connection may already be gone */
            }
        }
        if (!filePath) {
            lspClient?.disconnect();
            lspClient = null;
            lspReady = false;
            loadedPath = '';
            content = '';
            baselineContent = '';
            gutterMarkers = null;
            destroyView();
            return;
        }
        loadedPath = '';
        error = '';
        fileTooLarge = false;
        fileNotFound = false;
        fileBinary = false;
        imageFailed = false;
        fileBytes = undefined;
        binaryPreviewOpen = false;
        cancelSaveRetry();

        lspClient?.disconnect();
        lspTransport?.release();
        lspTransport = null;
        lspClient = null;
        lspReady = false;
        lspError = '';
        lspWorkspace = '';
        lspReconnects = 0;
        destroyView();
        editorReady = false;
        editorCreating = false;
        content = '';
        baselineContent = '';
        gutterMarkers = null;
        hasChanges = false;
        lineCount = 0;
        charCount = 0;
        cursorLine = 1;
        cursorCol = 1;
        historyBase = '';
        historyDeltas = [];
        if (view) dispatchLineSel(view, null);

        // The wire carries the repository-relative name; `filePath` stays this editor's identity, which
        // is what the draft, the undo chain and the tabs are keyed by.
        const relPath = treeRelative;
        try {
            const data = await readFsFile({ path: relPath, project: projectId, task: taskId });
            const fileContent = data.content || '';

            if (mode === 'diff') {
                displayPath = displayPathProp || baseName(filePath) || filePath;
                content = fileContent;
                baselineContent = '';
                savedContent = fileContent;
                hasChanges = content !== savedContent;
                lineCount = content ? content.split('\n').length : 0;
                charCount = content.length;

                // The gutter's baseline comes from the diff panel's baseRef; on failure (a new file) it
                // stays empty, so every line reads as added.
                const refToUse = baseRef || 'HEAD';
                try {
                    const head = await readFsFile({ path: relPath, project: projectId, task: taskId, ref: refToUse });
                    baselineContent = head.content || '';
                } catch {
                    baselineContent = '';
                }
            } else {
                gutterMarkers = parseGutterMarkers(data.gutter_markers);

                // The draft is the buffer this browser left, merged up to the file's bytes before it
                // paints. An undo chain rides along only when it reaches that same text.
                const draft = await getEditorDraft(filePath);
                const adopted = adoptDraft(draft, fileContent);
                content = adopted.content;
                baselineContent = fileContent;
                savedContent = fileContent;
                hasChanges = content !== savedContent;
                lineCount = content ? content.split('\n').length : 0;
                charCount = content.length;
                if (filePath === requestPath) {
                    // The merged text replaces the record it was merged from, so the same file change is
                    // not merged twice.
                    recordDraft(filePath, content, fileContent);
                    if (adopted.conflicted) reportConflict(filePath);
                }

                // storage.ts evicts a stored chain older than 72h.
                const savedHistory = await loadEditorHistory(filePath);
                const kept = savedHistory
                    && Array.isArray(savedHistory.deltas)
                    && replayDeltas(savedHistory.base, savedHistory.deltas) === content
                    ? savedHistory : null;
                if (kept) {
                    historyBase = kept.base;
                    historyDeltas = kept.deltas;
                } else {
                    // No chain, an expired one, or one recorded against different bytes.
                    historyBase = fileContent;
                    historyDeltas = [];
                }
            }
        } catch (e) {
            // The refusals that are answers rather than faults: the file is bigger than an editor shows,
            // it is gone, or its bytes are not text. Anything else is said with the server's own sentence.
            if (e instanceof FsReadRefused && e.status === 413) fileTooLarge = true;
            else if (e instanceof FsReadRefused && e.status === 404) fileNotFound = true;
            else if (e instanceof FsReadRefused && e.status === 415) { fileBinary = true; void measureRefusedBytes(); }
            else error = errorText(e, t('editor.readFailed'));
        } finally {
            loadedPath = requestPath;
        }

        // The editor is created after the DOM updated: loading=false renders the editor div.
        if (!error && !noBuffer) {
            await new Promise(resolve => requestAnimationFrame(resolve));
            if (editorEl && !view) {
                createEditor();
                // Jump to target line after editor is created (e.g., from search result click)
                if (targetLine >= 1) {
                    requestAnimationFrame(() => jumpToLine(targetLine));
                }
            }
        }
    }

    /**
     * Whether a definition target lives inside the tree this editor is open on.
     * A definition outside it (a module cache, another checkout) is not
     * something the explorers can open.
     */
    function canJumpTo(target: DefinitionTarget): boolean {
        return !!treeHostRoot && isInsideWorkspace(target.path, treeHostRoot);
    }

    /**
     * The path the explorer that owns this editor opens a file by — the same
     * path space as this editor's own file. A sandboxed project addresses its
     * files by the container mount (`/home/sandbox/<name>/…`) while the language
     * server answers with host paths, so a definition's path has to be
     * re-rooted or the explorer is handed a file it cannot see.
     */
    function explorerPathFor(target: DefinitionTarget): string {
        const relative = relativeToRoot(target.path, treeHostRoot);
        if (!relative) return target.path;
        // An editor path this helper does not recognize (a diff editor's worktree
        // path, say) is already in its explorer's space.
        const ownRelative = treeRelative;
        if (!ownRelative || ownRelative === filePath || !filePath.endsWith(ownRelative)) return target.path;
        return filePath.slice(0, filePath.length - ownRelative.length) + relative;
    }

    /**
     * The single jump path — the hover card's button and Ctrl/Cmd+Click both
     * land here, with the location the request already resolved (no second
     * round trip, and no second, subtly different reading of the response).
     *
     * Same file → move the caret. Another file → hand it to the explorer that
     * owns this editor: `taskId` marks a task-scoped jump (task explorer,
     * including a jump out of the diff editor) as opposed to a project one, so
     * a diff never opens the project's HEAD copy of a file.
     */
    function openDefinition(target: DefinitionTarget): void {
        if (!view) return;
        // lspFilePath is the host path the language server was given for this
        // buffer, so it is the only comparison that survives sandbox mounts.
        if (target.path === lspFilePath) {
            jumpToLine(target.line);
            view.focus();
            return;
        }
        if (!canJumpTo(target)) {
            dialogStore.showToast(taskId ? t('lsp.definitionOutsideTask') : t('lsp.definitionOutsideProject'), 'error');
            return;
        }
        window.dispatchEvent(new CustomEvent('open-file', {
            detail: { path: explorerPathFor(target), line: target.line, taskId },
        }));
    }

    /**
     * saveIsNeeded says whether this editor has something to write. `fileNotFound` refuses, though the
     * keydown handler below asks for that case.
     */
    function saveIsNeeded(): boolean {
        return hasChanges && !noBuffer;
    }

    /**
     * Tell the explorer no save for this file is running, so its Save button comes
     * back now. Never sent while a save is still running.
     */
    function announceSaveSettled(ok: boolean) {
        if (!filePath) return;
        window.dispatchEvent(new CustomEvent(EDITOR_SAVE_SETTLED, { detail: { path: filePath, ok } }));
    }

    /**
     * The wait between attempts at a save that got no answer. A save is not an `offline-queue` action: a body
     * replayed from IndexedDB would overwrite newer content, so the editor holding the buffer holds the wait.
     * `docs/reconnection.md`.
     */
    let saveRetryAttempt = 0;
    let saveRetryTimer: ReturnType<typeof setTimeout> | null = null;

    function clearSaveRetryTimer() {
        if (!saveRetryTimer) return;
        clearTimeout(saveRetryTimer);
        saveRetryTimer = null;
    }

    /** Nothing left to write: it landed, the buffer matches disk again, or this editor is going away. */
    function cancelSaveRetry() {
        clearSaveRetryTimer();
        saveRetryAttempt = 0;
    }

    /** Arm the next attempt. A refusal does not qualify — the server answered that one, and would answer again. */
    function armSaveRetry(e: unknown) {
        clearSaveRetryTimer();
        if (!isTransientError(e)) {
            saveRetryAttempt = 0;
            return;
        }
        const delay = saveRetryDelayMs(saveRetryAttempt++);
        saveRetryTimer = setTimeout(() => {
            saveRetryTimer = null;
            void handleSave();
        }, delay);
    }

    // An armed wait does not sit out its delay once the socket is back. The timer covers a blip that
    // never dropped the socket.
    $effect(() => {
        if (!connectionStore.connected || !saveRetryTimer) return;
        clearSaveRetryTimer();
        void handleSave();
    });

    /** True while this buffer's confirmation is on screen, so a second request cannot stack another. */
    let conflictConfirmOpen = false;

    /**
     * Writing markers is something a person can want, since the file may hold the side they would rather
     * not lose, but it is never what "Save" means by default — so it is asked for first.
     */
    async function confirmConflictSave(): Promise<boolean> {
        if (conflictConfirmOpen) return false;
        conflictConfirmOpen = true;
        try {
            return await dialogStore.showConfirm({
                title: t('editor.conflictSaveTitle'),
                message: t('editor.conflictSaveMessage', { count: conflicts }),
                confirmText: t('editor.conflictSaveConfirm'),
                cancelText: t('editor.conflictKeep'),
                variant: 'destructive',
            });
        } finally {
            conflictConfirmOpen = false;
        }
    }

    async function handleSave() {
        if (!filePath) return;
        if (conflicts > 0 && !(await confirmConflictSave())) {
            // Nothing was written; the explorer's Save button is waiting for that answer.
            announceSaveSettled(false);
            return;
        }
        if (!saveController.begin(saveIsNeeded())) {
            // Refused with nothing running: there is no save to wait for.
            if (!saveController.busy) announceSaveSettled(false);
            return;
        }
        // This attempt sends the current buffer, so the armed wait is dropped.
        clearSaveRetryTimer();
        saving = true;
        let ok = false;
        try {
            await writeFsFile({
                project: projectId,
                task: taskId,
                path: filePath,
                content,
                fallback: t('editor.saveFailed'),
            });
            savedContent = content;
            hasChanges = false;
            ok = true;
            cancelSaveRetry();
            // File changed on disk — re-extract outline symbols and
            // sticky-scroll headers (line numbers may have shifted).
            extractSymbols();
            if (mode === 'explorer') {
                // Update git gutter — disk now matches editor.
                // The current merged markers (server + delta) represent the diff vs HEAD
                // for the saved content. Use them as the new server markers.
                if (view && gitGutterState) {
                    gitGutterState.baselineContent = content;
                    // Convert the current merged map back to a plain Map for server markers
                    const newMarkers = new Map<number, string[]>();
                    for (const [ln, types] of gitGutterState.map) {
                        newMarkers.set(ln, types as string[]);
                    }
                    gitGutterState.initialMarkers = newMarkers;
                    gutterMarkers = newMarkers;
                    baselineContent = content;
                }
                // The bytes are on disk; clearing the draft must not hold the button.
                clearEditorDraft(filePath).catch(() => {});
            }
        } catch (e) {
            // A failed save never writes `error`: that pane replaces the editor. A blip is retried and said
            // nowhere; a refusal is toasted once, because waiting will not fix it.
            armSaveRetry(e);
            if (!isTransientError(e)) {
                dialogStore.showToast(errorText(e, t('editor.saveFailed')), 'error');
            }
        } finally {
            saving = false;
            announceSaveSettled(ok);
        }
        // A save asked for during that write runs now if anything is still unsaved, unless a retry is
        // already armed to carry it.
        if (saveController.settle(saveIsNeeded()) && !saveRetryTimer) await handleSave();
    }

    function jumpToNextConflict() {
        if (!view) return;
        const here = view.state.doc.lineAt(view.state.selection.main.head).number;
        const next = nextConflictLine(view.state.doc.toString(), here);
        if (next) jumpToLine(next);
    }

    /** Position the cursor on a line and scroll it into view. */
    function jumpToLine(line: number) {
        if (!view || line < 1) return;
        const editorView = view;
        const totalLines = editorView.state.doc.lines;
        const lineNum = Math.min(line, totalLines);
        const lineObj = editorView.state.doc.line(lineNum);
        editorView.dispatch({ selection: { anchor: lineObj.from, head: lineObj.from } });
        editorView.focus();
        // The line sits about 30% from the top, so the context above stays visible.
        requestAnimationFrame(() => {
            const scroller = editorEl?.querySelector('.cm-scroller');
            if (!scroller) return;
            const coords = editorView.coordsAtPos(lineObj.from);
            if (!coords) return;
            const targetScroll = coords.top + scroller.scrollTop - scroller.clientHeight * 0.3;
            scroller.scrollTop = Math.max(0, Math.min(targetScroll, scroller.scrollHeight - scroller.clientHeight));
        });
    }

    // A jump from the symbol outline.
    function handleJumpToLine(e: Event) {
        const line = (e as CustomEvent).detail.line;
        jumpToLine(line);
        uiInjector.forwardEvent(INJECTION_POINTS.FILE_EDITOR, 'editor.jumpToLine', { line }, extAnchorEl);
    }

    // Save requests come from the tab bar (window-level, unscoped — only this editor, if it is the
    // active one) or from a UI extension mounted in this instance. The extension's `detail.scope`
    // carries the owning `.file-editor` root, so an extension can save only the file it is attached to.
    function handleSaveRequest(e: Event) {
        const scope = (e as CustomEvent).detail?.scope as HTMLElement | undefined;
        if (scope) {
            if (scope === rootEl) handleSave();
            return;
        }
        if (active) {
            handleSave();
        }
    }

    function handleWrapToggle(enabled: boolean) {
        wordWrap = enabled;
        if (view) {
            view.dispatch({
                effects: wrapCompartment.reconfigure(enabled ? EditorView.lineWrapping : []),
            });
        }
        saveAppSetting('editor-word-wrap', enabled).catch(() => {});
    }

    // Gutter line selection: a selection in explorer mode becomes a Create Task prefilled with the lines.
    interface GutterLineSel { start: number; end: number; }
    const lineSelEffect = StateEffect.define<GutterLineSel | null>();
    const lineSelField = StateField.define<GutterLineSel | null>({
        create: () => null,
        update(value, tr) {
            for (const e of tr.effects) {
                if (e.is(lineSelEffect)) value = e.value;
            }
            return value;
        },
    });
    // The hover preview: while the pointer rests on a gutter line inside a multi-line editor text
    // selection, that range is previewed in the gutter.
    const hoverSelEffect = StateEffect.define<GutterLineSel | null>();
    const hoverSelField = StateField.define<GutterLineSel | null>({
        create: () => null,
        update(value, tr) {
            for (const e of tr.effects) {
                if (e.is(hoverSelEffect)) value = e.value;
            }
            return value;
        },
    });
    class LineSelGutterMarker extends GutterMarker {
        readonly elementClass: string;
        constructor(elementClass: string) {
            super();
            this.elementClass = elementClass;
        }
        eq(other: GutterMarker): boolean {
            return other instanceof LineSelGutterMarker && other.elementClass === this.elementClass;
        }
    }

    const lineSelGutterMarker = new LineSelGutterMarker('cm-lineSelGutter');
    const lineSelInnerGutterMarker = new LineSelGutterMarker('cm-lineSelGutterInner');

    function highlightedLineRange(view: EditorView): { start: number; end: number } | null {
        const sel = view.state.selection.main;
        const start = view.state.doc.lineAt(Math.min(sel.from, sel.to)).number;
        const end = view.state.doc.lineAt(Math.max(sel.from, sel.to)).number;
        return end > start ? { start, end } : null;
    }

    function dispatchLineSel(target: EditorView, sel: GutterLineSel | null) {
        target.dispatch({ effects: lineSelEffect.of(sel) });
    }

    /** Document line under a mouse event over the gutter. */
    function gutterLineAt(target: EditorView, event: MouseEvent): number | null {
        const el = event.target instanceof Element ? event.target : null;
        const marker = el?.closest?.('[data-line]');
        if (marker instanceof HTMLElement && marker.dataset.line) {
            const n = parseInt(marker.dataset.line, 10);
            if (!isNaN(n) && n >= 1 && n <= target.state.doc.lines) return n;
        }
        // The fallback for gutter padding and empty area: map the event's Y into the content column,
        // so line wrapping and the scroll offset are handled.
        const content = target.contentDOM.getBoundingClientRect();
        if (content.width <= 0) return null;
        const pos = target.posAtCoords({ x: content.left + 1, y: event.clientY }, false);
        if (pos == null) return null;
        return target.state.doc.lineAt(pos).number;
    }

    function emitLineSelection(target: EditorView, range: { start: number; end: number }) {
        const doc = target.state.doc;
        const lines: string[] = [];
        for (let ln = range.start; ln <= range.end; ln++) lines.push(doc.line(ln).text);
        onLinesSelected?.({
            relativePath: treeRelative,
            startLine: range.start,
            lines,
        });
    }

    /** lineSelectionExtensions builds the line-selection extensions (field, highlights, mouse
     * handlers), active only in explorer mode with an onLinesSelected callback. */
    function lineSelectionExtensions(): Extension[] {
        const lineSelDecorations = ViewPlugin.fromClass(
            class {
                decorations: DecorationSet;
                constructor(view: EditorView) {
                    this.decorations = lineSelDecorationSet(view.state);
                }
                update(u: ViewUpdate) {
                    const changed = u.docChanged
                        || u.state.field(lineSelField, false) !== u.startState.field(lineSelField, false);
                    if (changed) this.decorations = lineSelDecorationSet(u.state);
                }
            },
            { decorations: v => v.decorations },
        );
        return [
            lineSelField,
            hoverSelField,
            gutterLineClass.compute([lineSelField, hoverSelField], (state) => {
                // The hover preview outranks the confirmed selection.
                const sel = state.field(hoverSelField, false) ?? state.field(lineSelField, false);
                if (!sel) return RangeSet.empty;
                const doc = state.doc;
                const start = Math.max(1, Math.min(sel.start, doc.lines));
                const end = Math.max(start, Math.min(sel.end, doc.lines));
                // gutterLineClass collects markers only at each line's start position.
                const ranges: Range<GutterMarker>[] = [];
                for (let ln = start; ln <= end; ln++) {
                    ranges.push(lineSelGutterMarker.range(doc.line(ln).from));
                    if (ln > start && ln < end) ranges.push(lineSelInnerGutterMarker.range(doc.line(ln).from));
                }
                return RangeSet.of(ranges);
            }),
            lineSelDecorations,
            // The listeners sit on view.dom: EditorView.domEventHandlers attaches to contentDOM only,
            // and a gutter mousedown never bubbles through it.
            ViewPlugin.fromClass(
                class {
                    v: EditorView;
                    constructor(view: EditorView) {
                        this.v = view;
                        view.dom.addEventListener('mousedown', this.onMousedown);
                        view.dom.addEventListener('keydown', this.onKeydown);
                        view.dom.addEventListener('mouseover', this.onMouseOver);
                        view.dom.addEventListener('mouseout', this.onMouseOut);
                    }
                    destroy() {
                        this.v.dom.removeEventListener('mousedown', this.onMousedown);
                        this.v.dom.removeEventListener('keydown', this.onKeydown);
                        this.v.dom.removeEventListener('mouseover', this.onMouseOver);
                        this.v.dom.removeEventListener('mouseout', this.onMouseOut);
                    }
                    /** The preview snapshots the text selection at hover time, so a selection, document
                     * or viewport change under a stationary cursor invalidates it. */
                    update(u: ViewUpdate) {
                        if (
                            (u.docChanged || u.selectionSet || u.viewportChanged) &&
                            this.v.state.field(hoverSelField, false)
                        ) {
                            this.v.dispatch({ effects: hoverSelEffect.of(null) });
                        }
                    }
                    /** A gutter line inside the editor's multi-line text selection previews the whole
                     * range, which is the range a click would select. Anything else clears the preview. */
                    onMouseOver = (event: MouseEvent) => {
                        const el = event.target instanceof Element ? event.target : null;
                        if (!el?.closest('.cm-gitGutter')) return;
                        const line = gutterLineAt(this.v, event);
                        const range = line == null ? null : resolveGutterClickRange(line, highlightedLineRange(this.v));
                        this.dispatchHover(range && range.end > range.start ? range : null);
                    };
                    onMouseOut = (event: MouseEvent) => {
                        const el = event.target instanceof Element ? event.target : null;
                        if (!el?.closest('.cm-gitGutter')) return;
                        const to = event.relatedTarget instanceof Element ? event.relatedTarget : null;
                        if (to?.closest('.cm-gitGutter')) return; // still inside the gutter
                        this.dispatchHover(null);
                    };
                    dispatchHover = (range: GutterLineSel | null) => {
                        const cur = this.v.state.field(hoverSelField, false);
                        if (cur === range || (cur && range && cur.start === range.start && cur.end === range.end)) return;
                        this.v.dispatch({ effects: hoverSelEffect.of(range) });
                    };
                    onMousedown = (event: MouseEvent) => {
                        if (event.button !== 0) return;
                        const el = event.target instanceof Element ? event.target : null;
                        if (el?.closest('.cm-gitGutter')) {
                            const line = gutterLineAt(this.v, event);
                            if (line == null) return;
                            // A click inside the editor's multi-line text selection selects the whole
                            // highlighted range; anything else selects the clicked line.
                            const range = resolveGutterClickRange(line, highlightedLineRange(this.v));
                            dispatchLineSel(this.v, range);
                            emitLineSelection(this.v, range);
                            event.preventDefault();
                            this.v.focus();
                            return;
                        }
                        // A click in the editor text clears an active selection.
                        if (this.v.state.field(lineSelField, false)) dispatchLineSel(this.v, null);
                    };
                    onKeydown = (event: KeyboardEvent) => {
                        if (event.key === 'Escape' && this.v.state.field(lineSelField, false)) {
                            dispatchLineSel(this.v, null);
                            event.preventDefault();
                        }
                    };
                },
            ),
        ];
    }

    function lineSelDecorationSet(state: EditorState): DecorationSet {
        const sel = state.field(lineSelField, false);
        if (!sel) return Decoration.none;
        const doc = state.doc;
        const start = Math.max(1, Math.min(sel.start, doc.lines));
        const end = Math.max(start, Math.min(sel.end, doc.lines));
        const marks: Range<Decoration>[] = [];
        for (let ln = start; ln <= end; ln++) {
            const line = doc.line(ln);
            marks.push(Decoration.line({ class: 'cm-lineSel' }).range(line.from));
        }
        return Decoration.set(marks);
    }

    // Diff-mode chrome: the header's back button, the unsaved-changes confirm, and the keyboard.
    function handleClose() {
        onClose(true);
    }

    function requestClose() {
        if (hasChanges) {
            showConfirm = true;
        } else {
            handleClose();
        }
    }

    function confirmClose(discard: boolean) {
        showConfirm = false;
        if (discard) handleClose();
    }

    function handleKeyDown(e: KeyboardEvent) {
        if ((e.ctrlKey || e.metaKey) && e.key === 's') {
            e.preventDefault();
            if (saveIsNeeded() || fileNotFound) handleSave();
            return;
        }
        if (e.key === 'Escape') {
            e.stopPropagation();
            if (showConfirm) {
                showConfirm = false;
                return;
            }
            if (mobileFullscreen && onToggleFullscreen && !closeOnEscape) {
                onToggleFullscreen();
                return;
            }
            requestClose();
            return;
        }
    }

    // The scroller is read again each frame rather than captured here: the offset can arrive after the
    // view was built, and the view is not reactive. Leaving the pane ends the lookup. The saved offset is
    // spent once per reopen, on the pane's first showing that can hold it — a hidden pane cannot, and a
    // tab that returns to the old position on every click cannot be read.
    let savedOffsetSpent = false;
    function restoreReopenedOffset() {
        const top = initialScrollTop;
        if (savedOffsetSpent || !restoresSavedOffset({ top, targetLine, mode, active })) return;
        savedOffsetSpent = true;
        let gone = false;
        restoreScrollTop(() => (gone ? null : view?.scrollDOM ?? null), top);
        return () => { gone = true; };
    }

    // The jump from the diff view to a line, taken when the editor is ready.
    $effect(() => {
        const line = targetLine;
        // Explorer tabs reveal per request: `reveal` counts them, so clicking the same search result
        // again scrolls again — a line number cannot say it was asked for twice. The diff editor has no
        // request channel and keeps revealing whenever its line changes.
        const request = reveal;
        if (line >= 1 && (request === undefined || request > 0) && view && !loading && !noBuffer && !error && filePath) {
            requestAnimationFrame(() => jumpToLine(line));
        }
    });

    // Re-create editor when file or project changes
    $effect(() => {
        const _projId = projectId; // track project changes too
        if (filePath) {
            loadFile();
        }
    });

    // The caret the listing asked for. The effect waits on `editorReady` rather than on `view`, which is
    // not reactive and arrives with it. One ask is spent once, so a tab becoming active again is not a
    // second ask.
    let focusSpent = 0;
    $effect(() => {
        if (!focusRequest || focusRequest === focusSpent || !editorReady || !active || !view) return;
        focusSpent = focusRequest;
        view.focus();
    });

    // The editor is created once the content is loaded: the effect tracks baselineContent, so it waits
    // for loadFile() to complete.
    $effect(() => {
        const _ = baselineContent; // force dependency on load completion
        if (!loading && !noBuffer && !view && editorEl && !editorCreating) {
            requestAnimationFrame(() => {
                if (editorEl && !view && !editorCreating) {
                    createEditor();
                }
            });
        }
    });

    // LSP file path. In explorer mode the sandbox container path (/home/sandbox/<name>/...) is
    // normalized to the host project path: the LSP sandbox mounts projects at /mnt/<name>, not
    // /home/sandbox/<name>, so without this gopls receives URIs that do not match its workspace root and
    // reports "No packages found".
    let lspFilePath = $derived.by(() => {
        if (mode === 'diff') {
            if (treeHostRoot && displayPath) return `${treeHostRoot}/${displayPath}`;
            if (projectPath && displayPath) return `${projectPath}/${displayPath}`;
            return filePath;
        }
        if (!filePath || !projectPath) return filePath;
        const sandboxPrefix = `${sandboxMountFromPath(projectPath)}/`;
        if (filePath.startsWith(sandboxPrefix)) {
            return projectPath + '/' + filePath.slice(sandboxPrefix.length);
        }
        return filePath.startsWith('/') ? filePath : (projectPath + '/' + filePath);
    });

    /**
     * The LSP features this editor uses, listed instead of taking
     * `languageServerExtensions()`. Two reasons:
     *
     *   • that bundle installs its own hover tooltip, and two hover sources on one editor race to open,
     *     resize and close the same tooltip box under the pointer — the card would shift out from under
     *     the click. `lspDefinitionActions()` is the only hover.
     *   • its `jumpToDefinitionKeymap` binds F12, which belongs to the browser's devtools; go-to-definition
     *     here is Ctrl/Cmd+Click.
     */
    const lspExtensions = [
        serverCompletion(),
        signatureHelp(),
        serverDiagnostics(),
        keymap.of([...formatKeymap, ...renameKeymap, ...findReferencesKeymap]),
    ];

    /** The callbacks every LSP channel this editor opens answers to. `onReady` is a thunk because the
     *  resolver belongs to the connect call; `channelEpoch` says which connect asked for this channel, so a
     *  refusal that arrives after the editor moved on is ignored. */
    const lspChannelOptions = (workspace: string, filePath: string, onReady: () => void, channelEpoch: number): LSPTransportOptions => ({
        workspace,
        filePath,
        onDisconnected: () => {
            lspReady = false;
            lspWorkspace = ''; // clear workspace on disconnect
        },
        onServerGone: () => {
            if (channelEpoch === lspChannelEpoch) lspServerGone = true;
        },
        onServerInfo: (name, version) => {
            lspServerName = name;
            if (version) {
                try {
                    const parsed = JSON.parse(version);
                    lspServerVersion = parsed.Main?.Version || parsed.Version || version;
                } catch {
                    lspServerVersion = version;
                }
            } else {
                lspServerVersion = '';
            }
        },
        onReady: () => {
            lspReady = true;
            onReady();
        },
    });

    // One config serves both clients an editor builds: the initial connect and the reconnect.
    const lspClientConfigFor = (workspaceRoot: string) =>
        lspClientConfig({
            extensions: lspExtensions,
            rootUri: `file://${workspaceRoot}`,
            // Read when asked: the client outlives the file it connected for.
            getFile: () => filePath,
            onMessage: (msg) => {
                lspMessages = [...lspMessages.slice(-19), msg]; // keep last 20
            },
        });

    /** settleReady waits for the backend's `$/lspReady`, 5s at most. On timeout the editor proceeds anyway:
     *  the server answered `initialize`, so only the notification is missing. */
    async function settleReady(readyPromise: Promise<void>): Promise<void> {
        await Promise.race([readyPromise, new Promise<void>(resolve => setTimeout(resolve, 5000))]);
        if (!lspReady) lspReady = true;
    }

    // The effect re-runs when an extension is loaded, which is when a language server can appear.
    $effect(() => {
        const _extCount = extensionManager.state.extensions.length;
        // Captured so the async work below uses this run's values.
        const wsRoot = treeHostRoot;
        // Asked here, outside the async work, so the effect re-runs when extensions load.
        const availableForFile = isLSPAvailable(filePath);

        if (!editorReady || !view || !projectId || !wsRoot) return;
        // A workspace switch needs a new client, even for the same file path.
        if (lspClient && lspWorkspace === wsRoot) return;
        if (lspConnecting) return;

        async function initLSP() {
            lspAvailable = availableForFile;
            if (!lspAvailable) return; // fall back to built-in autocompletion

            lspConnecting = true;
            lspReady = false;
            const channelEpoch = ++lspChannelEpoch;
            fileUri = `file://${lspFilePath}`;
            try {
                const ready = Promise.withResolvers<void>();

                // The shared connection manager hands out the transport: all editors in one workspace
                // share one WebSocket.
                const virtTransport = await requestLSPChannel(lspChannelOptions(wsRoot!, lspFilePath, () => ready.resolve(), channelEpoch));
                lspTransport = virtTransport;

                lspClient = new LSPClient(lspClientConfigFor(wsRoot!));

                await lspClient.connect(virtTransport).initializing;

                await settleReady(ready.promise);
                lspServerGone = false;
                lspWorkspace = wsRoot!; // track which workspace we're connected to
                // The sandboxed LSP server outlives this client. A previous client may have left this
                // URI open with other content (its didClose was lost when its transport dropped), and
                // gopls ignores a didOpen for a URI it still considers open. Closing it first makes the
                // plugin's didOpen re-open the document with the current buffer.
                try {
                    lspClient.notification('textDocument/didClose', { textDocument: { uri: fileUri } });
                } catch {
                    /* server may not have the document */
                }
                // Display name only; the protocol id is passed explicitly below. A manifest that
                // declares no label for the file type falls back to its suffix, upper-cased. A file with
                // no suffix has nothing to show, which is the honest answer — the reason this uses
                // fileSuffix rather than splitting on '.': a dotfile's last segment is its name.
                lspLanguage = resolveFile(filePath).label || fileSuffix(filePath).toUpperCase();
                // Some LSP servers, typescript-language-server among them, leave serverInfo out of the
                // initialize response, so the language name answers instead.
                if (!lspServerName) {
                    lspServerName = lspLanguage;
                }

                if (view && lspClient) {
                    view.dispatch({
                        effects: lspCompartment.reconfigure(lspClient.plugin(fileUri, resolveFile(filePath).languageId)),
                    });
                }
                // LSP became available, so the outline and the sticky-scroll headers are extracted now
                // rather than at the next selection change or edit.
                extractSymbols();
            } catch (e) {
                // A JSON-RPC refusal is a plain object, which `String` prints as `[object Object]`.
                lspError = failureSentence(e);
                console.warn('[lsp] connection failed:', e);
            } finally {
                lspConnecting = false;
            }
        }

        initLSP();
    });

    // Reconnection, taken when the editor is visible and its client is disconnected, or when the backend
    // said this channel has no language server. `lspServerGone` is the trigger no client can raise itself.
    $effect(() => {
        const client = lspClient;
        const wsRoot = treeHostRoot;
        const editorView = view;
        const refused = lspServerGone;

        if (!client || !editorView || !wsRoot || !lspAvailable) return;
        if (lspConnecting) return;
        if (!refused && (lspReady || client.connected)) return;
        if (refused && lspReconnects >= maxLSPReconnects) {
            // The footer's sentence names an action the person can take: `loadFile` restarts the count.
            lspServerGone = false;
            lspError = t('lsp.serverKeptStopping');
            console.warn(`[lsp] stopped recovering the language server for ${filePath}: ` +
                `${maxLSPReconnects} servers went away without answering`);
            return;
        }
        if (refused) lspReconnects++;

        async function reconnectLSP() {
            lspConnecting = true;
            lspReady = false;
            lspServerGone = false;
            lspError = '';
            const channelEpoch = ++lspChannelEpoch;
            try {
                const ready = Promise.withResolvers<void>();

                // The old transport goes back to the manager and a new one is asked for.
                lspTransport?.release();
                lspTransport = null;
                client?.disconnect();

                const virtTransport = await requestLSPChannel(lspChannelOptions(wsRoot!, lspFilePath, () => ready.resolve(), channelEpoch));
                lspTransport = virtTransport;

                const newClient = new LSPClient(lspClientConfigFor(wsRoot!));
                lspClient = newClient;

                await newClient.connect(virtTransport).initializing;

                await settleReady(ready.promise);
                lspWorkspace = wsRoot!;

                // Same stale-document guard as the initial connect.
                try {
                    newClient.notification('textDocument/didClose', { textDocument: { uri: fileUri } });
                } catch {
                    /* server may not have the document */
                }

                if (editorView && newClient) {
                    editorView.dispatch({
                        effects: lspCompartment.reconfigure(newClient.plugin(fileUri, resolveFile(filePath).languageId)),
                    });
                }
            } catch (e) {
                lspError = failureSentence(e);
                console.warn('[lsp] reconnection failed:', e);
            } finally {
                lspConnecting = false;
            }
        }

        reconnectLSP();
    });

    // window listeners: jump-to-line, editor-save-request and the unload flush, removed on unmount.
    $effect(() => {
        window.addEventListener('jump-to-line', handleJumpToLine);
        window.addEventListener('editor-save-request', handleSaveRequest);
        // A reload never destroys this component, so only the unload path can hand the buffer to storage.
        window.addEventListener('beforeunload', flushArmedWrites);
        return () => {
            window.removeEventListener('jump-to-line', handleJumpToLine);
            window.removeEventListener('editor-save-request', handleSaveRequest);
            window.removeEventListener('beforeunload', flushArmedWrites);
        };
    });

    function flushArmedWrites() {
        deliverWrite(armedDraft);
        deliverWrite(armedHistory);
    }

    $effect(() => () => {
        clearUnrelatedEventTimer();
        cancelSaveRetry();
        clearSymbolRetry();
        if (searchApp) {
            unmount(searchApp);
            searchApp = null;
        }
        searchFocusFind = null;
        lspClient?.disconnect();
        lspTransport?.release();
        lspTransport = null;
        lspClient = null;
        destroyView();
    });
</script>

<!-- svelte-ignore a11y_no_noninteractive_element_interactions — role="application" makes this an interactive landmark for the diff-mode keyboard handler -->
<div class={["file-editor", (!!filePath) && 'has-file', (mode === 'diff' ? true : active) && 'active', (mode === 'diff') && 'diff', (mode === 'explorer' && !!onLinesSelected) && 'line-sel']} bind:this={rootEl} role="application" tabindex="-1" onkeydown={mode === 'diff' ? handleKeyDown : undefined}>
    {#if mode === 'diff'}
        <div class="editor-header">
            <div class="header-left">
                <button class={["btn-back", (hasChanges) && 'unsaved']} onclick={requestClose} aria-label={t('editor.closeEditorAria')} title={t('editor.closeEditorAria')}>
                    <svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                        <circle class="unsaved-circle" cx="8" cy="8" r="6" fill="currentColor"/>
                        <path class="close-x" d="M4 4l8 8M12 4l-8 8" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
                    </svg>
                </button>
                <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                    <path d="M3 2h6l4 4v8a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V3a1 1 0 0 1 1-1z" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"/>
                    <path d="M9 2v4h4" stroke="currentColor" stroke-width="1.2" stroke-linejoin="round"/>
                </svg>
                <!-- svelte-ignore a11y_click_events_have_key_events — mobile-only tap target; desktop uses the native title tooltip -->
                <!-- svelte-ignore a11y_no_static_element_interactions -->
                <span class="file-path" bind:this={filePathSpanEl} title={filePath} aria-describedby={pathTooltip.position ? 'file-editor-path-tooltip' : undefined} onclick={pathTooltip.handleTap}>{displayPath}</span>
            </div>
            <div class="editor-actions">
                <EditorHistoryButtons history={editorHistory} isMobile={isMobile} />
                {#if onToggleFullscreen}
                    <button type="button" class="editor-icon-btn editor-fullscreen-toggle" onclick={onToggleFullscreen} title={fullscreenTitle}>
                        {#if mobileFullscreen}
                            <Icon src={fsExitIcon} width={14} height={14} />
                        {:else}
                            <Icon src={fsEnterIcon} width={14} height={14} />
                        {/if}
                    </button>
                {/if}
                <button
                    class="btn-save"
                    onclick={handleSave}
                    disabled={!hasChanges || saving || fileTooLarge}
                    title={t('editor.saveTitle')}
                    aria-describedby={fileTooLarge ? 'file-editor-too-large' : undefined}
                >
                {#if saving}
                    <Spinner size={14} decorative />
                    {t('editor.saving')}
                {:else}
                    {t('app.save')}
                {/if}
                </button>
            </div>
        </div>
    {/if}
    {#if filePath}
        <div class="editor-content">
            {#if loading}
                <div class="editor-placeholder">{t('editor.loadingFile')}</div>
            {:else if error}
                <div class="editor-error">{error}</div>
            {:else if fileNotFound}
                <div class="editor-placeholder">
                    <p style="margin:0 0 8px">{t('editor.fileNotFound')}</p>
                    <p style="margin:0;font-size:var(--text-xs);color:var(--color-text-tertiary)">{filePath}</p>
                </div>
            {:else if fileTooLarge}
                <div id="file-editor-too-large" class="editor-placeholder">{t('editor.fileTooLarge')}</div>
            {:else if fileBinary}
                {#if imageSrc}
                    <div class="editor-image">
                        <img class="editor-image-img" src={imageSrc} alt={displayPath || filePath} loading="lazy"
                            onerror={() => { imageFailed = true; }} />
                    </div>
                {:else}
                    <div class="editor-placeholder">
                        <p style="margin:0 0 8px">
                            {imageFailed
                                ? t('editor.imageFailed')
                                : fileBytes !== undefined
                                    ? t('editor.binaryWithSize', { size: formatBytes(fileBytes) })
                                    : t('editor.binaryFile')}
                        </p>
                        {#if binaryPreviewable}
                            <button type="button" class="chip-btn editor-preview-binary" onclick={() => { binaryPreviewOpen = true; }}>
                                {t('editor.previewBinary')}
                            </button>
                        {/if}
                        <p style="margin:8px 0 0;font-size:var(--text-xs);color:var(--color-text-tertiary)">{filePath}</p>
                    </div>
                {/if}
            {:else}
                {#if conflicts > 0}
                    <!-- The markers in the buffer are the record; this only says how many there are and
                         how to reach the next one. -->
                    <div class="conflict-banner" role="alert">
                        <span class="conflict-summary">{t('editor.conflictCount', { count: conflicts })}</span>
                        <span class="conflict-hint">{t('editor.conflictHint')}</span>
                        <button type="button" class="conflict-next" onclick={jumpToNextConflict}>
                            {t('editor.conflictNext')}
                        </button>
                    </div>
                {/if}
                <div class="editor-wrapper" bind:this={editorEl} {@attach restoreReopenedOffset}></div>
                <div class="ext-anchor" bind:this={extAnchorEl} {@attach mountEditorFrame()}></div>
                <div class="search-container" bind:this={searchContainerEl}></div>
                {#if colorCard && (mode === 'diff' || active)}
                    <!-- One card per token: clicking another value re-creates it, so the field always holds
                         the token the pointer chose rather than the last one typed into it. -->
                    {#key `${colorCard.from}:${colorCard.to}:${colorCard.color}`}
                        <ColorPicker target={colorCard} onApply={applyColor} onClose={closeColorCard} />
                    {/key}
                {/if}
            {/if}
        </div>

        <!-- The footer with the line and character count -->
        {#if !loading && !error && !noBuffer}
            <EditorFooter
                {cursorLine}
                {cursorCol}
                {lineCount}
                {charCount}
                onFind={openSearchPanel}
                onWrapToggle={handleWrapToggle}
                lspReady={lspReady}
                lspConnecting={lspConnecting}
                {lspError}
                {lspLanguage}
                {lspServerName}
                {lspServerVersion}
                lspMessage={lspMessageLog}
                lspWorkspace={treeHostRoot}
                lspFile={lspFilePath}
            />
        {/if}
    {/if}

    {#if mode === 'diff' && showConfirm}
        <div class="confirm-overlay" role="alertdialog" aria-modal="true" aria-labelledby="confirm-title" aria-describedby="confirm-desc">
            <div class="confirm-dialog" onclick={(e) => e.stopPropagation()} role="presentation">
                <h3 id="confirm-title">{t('editor.unsavedTitle')}</h3>
                <p id="confirm-desc">{t('editor.unsavedMessage')}</p>
                <div class="confirm-actions">
                    <button class="btn-confirm-cancel" onclick={() => confirmClose(false)}>{t('editor.keepEditing')}</button>
                    <button class="btn-confirm-discard" onclick={() => confirmClose(true)}>{t('editor.discardAndClose')}</button>
                </div>
            </div>
        </div>
    {/if}

{#if pathTooltip.position}
    <PathTooltip
        id="file-editor-path-tooltip"
        text={fullDisplayPath}
        position={pathTooltip.position}
        copied={pathTooltip.copied}
        bind:tooltipEl={filePathTipEl}
        onCopy={pathTooltip.copy}
    />
{/if}

{#if binaryPreviewOpen}
    <BinaryPreviewModal
        project={projectId}
        task={taskId || ''}
        path={treeRelative || filePath}
        displayPath={displayPath || filePath}
        baseRef={mode === 'diff' ? (baseRef || '') : ''}
        onClose={() => { binaryPreviewOpen = false; }}
    />
{/if}

</div>

<style>
    /* Where the byte viewer's way in sits in the notice; the chip it wears is `.chip-btn` in
       `styles/shared.css`. */
    .editor-preview-binary {
        margin: 0 0 4px;
    }

    /* The palette's own red, so an installed `css` extension that retints the app moves this with it. */
    .conflict-banner {
        display: flex;
        flex-wrap: wrap;
        align-items: baseline;
        gap: 4px 12px;
        padding: 6px 8px;
        flex-shrink: 0;
        border-bottom: 1px solid var(--color-status-red);
        background: var(--color-status-red-bg);
        font-size: var(--text-xs);
    }
    .conflict-summary {
        color: var(--color-status-red);
        font-weight: 600;
    }
    .conflict-hint {
        color: var(--color-text-tertiary);
    }
    .conflict-next {
        margin-left: auto;
        padding: 2px 8px;
        border: 1px solid var(--color-border);
        border-radius: var(--radius-sm);
        background: var(--color-bg-input);
        color: var(--color-text-primary);
        font-size: var(--text-xs);
        cursor: pointer;
    }
    .conflict-next:hover {
        border-color: var(--color-status-red);
    }

    .file-editor {
        display: none;
        flex-direction: column;
        height: 100%;
        overflow: hidden;
    }
    .file-editor.active {
        display: flex;
    }

    .line-sel :global(.cm-gutter.cm-gitGutter) {
        cursor: pointer;
    }

    /* Hover: the line number is replaced by a yellow chat bubble
       ("create a task from selected lines"). The number is the last span of the
       gutter cell's [data-line] row (git-gutter.ts). */
    .line-sel :global(.cm-gutter.cm-gitGutter .cm-gutterElement) {
        position: relative;
    }
    .line-sel :global(.cm-gutter.cm-gitGutter .cm-gutterElement:hover [data-line] > span:last-child) {
        visibility: hidden;
    }
    /* Inner lines of a multi-line selection: the number is replaced by the
       centered vertical connector (styled per-theme in codemirror-theme.ts;
       it yields to the hover bubble via its own :hover rule). */
    .line-sel :global(.cm-gutter.cm-gitGutter .cm-gutterElement.cm-lineSelGutterInner [data-line] > span:last-child) {
        visibility: hidden;
    }
    .line-sel :global(.cm-gutter.cm-gitGutter .cm-gutterElement:hover::after) {
        content: '';
        position: absolute;
        left: 50%;
        top: 50%;
        width: 14px;
        height: 14px;
        transform: translate(-50%, -50%);
        pointer-events: none;
        background: url("data:image/svg+xml,%3Csvg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 16 16' fill='none' stroke='%23E8A400' stroke-width='1.5' stroke-linecap='round' stroke-linejoin='round'%3E%3Cpath d='M14 10a1.33 1.33 0 0 1-1.33 1.33H4.67l-2.67 2.67V3.33A1.33 1.33 0 0 1 3.33 2h9.34A1.33 1.33 0 0 1 14 3.33z'/%3E%3C/svg%3E") center / contain no-repeat;
    }

    .editor-content {
        flex: 1;
        overflow: hidden;
        display: flex;
        flex-direction: column;
        position: relative;
    }

    .editor-placeholder {
        flex: 1;
        display: flex;
        flex-direction: column;
        align-items: center;
        justify-content: center;
        gap: 8px;
        color: var(--color-text-tertiary);
        font-size: var(--text-sm);
    }
    /* The browser reads the picture from disk, so it scrolls inside the editor rather than being scaled to
       a size the file was never drawn at. */
    .editor-image {
        flex: 1;
        min-height: 0;
        overflow: auto;
        display: flex;
        padding: 16px;
        background: var(--color-surface-2);
    }
    .editor-image-img {
        max-width: 100%;
        height: auto;
        display: block;
        margin: auto;
    }
    .editor-error {
        padding: 16px;
        color: var(--color-status-red);
        font-size: var(--text-sm);
    }

    .editor-wrapper {
        flex: 1;
        overflow: hidden;
    }

    .search-container {
        position: absolute;
        bottom: 0;
        left: 0;
        right: 0;
        z-index: var(--z-dropdown);
        /* Click-through by default: CustomSearchPanel re-enables its own panel, one class deeper and in
           that component's stylesheet. */
        pointer-events: none;
    }

    /* File-editor UI extension anchor. Overlays the editor content area so an
       extension can render a full-bleed view (e.g. a rendered preview) over
       the code editor. Inert by default: pointer-events are only enabled on
       the extension iframe, so the editor stays interactive when the iframe
       is collapsed (height 0). */
    .ext-anchor {
        position: absolute;
        top: 0;
        left: 0;
        right: 0;
        bottom: 0;
        z-index: var(--z-content);
        pointer-events: none;
        overflow: hidden;
    }
    .ext-anchor :global(iframe) {
        pointer-events: auto;
    }

    .file-editor.diff {
        display: flex;
        position: relative;
    }
    .file-editor.diff .editor-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        padding: 6px 8px;
        flex-shrink: 0;
        background: var(--color-surface-2);
        border-bottom: 1px solid var(--color-border);
        gap: 8px;
    }
    .file-editor.diff .header-left {
        display: flex;
        align-items: center;
        gap: 6px;
        min-width: 0;
        flex: 1;
        color: var(--color-text-secondary);
    }
    .file-editor.diff .header-left svg {
        flex-shrink: 0;
        opacity: 0.6;
    }
    .file-editor.diff .file-path {
        font-size: var(--text-xs);
        font-weight: 500;
        font-family: var(--font-mono);
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        flex: 1 1 0;
        min-width: 0;
    }
    .file-editor.diff .btn-back {
        background: none;
        border: none;
        color: var(--color-text-secondary);
        cursor: pointer;
        padding: 6px;
        border-radius: var(--radius-sm);
        display: flex;
        align-items: center;
        justify-content: center;
        flex-shrink: 0;
        position: relative;
    }
    .file-editor.diff .btn-back:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .file-editor.diff .btn-back .unsaved-circle {
        display: none;
    }
    .file-editor.diff .btn-back .close-x {
        display: block;
    }
    .file-editor.diff .btn-back.unsaved .unsaved-circle {
        display: block;
    }
    .file-editor.diff .btn-back.unsaved .close-x {
        display: none;
    }
    .file-editor.diff .btn-back.unsaved {
        color: var(--color-status-yellow);
    }
    .file-editor.diff .btn-back.unsaved:hover .unsaved-circle {
        display: none;
    }
    .file-editor.diff .btn-back.unsaved:hover .close-x {
        display: block;
    }
    .file-editor.diff .btn-back.unsaved:hover {
        color: var(--color-text-primary);
    }
    .file-editor.diff .editor-actions {
        display: flex;
        align-items: center;
        gap: 4px;
        flex-shrink: 0;
    }
    .file-editor.diff .editor-icon-btn {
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
    .file-editor.diff .editor-icon-btn:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .file-editor.diff .editor-fullscreen-toggle {
        display: flex;
    }
    .file-editor.diff .btn-save {
        padding: 4px 12px;
        background: var(--color-accent-dark);
        color: var(--color-btn-text);
        border: none;
        border-radius: var(--radius-sm);
        font-size: var(--text-xs);
        font-weight: 500;
        display: flex;
        align-items: center;
        gap: 5px;
        font-family: inherit;
        flex-shrink: 0;
    }
    .file-editor.diff .btn-save:hover:not(:disabled) {
        opacity: 1;
        background: var(--color-accent-hover);
    }
    .file-editor.diff .btn-save:disabled {
        background: var(--color-surface-3);
        color: var(--color-text-secondary);
    }
    .file-editor.diff .confirm-overlay {
        position: absolute;
        inset: 0;
        background: rgb(from var(--color-backdrop) r g b / 0.3);
        display: flex;
        align-items: center;
        justify-content: center;
        z-index: var(--z-sticky);
        border-radius: var(--radius-md);
    }
    .file-editor.diff .confirm-dialog {
        background: var(--color-surface-1);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-lg);
        padding: 20px;
        width: 320px;
        max-width: 90%;
        box-shadow: var(--shadow-modal);
    }
    .file-editor.diff .confirm-dialog h3 {
        margin: 0 0 6px;
        font-size: var(--text-md);
    }
    .file-editor.diff .confirm-dialog p {
        margin: 0 0 16px;
        font-size: var(--text-sm);
        color: var(--color-text-secondary);
    }
    .file-editor.diff .confirm-actions {
        display: flex;
        gap: 8px;
        justify-content: flex-end;
    }
    .file-editor.diff .btn-confirm-cancel {
        padding: 5px 14px;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
        border: none;
        border-radius: var(--radius-sm);
        font-size: var(--text-xs);
        cursor: pointer;
        font-family: inherit;
    }
    .file-editor.diff .btn-confirm-cancel:hover {
        opacity: 1;
        background: var(--color-surface-4);
    }
    .file-editor.diff .btn-confirm-discard {
        padding: 5px 14px;
        background: var(--color-status-red-dark);
        color: var(--color-btn-text);
        border: none;
        border-radius: var(--radius-sm);
        font-size: var(--text-xs);
        cursor: pointer;
        font-family: inherit;
    }
    .file-editor.diff .btn-confirm-discard:hover {
        opacity: 0.9;
    }
</style>
