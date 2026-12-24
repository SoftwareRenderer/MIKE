<script lang="ts">
    import { Z } from '$lib/constants/z-layers';
    import { MODEL_BADGE_COLORS, AGENT_BADGE_COLOR } from '$lib/constants/badge-colors';
    import type { Task } from '$lib/types';
    import { AGENT_URL_PREFIX } from '$lib/types';
    import { subtaskOutlineGroups, type SubtaskGroup, type SubtaskRow } from '$lib/utils/subtask-outline';
    import { useIsMobile } from '$lib/composables/use-is-mobile.svelte';
    import { MultiSelect } from '$lib/composables/use-multi-select.svelte';
    import { appStore, uiStore, dialogStore, updateTaskInBoard, removeTaskFromBoard } from '$lib/stores';
    import { resolveWorker, getModelName, getProviderDisplayName, displayModelName, effectiveModel } from '$lib/utils/providers';
    import { streamingTaskStore } from '$lib/stores/streaming-tasks.svelte';
    import { diffStatsStore } from '$lib/stores/diff-stats.svelte';
    import Card from './Card.svelte';
    import { moveTask, stopTask, resumeTask, deleteTask, commitAndDone, getQueuedTaskIds, getQueuedDeleteTaskIds, onQueueChanged } from '$lib/api';
    import { ancestorsOf, descendantIdsOf, mergeQueuedUpdate, hasInFlightDescendant, taskIsInFlight } from '$lib/utils/task-utils';
    import { applyOptimisticLifecycle } from '$lib/services/pause-resume.svelte';
    import { commitTargetFor } from '$lib/utils/commit-target';
    import { useMemoryAlert } from '$lib/composables/use-memory-alert.svelte';
    import { memoryAlertSentences, projectMemoryLimitMB } from '$lib/utils/memory-stats';
    import { effectiveMultiSelectClick, matchesClickBinding, isBrowserLinkClick } from '$lib/utils/keyboard';
    import { truncate } from '$lib/utils/format';
    import commitPushIcon from '$lib/assets/icons/commit-push.svg?raw';
    import Icon from './Icon.svelte';
    import Spinner from './Spinner.svelte';
    import { fade, slide } from 'svelte/transition';
    import { onMount, onDestroy } from 'svelte';
    import { uiInjector, INJECTION_POINTS } from '$lib/services/ui-injector.svelte';
    import { t, type MessageKey } from '$lib/i18n';
    import discardIcon from '$lib/assets/icons/discard.svg?raw';

    // The injection point re-renders when an extension changes.
    $effect(() => {
        const _v = uiInjector.getPointVersion(INJECTION_POINTS.TASK_CARD);
        uiInjector.refreshSlot(INJECTION_POINTS.TASK_CARD, { component: 'Card', taskId: task.id, projectId });
    });

    let { task, columnId, projectId, childrenMap, expandedTasks, onToggleExpanded, onCreateChildTask, columnColor, inline = true, onSelect, parentSelected = false, showSubtaskBorder = false, onRefreshBoard, multiSelect, outline }: { task: Task; columnId: string; projectId?: string; childrenMap?: Map<string, Task[]>; expandedTasks?: Set<string>; onToggleExpanded?: (taskId: string) => void; onCreateChildTask?: (parentId: string) => void; columnColor?: string; inline?: boolean; onSelect?: (task: Task) => void; parentSelected?: boolean; showSubtaskBorder?: boolean; onRefreshBoard?: () => void; multiSelect?: MultiSelect | null; /** Set when this card is a row of another card's outline; a row lists no outline of its own, and carries the model its parent runs on. */
    outline?: { parentModel: { url: string; model: string } } } = $props();

    // Whether this task has queued offline actions, which draw the diagonal fade.
    let taskHasQueuedActions = $state(false);
    let taskIsQueuedDelete = $state(false);

    // The spinner also stops on this timeout, in case the backend broadcast is lost. The backend allows
    // 30s; the card waits 15s longer.
    const TITLE_GEN_TIMEOUT_MS = 45_000;
    let titleGenTimer: ReturnType<typeof setTimeout> | null = null;
    $effect(() => {
        if (task.title_generating) {
            if (titleGenTimer) clearTimeout(titleGenTimer);
            titleGenTimer = setTimeout(() => {
            // Title generation took too long: the flag is cleared locally so the spinner stops even if
            // the backend broadcast was lost.
                task.title_generating = false;
                updateTaskInBoard(appStore, task.id, task);
            }, TITLE_GEN_TIMEOUT_MS);
        } else {
            if (titleGenTimer) {
                clearTimeout(titleGenTimer);
                titleGenTimer = null;
            }
        }
        return () => {
            if (titleGenTimer) {
                clearTimeout(titleGenTimer);
                titleGenTimer = null;
            }
        };
    });
    function checkQueuedActions() {
        taskHasQueuedActions = getQueuedTaskIds().has(task.id);
        taskIsQueuedDelete = getQueuedDeleteTaskIds().has(task.id);
    }
    let unsubscribeQueue: (() => void) | null = null;
    onMount(() => {
        // Deferred so the IndexedDB queue is loaded before the check.
        queueMicrotask(checkQueuedActions);
        unsubscribeQueue = onQueueChanged(checkQueuedActions);
    });
    onDestroy(() => {
        unsubscribeQueue?.();
    });

    let children = $derived(childrenMap?.get(task.id) ?? []);
    let hasChildren = $derived(children.length > 0);

    let isOutlineRow = $derived(!!outline);

    /** An outline row plus the model its own parent runs on, which is what the row's badge compares to. */
    type OutlineRow = SubtaskRow & { parentModel: { url: string; model: string } };

    /** The groups this card lists as rows, with the band colour and each row's parent model. */
    let outlineGroups = $derived.by(() => {
        // A row's descendants are already in the list its card drew.
        if (outline) return [];
        const groups: SubtaskGroup[] = subtaskOutlineGroups(
            task.id, childrenMap ?? new Map(), expandedTasks ?? new Set(), appStore.config?.sort_oldest_first === true);
        const cfg = appStore.config;
        // A row's parent is its last owner, so every row has to be in reach to resolve that model.
        const byId = new Map<string, Task>([[task.id, task]]);
        for (const g of groups) {
            byId.set(g.root.id, g.root);
            for (const r of g.rows) byId.set(r.task.id, r.task);
        }
        return groups.map(g => ({
            root: g.root,
            color: statusColorOf(g.root.status),
            rows: g.rows.map((r): OutlineRow => ({
                ...r,
                parentModel: effectiveModel(byId.get(r.owners[r.owners.length - 1] ?? task.id), cfg),
            })),
        }));
    });

    /** toggleWithDescendants flips a task's multi-select state and every descendant with it. */
    function toggleWithDescendants(taskId: string) {
        if (!multiSelect) return;
        const descendantIds = descendantIdsOf(taskId, childrenMap ?? new Map());
        const willSelect = !multiSelect.isSelected(taskId);
        multiSelect.toggle(taskId);
        // Descendants are added or removed to match.
        for (const id of descendantIds) {
            if (willSelect) {
                multiSelect.add(id);
            } else {
                multiSelect.remove(id);
            }
        }
    }

    // The progress bar counts every descendant, whatever column it sits in.
    let subtaskProgress = $derived.by(() => {
        if (!hasChildren) return null;
        const countDescendants = (taskId: string): { total: number; done: number } => {
            const directChildren = childrenMap?.get(taskId) ?? [];
            let total = directChildren.length;
            let done = directChildren.filter(c => c.status === 'done').length;
            for (const child of directChildren) {
                const nested = countDescendants(child.id);
                total += nested.total;
                done += nested.done;
            }
            return { total, done };
        };
        const descendants = countDescendants(task.id);
        return { done: descendants.done, total: descendants.total, pct: descendants.total > 0 ? descendants.done / descendants.total : 0 };
    });

    // A completed subtask row hides its edit and move buttons.
    let isDoneSubtask = $derived(inline && task.parent_task_id && task.status === 'done');

    /** The column colour for a status. */
    function statusColorOf(status: string): string {
        return status === 'backlog' ? 'var(--color-column-backlog)'
            : status === 'in_progress' ? 'var(--color-column-in-progress)'
            : status === 'review' ? 'var(--color-column-review)'
            : status === 'done' ? 'var(--color-column-done)'
            : 'var(--color-text-tertiary)';
    }

    let statusColor = $derived(statusColorOf(task.status));

    // The Board owns expand/collapse, which keeps it stable across re-renders.
    let expanded = $derived(expandedTasks?.has(task.id) ?? false);

    let thirdAction = $derived.by(() => {
        if (isPausable) return 'pause';
        if (isResumable) return 'resume';
        if (isIdle) return 'idle';
        if (columnId === 'done' && !(multiSelect?.isSelected(task.id) ?? false)) return 'delete';
        if (isDoneSubtask && !(multiSelect?.isSelected(task.id) ?? false)) return 'delete';
        if (inline && task.parent_task_id) return null; // no move button for inline subtasks
        if (task.status === 'in_progress') return null; // no move button for in_progress tasks
        return 'move';
    });

    // Any card can take a subtask, so the only condition is whether the host offers it.
    let canCreateSubtask = $derived(!!onCreateChildTask);

    const isMobileCtx = useIsMobile();

    let isMobileSubtask = $derived(isMobileCtx.isMobile && inline && !!task.parent_task_id);

    /** The Idle word is the widest element in the row, so a narrow viewport leaves the slot empty. */
    let showsIdle = $derived(thirdAction === 'idle' && !isMobileCtx.isMobile);

    /** Whether the last action slot holds anything the width calc has to count. */
    let thirdSlot = $derived(!!thirdAction && (thirdAction !== 'idle' || showsIdle));

    /** The script counts rendered elements; every width that count buys lives in the style block. */
    let actionCount = $derived(
        isMobileSubtask
            ? 1 // ⋯ menu
            : (canCreateSubtask ? 1 : 0) // create subtask
              + (!isDoneSubtask ? 1 : 0) // edit
              + (thirdSlot ? 1 : 0) // pause/resume/idle/delete/move
    );

    const statuses = ['backlog', 'in_progress', 'review', 'done'] as const;
    /**
     * The status word is the column heading the board prints above this card, so it
     * resolves through the *same* `board.column.*` keys (Board/Column) instead of a
     * second table of the same four words: the card's `aria-label` and the heading
     * cannot drift, and a pack that translates the heading translates this with it.
     * Values are keys, typed as `MessageKey`, so a typo is a build error.
     */
    const statusLabelKey: Record<string, MessageKey> = {
        backlog: 'board.column.backlog',
        in_progress: 'board.column.inProgress',
        review: 'board.column.review',
        done: 'board.column.done',
    };

    /** The status word, in the active language. An unrecognised status reads "Done". */
    function statusWord(status: string): string {
        return t(statusLabelKey[status] ?? 'board.column.done');
    }

    let mouseDownPos = $state<{ x: number; y: number } | null>(null);

    // Long-press detection for mobile multi-select
    let longPressTimer: ReturnType<typeof setTimeout> | null = null;
    let longPressTriggered = $state(false);
    const LONG_PRESS_DURATION = 400; // ms

    /**
     * How far a finger may travel before the press is a scroll rather than a tap. A touch keeps firing on the
     * element it landed on whatever is scrolling, so travel is the only evidence this card gets.
     */
    const TOUCH_SCROLL_SLOP = 10; // px
    let touchOrigin: { x: number; y: number } | null = null;
    let touchScrolled = false;

    function touchPoint(e: TouchEvent): { x: number; y: number } | null {
        const touch = e.touches[0] ?? e.changedTouches[0];
        return touch ? { x: touch.clientX, y: touch.clientY } : null;
    }

    function dropLongPress() {
        if (longPressTimer) {
            clearTimeout(longPressTimer);
            longPressTimer = null;
        }
    }

    function handleMouseDown(e: MouseEvent) {
        mouseDownPos = { x: e.clientX, y: e.clientY };
    }

    function handleDragStart(e: DragEvent) {
        e.stopPropagation();
        if (!e.dataTransfer) return;
        // If this task is part of an active multi-selection, drag all selected tasks
        if (multiSelect?.hasSelection && multiSelect.isSelected(task.id)) {
            e.dataTransfer.setData('text/plain', multiSelect.toArray().join(','));
        } else {
            e.dataTransfer.setData('text/plain', task.id);
        }
        e.dataTransfer.effectAllowed = 'move';
    }

    function handleCardClick(e: MouseEvent) {
        if (mouseDownPos) {
            const dx = e.clientX - mouseDownPos.x;
            const dy = e.clientY - mouseDownPos.y;
            if (Math.sqrt(dx * dx + dy * dy) > 5) {
                mouseDownPos = null;
                if (inline && task.parent_task_id) e.stopPropagation();
                return;
            }
        }
        mouseDownPos = null;
        // A click that came from a child control (progress bar, action icons) is not a card click.
        const target = e.target as HTMLElement;
        const inner = target.closest('button, input, a, select, .card-edit-panel');
        // The card's own overlay link is the card, not inner UI: a click on it opens the task.
        if (inner && inner !== cardLinkEl) return;
        if (longPressTriggered) {
            longPressTriggered = false;
            return;
        }
        // Skip if multi-select mode is active on mobile (tap toggled selection)
        if (isMobileCtx.isMobile && multiSelect && multiSelect.hasSelection) {
            return;
        }
        // Modifier+Click (Settings → Preferences) multi-selects, with descendants.
        // Only the bound modifier is claimed, so the others still open a new tab.
        if (multiSelect && matchesClickBinding(multiSelectClick, e)) {
            e.preventDefault();
            e.stopPropagation();
            toggleWithDescendants(task.id);
            return;
        }
        if (inline && task.parent_task_id) e.stopPropagation();
        if (onSelect) { onSelect(task); } else { appStore.selectedTask = task; uiStore.showCardDetail = true; }
    }

    /**
     * Deep link to this task, in the param order `updateUrl` writes (App.svelte), so a
     * tab opened from the card restores what a click would have shown. Empty = no link.
     */
    let cardHref = $derived(
        projectId ? `${location.pathname}?project=${encodeURIComponent(projectId)}&task=${encodeURIComponent(task.id)}` : ''
    );

    /** The card's full-cover link element (styled by .card-open-link). */
    let cardLinkEl: HTMLAnchorElement | null = $state(null);

    /** The configured modifier+Click that multi-selects cards (live, so Settings changes apply). */
    const multiSelectClick = $derived(effectiveMultiSelectClick(appStore.config));

    /**
     * The card's link overlay takes the browser's own link clicks. Ordinary clicks are
     * the app's, so their navigation is cancelled — except a modifier click the
     * multi-select binding does not claim, which must survive to open a new tab.
     */
    function handleCardLinkClick(e: MouseEvent) {
        // The card root must not handle this click a second time.
        e.stopPropagation();
        if (isBrowserLinkClick(e, multiSelectClick)) return;
        e.preventDefault();
        handleCardClick(e);
    }

    // Long-press multi-select for mobile: the first selection needs a long press, later taps toggle.
    function handleTouchStart(e: TouchEvent) {
        // touchmove and touchend do not check the gates below, so every touch leaves an origin behind.
        touchOrigin = touchPoint(e);
        touchScrolled = false;
        longPressTriggered = false;
        if (!multiSelect || !isMobileCtx.isMobile) return;
        const target = e.target as HTMLElement;
        const inner = target.closest('button, input, a, select, .card-edit-panel');
        // The overlay link counts as card body, so long-press still works on it.
        if (inner && inner !== cardLinkEl) return;
        if (!multiSelect.hasSelection) {
            longPressTimer = setTimeout(() => {
                longPressTriggered = true;
                if (navigator.vibrate) navigator.vibrate(30);
                toggleWithDescendants(task.id);
            }, LONG_PRESS_DURATION);
        }
    }

    function handleTouchEnd(e: TouchEvent) {
        dropLongPress();
        // A travelling finger was scrolling, not choosing.
        if (multiSelect && multiSelect.hasSelection && !longPressTriggered && !touchScrolled) {
            e.preventDefault();
            e.stopPropagation();
            toggleWithDescendants(task.id);
        }
    }

    function handleTouchMove(e: TouchEvent) {
        const point = touchPoint(e);
        if (point && touchOrigin
            && Math.hypot(point.x - touchOrigin.x, point.y - touchOrigin.y) > TOUCH_SCROLL_SLOP) {
            touchScrolled = true;
        }
        dropLongPress();
    }

    /** The browser took the gesture; nothing may select or run after it. */
    function handleTouchCancel() {
        touchScrolled = true;
        dropLongPress();
    }

    // The subtask overflow menu of the mobile card (the "..." button).
    let overflowOpen = $state(false);
    let overflowRef: HTMLButtonElement | null = $state(null);
    let overflowMenuEl: HTMLDivElement | null = null;

    // Built by hand and appended to document.body, so nothing here may be parsed as
    // markup: the labels are t() results from the active translation pack. The
    // icons are descriptors for the same reason (see frontend/html-sinks.py).
    const SVG_NS = 'http://www.w3.org/2000/svg';

    type IconShape = { tag: 'path' | 'rect' | 'polygon'; attrs: Record<string, string> };

    const OVERFLOW_ICONS: Record<'subtask' | 'edit' | 'pause' | 'resume' | 'delete', readonly IconShape[]> = {
        subtask: [
            { tag: 'path', attrs: { d: 'M8 3v10M3 8h10', stroke: 'currentColor', 'stroke-width': '1.5', 'stroke-linecap': 'round' } },
        ],
        edit: [
            { tag: 'path', attrs: { d: 'M11.5 2.5l2 2L5 13H3v-2L11.5 2.5z', stroke: 'currentColor', 'stroke-width': '1.3', 'stroke-linejoin': 'round' } },
        ],
        pause: [
            { tag: 'rect', attrs: { x: '2.5', y: '1.5', width: '1.5', height: '7', fill: 'currentColor' } },
            { tag: 'rect', attrs: { x: '6', y: '1.5', width: '1.5', height: '7', fill: 'currentColor' } },
        ],
        resume: [
            { tag: 'polygon', attrs: { points: '3.5,1.5 3.5,8.5 8.5,5', fill: 'currentColor' } },
        ],
        delete: [
            { tag: 'path', attrs: { d: 'M2 4h12M5 4V3a1 1 0 011-1h4a1 1 0 011 1v1M6 7v5M10 7v5', stroke: 'currentColor', 'stroke-width': '1.3', 'stroke-linecap': 'round', 'stroke-linejoin': 'round' } },
            { tag: 'path', attrs: { d: 'M3 4l1 9a1 1 0 001 1h6a1 1 0 001-1l1-9', stroke: 'currentColor', 'stroke-width': '1.3', 'stroke-linecap': 'round', 'stroke-linejoin': 'round' } },
        ],
    };

    function iconSvg(shapes: readonly IconShape[]): SVGSVGElement {
        const svg = document.createElementNS(SVG_NS, 'svg');
        svg.setAttribute('width', '16');
        svg.setAttribute('height', '16');
        svg.setAttribute('viewBox', '0 0 16 16');
        svg.setAttribute('fill', 'none');
        svg.style.flexShrink = '0';
        for (const shape of shapes) {
            const el = document.createElementNS(SVG_NS, shape.tag);
            for (const [name, value] of Object.entries(shape.attrs)) el.setAttribute(name, value);
            svg.appendChild(el);
        }
        return svg;
    }

    function buildOverflowMenu(): HTMLDivElement {
        const menu = document.createElement('div');
        menu.className = 'card-overflow-menu';
        menu.setAttribute('role', 'menu');
        // Inline styles escape Svelte scoping: the element lives on document.body.
        menu.style.cssText = `position:fixed;z-index:${Z.overlay};background:var(--color-surface-3);border:1px solid var(--color-border);border-radius:var(--radius-md);padding:4px;width:140px;box-shadow:var(--shadow-popover);display:flex;flex-direction:column;gap:2px;`;

        const items: Array<{ icon: readonly IconShape[]; label: string; action: (e: MouseEvent) => void; danger?: boolean }> = [];

        if (canCreateSubtask) {
            items.push({ icon: OVERFLOW_ICONS.subtask, label: t('board.card.createSubtask'), action: handleCreateChild });
        }
        if (!isDoneSubtask) {
            items.push({ icon: OVERFLOW_ICONS.edit, label: t('board.card.edit'), action: startEdit });
        }
        if (isPausable) {
            items.push({ icon: OVERFLOW_ICONS.pause, label: t('board.card.pause'), action: handlePause });
        } else if (isResumable) {
            items.push({ icon: OVERFLOW_ICONS.resume, label: t('board.card.resume'), action: handleResume });
        }
        if ((columnId === 'done' || isDoneSubtask) && !(multiSelect?.isSelected(task.id) ?? false)) {
            items.push({ icon: OVERFLOW_ICONS.delete, label: t('board.card.delete'), action: handleDelete, danger: true });
        }

        for (const item of items) {
            const btn = document.createElement('button');
            btn.type = 'button';
            btn.className = 'overflow-item' + (item.danger ? ' overflow-delete' : '');
            btn.setAttribute('role', 'menuitem');
            btn.style.cssText = 'display:flex;align-items:center;gap:10px;width:100%;padding:10px 12px;border:none;border-radius:var(--radius-sm);background:transparent;color:var(--color-text-primary);font-size:var(--text-base);font-family:inherit;font-weight:500;cursor:pointer;text-align:left;touch-action:manipulation;-webkit-tap-highlight-color:transparent;';
            btn.appendChild(iconSvg(item.icon));
            btn.appendChild(document.createTextNode(item.label));
            btn.addEventListener('click', (e: MouseEvent) => { closeOverflow(); item.action(e); });
            menu.appendChild(btn);
        }

        return menu;
    }

    function toggleOverflow(e: MouseEvent) {
        e.stopPropagation();
        if (overflowOpen) {
            closeOverflow();
            return;
        }
        if (overflowRef) {
            const r = overflowRef.getBoundingClientRect();
            const menuWidth = 140;
            let left = r.left - menuWidth - 4;
            const vw = window.visualViewport?.width || window.innerWidth;
            if (left < 8) left = r.right + 4;
            if (left + menuWidth > vw - 8) left = vw - menuWidth - 8;
            overflowMenuEl = buildOverflowMenu();
            overflowMenuEl.style.top = r.top + 'px';
            overflowMenuEl.style.left = left + 'px';
            document.body.appendChild(overflowMenuEl);
        }
        overflowOpen = true;
    }

    function closeOverflow() {
        overflowOpen = false;
        if (overflowMenuEl) {
            overflowMenuEl.remove();
            overflowMenuEl = null;
        }
    }

    // Component-scoped — the press is caught on the document so any click closes the menu, and the gate is
    // the card's own open state rather than an element that comes and goes.
    $effect(() => {
        if (!overflowOpen) return;
        function handleClick(e: MouseEvent) {
            if (overflowRef && overflowRef.contains(e.target as Node)) return;
            if (overflowMenuEl && overflowMenuEl.contains(e.target as Node)) return;
            closeOverflow();
        }
        function handleKey(e: KeyboardEvent) {
            if (e.key === 'Escape') closeOverflow();
        }
        document.addEventListener('mousedown', handleClick);
        document.addEventListener('keydown', handleKey);
        return () => {
            document.removeEventListener('mousedown', handleClick);
            document.removeEventListener('keydown', handleKey);
        };
    });

    let statusBadge = $derived.by(() => {
        const streaming = streamingTaskStore.has(task.id);
        const state = appStore.board?.tasks.find(t => t.id === task.id)?.execution_state ?? task.execution_state;
        const hasConflict = (appStore.board?.tasks.find(t => t.id === task.id)?.has_merge_conflict ?? task.has_merge_conflict) ?? false;
        if (streaming || state === 'running') return { text: t('board.badge.running'), color: 'var(--color-status-blue)' };
        if (state === 'pulling_image') return { text: t('board.badge.pullingImage'), color: 'var(--color-status-blue)' };
        if (hasConflict) return { text: t('board.badge.resolvingConflict'), color: 'var(--color-status-orange)' };
        if (state === 'paused') return { text: t('board.badge.paused'), color: 'var(--color-status-yellow)' };
        if (state === 'idle' && task.status === 'in_progress') return { text: t('board.badge.pending'), color: 'var(--color-status-orange)' };
        if (state === 'failed') return { text: t('board.badge.failed'), color: 'var(--color-status-red)' };
        return null;
    });

    // A board card shows the alert too, so an out-of-memory run is visible before it is opened.
    const memLimitMB = $derived(projectMemoryLimitMB(appStore.projects.find(p => p.id === task.project_id)));
    const memory = useMemoryAlert(() => task, () => memLimitMB);
    let memAlert = $derived(memory.alert);

    // Settings → Preferences → UI: hide the model badge on board cards.
    let hideModelBadge = $derived(appStore.config?.hide_model_badge === true);

    /** getModelColor answers the "auto" behaviour: the model alone with one provider, provider and model
     * with two or more. */
    function getModelColor(modelName: string): string {
        let hash = 0;
        for (let i = 0; i < modelName.length; i++) {
            hash = ((hash << 5) - hash + modelName.charCodeAt(i)) | 0;
        }
        return MODEL_BADGE_COLORS[Math.abs(hash) % MODEL_BADGE_COLORS.length];
    }
    let modelBadge = $derived.by(() => {
        const cfg = appStore.config ?? null;
        const providers = cfg?.providers || [];
        const noBadge = { text: null, provider: null, model: null, color: '', isAgent: false, forked: false };
        if (providers.length === 0) return noBadge;
        // A row's badge shows only where it runs elsewhere than its parent, and names both provider and model.
        // The fork mark means the provider differs.
        if (outline) {
            const mine = effectiveModel(task, cfg);
            if (mine.url === outline.parentModel.url && mine.model === outline.parentModel.model) return noBadge;
            const isAgent = mine.url.startsWith(AGENT_URL_PREFIX);
            const providerName = getProviderDisplayName({ url: mine.url }, providers);
            const displayModel = displayModelName(mine.model);
            return {
                text: isAgent || !displayModel ? providerName : t('board.card.modelWithProvider', { provider: providerName, model: displayModel }),
                provider: isAgent ? null : providerName,
                model: isAgent ? null : displayModel,
                color: isAgent ? AGENT_BADGE_COLOR : getModelColor(mine.model),
                isAgent,
                forked: mine.url !== outline.parentModel.url,
            };
        }
        if (task.llama_server_url?.startsWith(AGENT_URL_PREFIX)) {
            const agentProvider = providers.find(p => p.url === task.llama_server_url);
            const agentText = agentProvider ? getProviderDisplayName(agentProvider, providers) : t('board.card.codingAgent');
            return { text: agentText, provider: null, model: null, color: AGENT_BADGE_COLOR, isAgent: true, forked: false };
        }
        // The task's model if it has one, otherwise the configured Worker model.
        const worker = resolveWorker(cfg);
        const activeModel = task.model_name || (worker.provider && worker.modelName ? worker.modelName : (providers[0]?.models?.length ?? 0) > 0 ? getModelName(providers[0].models[0]) : null);
        if (!activeModel) return noBadge;
        const provider = providers.find(p => p.url === task.llama_server_url);
        // Auto shows the provider name only with two or more providers.
        const showProvider = providers.length > 1;
        const provName = showProvider && provider ? getProviderDisplayName(provider, providers) : null;
        const displayModel = displayModelName(activeModel);
        const text = provName ? t('board.card.modelWithProvider', { provider: provName, model: displayModel }) : displayModel;
        return { text, provider: provName, model: displayModel, color: getModelColor(activeModel), isAgent: false, forked: false };
    });

    let diffStats = $derived(diffStatsStore.get(task.id));
    let hasChanges = $derived(!!diffStats?.hash && ((diffStats.staged_paths?.length || 0) > 0 || !!diffStats.has_committed_changes));

    let isSelected = $derived(appStore.selectedTask?.id === task.id);
    let showSelected = $derived.by(() => {
        if (!isSelected) return false;
        const sel = appStore.selectedTask;
        if (!sel || !sel.parent_task_id) return true;
        // A parent's card loses the highlight while one of its descendants holds the selection.
        const tasks = appStore.board?.tasks ?? [];
        return !ancestorsOf(sel, id => tasks.find(t => t.id === id)).some(a => a.id === task.id);
    });

    function startEdit(e: MouseEvent) {
        e.stopPropagation();
        const cfg = appStore.config;
        const providers = cfg?.providers || [];
        const selProject = appStore.selectedProject;
        appStore.editTaskData = {
            taskId: task.id,
            projectId: projectId!,
            taskTitle: task.title,
            editProviders: providers,
            editModel: task.model_name || '',
            editUrl: task.llama_server_url || '',
            editReasoningEffort: task.reasoning_effort || '',
            editOperatingMode: task.operating_mode ?? 'act',
            editAutoMerge: task.auto_merge ?? true,
            editSubtasksAutoMerge: task.subtasks_auto_merge ?? true,
            taskHasParent: !!task.parent_task_id,
            targetBranch: selProject?.origin_branch || 'main',
            baseRef: task.base_ref || '',
        };
        appStore.showEditTask = true;
    }

    function getNextStatus(): string {
        const currentIdx = statuses.indexOf(task.status as typeof statuses[number]);
        const nextIdx = (currentIdx + 1) % statuses.length;
        return statuses[nextIdx];
    }

    let nextStatus = $derived(getNextStatus());

    // The move control's name and tooltip: entering Done commits first when there is something to commit,
    // and names the hand-off the click performs — merged into the base branch, or published for a review.
    const cardCommitTarget = $derived(commitTargetFor(
        task,
        appStore.board?.tasks ?? [],
        appStore.projects.find(p => p.id === projectId),
    ));
    const cardMoveLabel = $derived(
        nextStatus === 'done' && hasChanges
            ? cardCommitTarget.publish
                ? t('board.card.pushBranchAndDone')
                : t('board.card.mergeIntoAndDone', { branch: cardCommitTarget.branch })
            : t('board.card.moveToAria', { status: statusWord(nextStatus) })
    );

    function handleCardKeydown(e: KeyboardEvent) {
        if ((e.key === 'Enter' || e.key === ' ') && e.target === e.currentTarget) {
            e.preventDefault();
            appStore.selectedTask = task;
            uiStore.showCardDetail = true;
        }
        // Alt+ArrowLeft/ArrowRight moves the task to the previous or next column.
        if (e.altKey && (e.key === 'ArrowLeft' || e.key === 'ArrowRight')) {
            e.preventDefault();
            e.stopPropagation();
            if (!projectId) return;
            const currentIdx = statuses.indexOf(task.status as typeof statuses[number]);
            const targetIdx = e.key === 'ArrowLeft'
                ? (currentIdx - 1 + statuses.length) % statuses.length
                : (currentIdx + 1) % statuses.length;
            const targetStatus = statuses[targetIdx];
            const optimistic = targetStatus === 'in_progress' && liveExecutionState === 'paused'
                ? applyOptimisticLifecycle(projectId, task.id, 'resume', targetStatus)
                : null;
            (async () => {
                try {
                    const updated = await moveTask(projectId, task.id, targetStatus, optimistic?.scope);
                    const current = appStore.board?.tasks.find(t => t.id === task.id) ?? task;
                    Object.assign(task, mergeQueuedUpdate(current, updated));
                    updateTaskInBoard(appStore, task.id, task);
                } catch (err) {
                    optimistic?.rollback();
                    console.error('Failed to move task:', err);
                    dialogStore.showToast(t('board.toast.moveFailed', { error: String(err) }), 'error');
                }
            })();
        }
    }

    // liveExecutionState comes off appStore, so a board refresh broadcast updates it; the task prop is the
    // fallback.
    const STOPPED_STATES = ['paused', 'stopped', 'failed'];
    let liveExecutionState = $derived(
        appStore.board?.tasks.find(t => t.id === task.id)?.execution_state ?? task.execution_state
    );

    // The pause stops the whole branch, so what offers it reads the whole branch.
    let branchIsInFlight = $derived(
        taskIsInFlight(liveExecutionState) || hasInFlightDescendant(task.id, childrenMap ?? new Map()),
    );
    let isPausable = $derived(columnId === 'in_progress' && branchIsInFlight);
    let isResumable = $derived(columnId === 'in_progress' && STOPPED_STATES.includes(liveExecutionState));
    let isIdle = $derived(columnId === 'in_progress' && liveExecutionState === 'idle' && !branchIsInFlight);

    async function handlePause(e: MouseEvent) {
        e.stopPropagation();
        if (!projectId) return;
        const optimistic = applyOptimisticLifecycle(projectId, task.id, 'pause');
        try {
            const updated = await stopTask(projectId, task.id, optimistic.scope);
            const current = appStore.board?.tasks.find(t => t.id === task.id) ?? task;
            Object.assign(task, mergeQueuedUpdate(current, updated));
            updateTaskInBoard(appStore, task.id, task);
        } catch (err) {
            optimistic.rollback();
            console.error('Failed to pause task:', err);
        }
    }

    async function handleResume(e: MouseEvent) {
        e.stopPropagation();
        if (!projectId) return;
        const optimistic = applyOptimisticLifecycle(projectId, task.id, 'resume');
        try {
            const updated = await resumeTask(projectId, task.id, optimistic.scope);
            const current = appStore.board?.tasks.find(t => t.id === task.id) ?? task;
            Object.assign(task, mergeQueuedUpdate(current, updated));
            updateTaskInBoard(appStore, task.id, task);
        } catch (err) {
            optimistic.rollback();
            console.error('Failed to resume task:', err);
        }
    }

    async function cycleStatus(e: MouseEvent) {
        e.stopPropagation();
        if (!projectId) return;
        const currentIdx = statuses.indexOf(task.status as typeof statuses[number]);
        const nextIdx = (currentIdx + 1) % statuses.length;
        const nextStatus = statuses[nextIdx];

        const thisTask = task;
        const thisProjectId = projectId;
        const optimistic = nextStatus === 'in_progress' && liveExecutionState === 'paused'
            ? applyOptimisticLifecycle(thisProjectId, thisTask.id, 'resume', nextStatus)
            : null;
        try {
            let updated: Task;
            if (nextStatus === 'done' && hasChanges) {
                // Open dialog — it will stream the commit message from the backend
                const confirmedMessage = await dialogStore.showCommitDialog({
                    streaming: true,
                    message: '',
                    mergeTarget: cardCommitTarget.branch,
                    publish: cardCommitTarget.publish,
                    cancelText: t('app.cancel'),
                    projectId: thisProjectId,
                    taskId: thisTask.id,
                });
                if (!confirmedMessage) {
                    return; // User cancelled
                }
                updated = await commitAndDone(thisProjectId, thisTask.id, confirmedMessage);
                diffStatsStore.remove(thisTask.id);
            } else {
                updated = await moveTask(thisProjectId, thisTask.id, nextStatus, optimistic?.scope);
            }
            const current = appStore.board?.tasks.find(t => t.id === thisTask.id) ?? thisTask;
            Object.assign(thisTask, mergeQueuedUpdate(current, updated));
            updateTaskInBoard(appStore, thisTask.id, thisTask);
        } catch (err) {
            optimistic?.rollback();
            console.error('Failed to move task:', err);
            dialogStore.showToast(t('board.toast.moveFailed', { error: String(err) }), 'error');
        }
    }

    async function handleDelete(e: MouseEvent) {
        e.stopPropagation();
        if (!projectId) return;
        const confirmed = await dialogStore.showConfirm({
            title: t('board.deleteTask.title'),
            message: t('board.deleteTask.message'),
            confirmText: t('board.confirm.delete'),
            cancelText: t('app.cancel'),
        });
        if (!confirmed) return;
        try {
            await deleteTask(projectId, task.id);
            // Fallback refresh in case WebSocket is disconnected
            onRefreshBoard?.();
        } catch (err) {
            // If task has queued actions (optimistic ID), server may not know about it.
            // Remove from UI anyway and let the queue handle cleanup.
            if (getQueuedTaskIds().has(task.id)) {
                removeTaskFromBoard(appStore, task.id);
                onRefreshBoard?.();
            } else {
                dialogStore.showToast(t('board.toast.deleteFailed', { error: String(err) }), 'error');
            }
        }
    }

    function handleCreateChild(e: MouseEvent) {
        e.stopPropagation();
        if (onCreateChildTask) {
            onCreateChildTask(task.id);
        }
    }

    function toggleExpanded(e: MouseEvent) {
        e.stopPropagation();
        if (onToggleExpanded) {
            onToggleExpanded(task.id);
        }
    }
</script>

<div
    class="card"
    class:selected={showSelected}
    class:multi-selected={multiSelect?.isSelected(task.id) ?? false}
    class:has-children={hasChildren}
    class:is-subtask={inline && !!task.parent_task_id && !isOutlineRow}
    class:is-sidebar-subtask={showSubtaskBorder && !!task.parent_task_id && !isOutlineRow}
    class:is-outline-row={isOutlineRow}
    class:is-done-row={isOutlineRow && task.status === 'done'}
    class:queued={taskHasQueuedActions}
    class:queued-delete={taskIsQueuedDelete}
    data-task-id={task.id}
    draggable={!isMobileCtx.isMobile}
    onmousedown={handleMouseDown}
    ondragstart={handleDragStart}
    onclick={handleCardClick}
    onkeydown={handleCardKeydown}
    ontouchstart={handleTouchStart}
    ontouchend={handleTouchEnd}
    ontouchmove={handleTouchMove}
    ontouchcancel={handleTouchCancel}
    role="button"
    tabindex="0"
    aria-label={t('board.card.openTaskAria', { title: task.title || t('board.untitled'), status: statusWord(task.status) })}
    aria-keyshortcuts="Alt+ArrowLeft, Alt+ArrowRight"
    aria-current={isSelected ? 'page' : undefined}
    style={`--actions: ${actionCount}; --idle: ${showsIdle ? 1 : 0}; --column-color: ${columnColor || ""}; --status-color: ${statusColor}${parentSelected && inline && task.parent_task_id && !isOutlineRow ? `; border-left: 3px solid ${statusColor}` : ""}`}
>
    {#snippet statusBadges()}
        {#if statusBadge}
            <div class="badge" style="background: rgb(from {statusBadge.color} r g b / 0.07); color: {statusBadge.color}">
                {statusBadge.text}
            </div>
        {/if}
        {#if memAlert}
            <!-- The card is a link, so this badge only tells; dismissing happens in the task view. -->
            <div class="badge oom-badge" title={memoryAlertSentences(memAlert.alert).join(' · ')}>
                {t('board.badge.outOfMemory')}
            </div>
        {/if}
    {/snippet}
    {#snippet modelBadges()}
        {#if modelBadge.text && !hideModelBadge}
            {#if modelBadge.isAgent}
                <div class="badge model-badge agent-badge" style="background: rgb(from {modelBadge.color} r g b / 0.07); color: {modelBadge.color}">
                    {#if modelBadge.forked}
                        <span class="badge-fork" role="img" aria-label={t('board.card.forkedFromParent')} title={t('board.card.forkedFromParent')}>
                            <svg width="10" height="10" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" aria-hidden="true"><circle cx="6" cy="6" r="2.5"/><circle cx="10" cy="10" r="2.5"/><line x1="7.8" y1="7.8" x2="8.2" y2="8.2"/><line x1="6" y1="3.5" x2="6" y2="2"/><line x1="10" y1="12.5" x2="10" y2="14"/></svg>
                        </span>
                    {/if}
                    <svg width="12" height="12" viewBox="0 0 16 16" fill="none" style="margin-right: 3px">
                        <rect x="3" y="5" width="10" height="8" rx="1.5" stroke="currentColor" stroke-width="1.5"/>
                        <circle cx="6" cy="9" r="1" fill="currentColor"/>
                        <circle cx="10" cy="9" r="1" fill="currentColor"/>
                    </svg>
                    {modelBadge.text}
                </div>
            {:else}
                <div class="badge model-badge" style="background: rgb(from {modelBadge.color} r g b / 0.07); color: {modelBadge.color}">
                    {#if modelBadge.forked}
                        <span class="badge-fork" role="img" aria-label={t('board.card.forkedFromParent')} title={t('board.card.forkedFromParent')}>
                            <svg width="10" height="10" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" aria-hidden="true"><circle cx="6" cy="6" r="2.5"/><circle cx="10" cy="10" r="2.5"/><line x1="7.8" y1="7.8" x2="8.2" y2="8.2"/><line x1="6" y1="3.5" x2="6" y2="2"/><line x1="10" y1="12.5" x2="10" y2="14"/></svg>
                        </span>
                    {/if}
                    {#if modelBadge.provider}<span class="badge-provider">{modelBadge.provider}</span><span class="badge-sep"> · </span>{/if}<span class="badge-model">{modelBadge.model}</span>
                </div>
            {/if}
        {/if}
    {/snippet}
    {#snippet badges()}
        {@render statusBadges()}
        {@render modelBadges()}
    {/snippet}
    <div class="card-title">
            {#if task.title_generating}
                <Spinner size={12} label={t('board.card.titleGenerating')} />
            {/if}
            <span class="card-title-text">{truncate(task.title, 80)}</span>
            {#if isOutlineRow && (statusBadge || memAlert)}
                <div class="badges-row is-inline">{@render statusBadges()}</div>
            {/if}
            <div class="card-actions">
                {#if isMobileSubtask}
                    <!-- The overflow menu of a mobile subtask -->
                    <button
                        type="button"
                        class="action-icon action-overflow"
                        class:is-open={overflowOpen}
                        onclick={toggleOverflow}
                        bind:this={overflowRef}
                        aria-label={t('board.card.actionsAria')}
                        aria-expanded={overflowOpen}
                    >
                        <svg width="18" height="18" viewBox="0 0 16 16" fill="currentColor"><circle cx="4" cy="8" r="1.5"/><circle cx="8" cy="8" r="1.5"/><circle cx="12" cy="8" r="1.5"/></svg>
                    </button>
                {:else}
                    {#if canCreateSubtask}
                        <button
                            type="button"
                            class="action-icon action-add"
                            onclick={handleCreateChild}
                            aria-label={t('board.card.createSubtask')}
                            title={t('board.card.createSubtask')}
                        >
                            <svg width="14" height="14" viewBox="0 0 16 16" fill="none"><path d="M8 3v10M3 8h10" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/></svg>
                        </button>
                    {/if}
                    {#if !isDoneSubtask}
                    <button
                        type="button"
                        class="action-icon"
                        onclick={startEdit}
                        aria-label={t('board.card.editTaskAria')}
                        title={t('board.card.editTaskAria')}
                    >
                        <svg width="14" height="14" viewBox="0 0 16 16" fill="none"><path d="M11.5 2.5l2 2L5 13H3v-2L11.5 2.5z" stroke="currentColor" stroke-width="1.3" stroke-linejoin="round"/></svg>
                    </button>
                    {/if}
                    {#if thirdAction === 'pause'}
                        <button
                            type="button"
                            class="action-icon"
                            onclick={handlePause}
                            aria-label={t('board.card.pauseTaskAria')}
                            title={t('board.card.pauseTaskAria')}
                        >
                            <svg width="14" height="14" viewBox="0 0 10 10" fill="none" aria-hidden="true"><rect x="2.5" y="1.5" width="1.5" height="7" fill="currentColor"/><rect x="6" y="1.5" width="1.5" height="7" fill="currentColor"/></svg>
                        </button>
                    {:else if thirdAction === 'resume'}
                        <button
                            type="button"
                            class="action-icon"
                            onclick={handleResume}
                            aria-label={t('board.card.resumeTaskAria')}
                            title={t('board.card.resumeTaskAria')}
                        >
                            <svg width="14" height="14" viewBox="0 0 10 10" fill="none" aria-hidden="true"><polygon points="3.5,1.5 3.5,8.5 8.5,5" fill="currentColor"/></svg>
                        </button>
                    {:else if showsIdle}
                        <span class="action-idle">{t('board.card.idle')}</span>
                    {:else if thirdAction === 'delete'}
                        <button
                            type="button"
                            class="action-icon action-delete"
                            onclick={handleDelete}
                            aria-label={t('board.deleteTask.aria')}
                            title={t('board.deleteTask.aria')}
                        >
                            <Icon src={discardIcon} width={14} height={14} />
                        </button>
                    {:else if thirdAction === 'move'}
                        <button
                            type="button"
                            class="action-icon action-move"
                            onclick={cycleStatus}
                            aria-label={cardMoveLabel}
                            title={cardMoveLabel}
                            style="color: {nextStatus === 'done' && hasChanges ? 'var(--color-status-amber)' : statusColorOf(nextStatus)}"
                        >
                            {#if nextStatus === 'backlog'}
                                <svg width="14" height="14" viewBox="0 0 10 10" fill="none" aria-hidden="true"><circle cx="5" cy="5" r="3.5" stroke="currentColor" stroke-width="1.5"/></svg>
                            {:else if nextStatus === 'in_progress'}
                                <svg width="14" height="14" viewBox="0 0 10 10" fill="none" aria-hidden="true"><polygon points="3.5,1.5 3.5,8.5 8.5,5" fill="currentColor"/></svg>
                            {:else if nextStatus === 'review'}
                                <svg width="14" height="14" viewBox="0 0 10 10" fill="none" aria-hidden="true"><circle cx="5" cy="5" r="3.5" stroke="currentColor" stroke-width="1"/><circle cx="5" cy="5" r="1.2" fill="currentColor"/></svg>
                            {:else if nextStatus === 'done' && hasChanges}
                                <Icon src={commitPushIcon} color="var(--color-status-amber)" width={14} height={14} />
                            {:else if nextStatus === 'done'}
                                <svg width="14" height="14" viewBox="0 0 10 10" fill="none" aria-hidden="true"><circle cx="5" cy="5" r="3.5" fill="currentColor"/></svg>
                            {/if}
                        </button>
                    {/if}
                {/if}
            </div>
        </div>
    {#if cardHref}
        <!-- Covers the card so the browser offers its link menu (right-click → open in a
             new tab, middle click). aria-hidden keeps the card the accessible control;
             draggable=false keeps the card the drag source. -->
        <a
            class="card-open-link"
            href={cardHref}
            bind:this={cardLinkEl}
            onclick={handleCardLinkClick}
            aria-hidden="true"
            tabindex="-1"
            draggable="false"
        ></a>
    {/if}
    {#if !isOutlineRow && (statusBadge || memAlert || modelBadge.text || subtaskProgress)}
        <div class="badges-row">{@render badges()}</div>
    {/if}
    {#if diffStats || (isOutlineRow && modelBadge.text && !hideModelBadge)}
        <div class="diff-stats-row">
            {#if diffStats}
                <span class="diff-stats">
                    {#if diffStats.files > 0}<span class="diff-files">{t('board.card.fileCount', { count: diffStats.files })}</span>{/if}
                    {#if diffStats.files > 0 && (diffStats.additions > 0 || diffStats.deletions > 0)}<span class="diff-sep"> · </span>{/if}
                    {#if diffStats.additions > 0}<span class="diff-add">+{diffStats.additions}</span>{/if}
                    {#if diffStats.deletions > 0}<span class="diff-del">-{diffStats.deletions}</span>{/if}
                </span>
            {/if}
            {#if isOutlineRow && modelBadge.text && !hideModelBadge}
                <div class="badges-row meta-badges">{@render modelBadges()}</div>
            {/if}
        </div>
    {/if}
    {#if subtaskProgress && !isOutlineRow}
        <button
            type="button"
            class="subtask-progress-bar"
            class:is-expanded={expanded}
            style="--pct: {subtaskProgress.pct * 100}"
            onclick={toggleExpanded}
            aria-expanded={expanded}
        >
            <span class="subtask-progress-fill" style="width: {subtaskProgress.pct * 100}%"></span>
            <span class="subtask-progress-count">{t('board.card.subtaskCount', { count: subtaskProgress.total })}</span>
            <svg class="subtask-chevron" width="10" height="10" viewBox="0 0 16 16" fill="none"><path d="M4 6l4 4 4-4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></svg>
        </button>
    {/if}
    {#if expanded && hasChildren && !isOutlineRow}
        <div class="subtask-list" transition:slide={{ duration: 200 }}>
            {#each outlineGroups as group (group.root.id)}
                <div class="subtask-group" style={`--group-color: ${group.color}`}>
                    {#each group.rows as row (row.task.id)}
                        <div class="subtask-wrapper" transition:fade={{ duration: 200 }}>
                            <Card task={row.task} {columnId} {projectId} {childrenMap} {onCreateChildTask} columnColor={columnColor} inline={true} parentSelected={showSelected} {showSubtaskBorder} {onSelect} {multiSelect} {onRefreshBoard} outline={{ parentModel: row.parentModel }} />
                        </div>
                    {/each}
                </div>
            {/each}
        </div>
    {/if}
</div>

<style>
    .card {
        background: var(--color-surface-2);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        padding: 12px;
        cursor: grab;
        position: relative;
        transition: border-color var(--dur-base) ease;
        user-select: none;
        -webkit-user-select: none;
        -webkit-user-drag: element;
        contain: layout style paint;
        /* The Idle badge is wider than an icon; 6px is the ellipsis's own room. */
        --action-size: 26px;
        --action-gap: 2px;
        --idle-slot: 36px;
        --actions-reserve: calc((var(--actions) - var(--idle, 0)) * (var(--action-size) + var(--action-gap)) + var(--idle, 0) * var(--idle-slot) + 6px);
    }
    /* The fade overlay of a task with queued offline actions */
    .card.queued::after {
        content: '';
        position: absolute;
        inset: 0;
        border-radius: inherit;
        background: linear-gradient(
            135deg,
            transparent 0%,
            transparent 35%,
            rgb(from var(--color-backdrop) r g b / 0.25) 65%,
            rgb(from var(--color-backdrop) r g b / 0.5) 100%
        );
        pointer-events: none;
        z-index: var(--z-raised);
    }
    /* The link overlay is excluded: lifted to this rank too, it would tie with .card-title and,
       being later in the DOM, cover the action buttons. */
    .card.queued > :not(.card-open-link) {
        position: relative;
        z-index: var(--z-content);
    }
    /* Inverted diagonal fade for tasks being deleted offline */
    .card.queued-delete::after {
        content: '';
        position: absolute;
        inset: 0;
        border-radius: inherit;
        background: linear-gradient(
            135deg,
            rgb(from var(--color-backdrop) r g b / 0.5) 0%,
            rgb(from var(--color-backdrop) r g b / 0.25) 35%,
            transparent 65%,
            transparent 100%
        );
        pointer-events: none;
        z-index: var(--z-raised);
    }
    .card.has-children:not(.is-subtask):not(.is-outline-row) {
        border-left: 3px solid var(--column-color, var(--color-border));
    }
    .card.is-subtask {
        border-top: 1px solid var(--color-border);
        border-right: 1px solid var(--color-border);
        border-bottom: 1px solid var(--color-border);
        border-left: 3px solid var(--status-color, var(--color-border));
    }
    .card.is-sidebar-subtask {
        border-top: 1px solid var(--color-border);
        border-right: 1px solid var(--color-border);
        border-bottom: 1px solid var(--color-border);
        border-left: 3px solid var(--status-color, var(--color-border));
    }
    .card.is-sidebar-subtask:hover {
        border-top-color: var(--color-border-bright);
        border-right-color: var(--color-border-bright);
        border-bottom-color: var(--color-border-bright);
        border-left-color: var(--status-color, var(--color-border));
    }
    .card.selected.is-sidebar-subtask {
        border-top-color: var(--color-accent);
        border-right-color: var(--color-accent);
        border-bottom-color: var(--color-accent);
        border-left-color: var(--status-color, var(--color-border));
    }
    .card:hover {
        border-color: var(--color-border-bright);
    }
    .card.has-children:not(.is-subtask):not(.is-outline-row):hover {
        border-left-color: var(--column-color, var(--color-border));
    }
    .card.is-subtask:hover {
        border-left-color: var(--status-color, var(--color-border));
    }
    .card.selected {
        border-color: var(--color-accent);
        background: var(--color-surface-3);
    }
    .card.selected.is-subtask {
        border-left-color: var(--status-color, var(--color-border));
    }
    .card.selected.has-children:not(.is-subtask):not(.is-outline-row) {
        border-left-color: var(--column-color, var(--color-border));
    }
    .card.multi-selected {
        border-color: var(--color-accent);
        background: color-mix(in srgb, var(--color-accent) 12%, var(--color-surface-2));
    }
    .card.multi-selected.is-subtask {
        border-left-color: var(--status-color, var(--color-border));
    }
    .card.multi-selected.has-children:not(.is-subtask):not(.is-outline-row) {
        border-left-color: var(--column-color, var(--color-border));
    }
    .card:active {
        cursor: grabbing;
    }
    /* The card's link overlay: covers the card so a right-click anywhere on it opens the
       link menu; interactive descendants take the rank above it. */
    .card-open-link {
        position: absolute;
        inset: 0;
        z-index: var(--z-raised);
        border-radius: inherit;
        cursor: inherit;
    }
    .card-title {
        display: flex;
        align-items: center;
        gap: 6px;
        font-size: var(--text-base);
        font-weight: 500;
        margin-bottom: 6px;
        position: relative;
        padding-right: 0;
    }
    .card-title-text {
        flex: 1;
        min-width: 0;
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
    }
    .card:hover:not(:has(.card:hover)) > .card-title,
    .card:focus-within:not(:has(.card:focus-within)) > .card-title,
    .card.selected > .card-title {
        padding-right: var(--actions-reserve);
    }
    .card-actions {
        position: absolute;
        top: 0;
        right: 0;
        /* Above the link overlay. `.card-title` stays unlifted on purpose, so the
           overlay still covers the title text — only the buttons sit above it. */
        z-index: var(--z-content);
        display: flex;
        align-items: center;
        gap: var(--action-gap);
        opacity: 0;
        /* The card body is a link, so an unseen row takes no click; the rules below hand hit-testing back
           with the row's own opacity, and every button's tooltip fires only once the row is reachable. */
        pointer-events: none;
        transition: opacity var(--dur-base) ease;
    }
    .card:hover:not(:has(.card:hover)) > .card-title > .card-actions,
    .card:focus-within:not(:has(.card:focus-within)) > .card-title > .card-actions,
    .card.selected > .card-title > .card-actions {
        opacity: 1;
        pointer-events: auto;
    }
    .action-icon {
        display: flex;
        align-items: center;
        justify-content: center;
        width: var(--action-size);
        height: var(--action-size);
        border-radius: var(--radius-sm);
        background: transparent;
        color: var(--color-text-tertiary);
        padding: 0;
        border: none;
        cursor: pointer;
        transition: background var(--dur-fast) ease, color var(--dur-fast) ease;
    }
    .action-icon:hover {
        opacity: 1;
        background: var(--color-accent-dark);
        color: var(--color-btn-text);
    }
    .action-icon.action-move:hover {
        opacity: 1;
        background: var(--color-accent-dark);
        color: var(--color-btn-text) !important;
    }
    .action-icon.action-delete:hover {
        opacity: 1;
        background: var(--color-status-red-dark);
        color: var(--color-btn-text);
    }
    .action-idle {
        /* width, never min-width: a longer label from a translation pack must not outgrow the
           slot the title gave up. */
        display: block;
        width: var(--idle-slot);
        line-height: var(--action-size);
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        text-align: center;
        font-size: var(--text-xs);
        font-weight: 500;
        text-transform: uppercase;
        letter-spacing: 0.3px;
        color: var(--color-text-tertiary);
        /* A status, not a target: shown with the row, but its click belongs to the card's own link. */
        pointer-events: none;
    }
    .action-overflow.is-open {
        background: var(--color-surface-4);
        color: var(--color-text-primary);
    }
    .badges-row {
        display: flex;
        flex-wrap: wrap;
        gap: 4px;
        margin-top: 8px;
    }
    .badge {
        display: inline-flex;
        align-items: center;
        gap: 3px;
        font-size: var(--text-xs);
        padding: 2px 6px;
        border-radius: var(--radius-sm);
        font-weight: 500;
        font-family: inherit;
    }
    .oom-badge {
        color: var(--color-status-red);
        background: var(--color-status-red-bg);
        border: 1px solid rgb(from var(--color-status-red) r g b / 0.3);
    }
    .model-badge {
        max-width: 100%;
        overflow: hidden;
    }
    .badge-provider {
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        max-width: 100%;
    }
    .badge-model {
        flex-shrink: 0;
    }
    .badge-sep {
        flex-shrink: 0;
    }
    .diff-stats-row {
        display: flex;
        align-items: center;
        gap: 3px;
        padding: 2px 0;
    }
    .diff-stats {
        display: inline-flex;
        align-items: center;
        gap: 3px;
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
        font-variant-numeric: tabular-nums;
    }
    .diff-files {
        color: var(--color-text-secondary);
    }
    .diff-add {
        color: var(--color-status-green);
        margin-left: -1px;
    }
    .diff-del {
        color: var(--color-status-red);
        margin-left: -1px;
    }
    .diff-sep {
        color: var(--color-text-tertiary);
        opacity: 0.5;
        margin: 0 2px;
    }
    @media (hover: none) {
        .card {
            --action-size: 44px;
            --action-gap: 4px;
            --idle-slot: 44px;
        }
        .card-actions {
            opacity: 1;
            pointer-events: auto;
            transition: none;
        }
        .card-title {
            padding-right: var(--actions-reserve);
        }
        .action-icon {
            padding: 0;
            touch-action: manipulation;
            -webkit-tap-highlight-color: transparent;
        }
        .action-icon svg,
        /* The delete action draws through `Icon`, so its `<svg>` sits in another component's scope and a
         * plain scoped selector cannot reach it. The 44px target above is a touch rule. */
        :global(.action-icon .icon svg) {
            width: 18px;
            height: 18px;
        }
        /* A 44px target overhangs the title row into the one row below it that has a control. */
        .subtask-progress-bar {
            height: 44px;
        }
    }


    .subtask-progress-bar {
        display: flex;
        align-items: center;
        justify-content: space-between;
        width: 100%;
        height: 22px;
        margin-top: 8px;
        padding: 0 6px;
        border: none;
        position: relative;
        z-index: var(--z-content);
        border-radius: var(--radius-sm);
        background: var(--color-surface-3);
        cursor: pointer;
        position: relative;
        overflow: hidden;
        transition: background var(--dur-base) ease;
    }
    .subtask-progress-bar:hover {
        opacity: 1;
        background: var(--color-surface-4);
    }
    .subtask-progress-bar.is-expanded {
        background: var(--color-surface-4);
    }
    .subtask-progress-fill {
        position: absolute;
        top: 0;
        left: 0;
        height: 100%;
        opacity: 0.35;
        transition: width var(--dur-slow) ease, opacity var(--dur-base) ease;
        pointer-events: none;
        background: var(--color-status-green);
    }
    .subtask-progress-bar.is-expanded .subtask-progress-fill {
        opacity: 0.5;
    }
    .subtask-progress-count {
        position: absolute;
        left: 50%;
        top: 50%;
        transform: translate(-50%, -50%);
        z-index: var(--z-raised);
        font-size: var(--text-xs);
        font-weight: 600;
        font-family: inherit;
        font-variant-numeric: tabular-nums;
        color: var(--color-text-primary);
        white-space: nowrap;
        pointer-events: none;
    }
    .subtask-chevron {
        position: absolute;
        right: 6px;
        top: 50%;
        transform: translateY(-50%);
        z-index: var(--z-raised);
        opacity: 0.5;
        transition: transform var(--dur-base) ease;
        pointer-events: none;
    }
    .subtask-progress-bar.is-expanded .subtask-chevron {
        transform: translateY(-50%) rotate(180deg);
    }

    .subtask-list {
        margin-top: 6px;
        display: flex;
        flex-direction: column;
        gap: 6px;
        position: relative;
        z-index: var(--z-content);
    }
    .subtask-list :global(.card) {
        background: var(--color-surface-1);
    }

    /* ── The subtask outline: flat rows in run order, one band per group. `docs/subtask-outline.md`. */
    .subtask-group {
        display: flex;
        flex-direction: column;
        background: color-mix(in srgb, var(--group-color, transparent) 7%, transparent);
        border-radius: 2px;
    }
    .card.is-outline-row {
        background: transparent;
        border: none;
        border-left: 2px solid var(--status-color, var(--color-text-tertiary));
        border-radius: 2px;
        padding: 0 12px;
        min-height: 30px;
    }
    .card.is-outline-row .card-title {
        margin-bottom: 0;
        min-height: 30px;
    }
    .card.is-outline-row:hover {
        background: var(--color-surface-2);
    }
    .card.selected.is-outline-row,
    .card.multi-selected.is-outline-row {
        background: var(--color-surface-3);
    }
    .card.is-done-row > .card-title > .card-title-text {
        color: var(--color-text-tertiary);
    }
    .badges-row.is-inline {
        margin: 0;
        font-weight: 400;
        flex-shrink: 1;
        min-width: 0;
        max-width: 50%;
    }
    .card.is-outline-row .diff-stats {
        flex-shrink: 0;
        white-space: nowrap;
    }
    .meta-badges {
        margin: 0;
        flex-wrap: nowrap;
        min-width: 0;
        max-width: 100%;
    }
    .badge-fork {
        display: inline-flex;
        align-items: center;
        margin-right: 3px;
    }
</style>