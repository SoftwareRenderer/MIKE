<script lang="ts">
    import Icon from '$lib/components/Icon.svelte';
    import shieldIcon from '$lib/assets/icons/shield.svg?raw';
    import shieldOffIcon from '$lib/assets/icons/shield-off.svg?raw';
    import { getWorktreeDisplayPath } from '$lib/utils/path';
    import { taskTerminalHref } from '$lib/utils/app-link';
    import { useIsMobile } from '$lib/composables/use-is-mobile.svelte';
    import SandboxPanel from '../SandboxPanel.svelte';
    import type { Task } from '$lib/types';
    import { appStore } from '$lib/stores';
    import { sandboxStatsStore } from '$lib/stores/sandbox-stats.svelte';
    import { sandboxNetworkStore } from '$lib/stores/sandbox-network.svelte';
    import { sandboxNetworkSummary, taskSandboxNetFallback } from '$lib/utils/network-stats';
    import { isNearMemoryLimit, isMemoryLimitReached, memoryAlertSentences, projectMemoryLimitMB, taskMemoryStats } from '$lib/utils/memory-stats';
    import { useMemoryAlert } from '$lib/composables/use-memory-alert.svelte';
    import { openTerminalTitle, handleLinkClick, handleLinkKeydown } from '$lib/utils/keyboard';
    import { t } from '$lib/i18n';
    import PathTooltip from '$lib/components/PathTooltip.svelte';
    import { usePathTooltip } from '$lib/composables/use-path-tooltip.svelte';
    import discardIcon from '$lib/assets/icons/discard.svg?raw';
    import terminalIcon from '$lib/assets/icons/terminal.svg?raw';

    let {
        workspaceDir,
        taskId,
        sandboxEnabled,
        badge,
        onClose,
        onOpenTerminal,
        onOpenExplorer,
        onDelete,
        onOpenTask,
        floating = false,
        task,
    }: {
        workspaceDir: string | undefined;
        taskId: string;
        sandboxEnabled: boolean | undefined;
        badge: { text: string; color: string };
        onClose: (status?: string) => void;
        // Not used in floating mode (the floating header has no such buttons).
        onOpenTerminal?: () => void;
        onOpenExplorer?: () => void;
        onDelete: () => Promise<void>;
        /** Floating task view: navigate to the full task view. */
        onOpenTask?: () => void;
        /** Floating task view — simplified header: Close (X), Delete, Open task. */
        floating?: boolean;
        task: Task;
    } = $props();

    let showSandboxPanel = $state(false);

    const project = $derived(appStore.projects.find(p => p.id === task.project_id));
    const limitMB = $derived(projectMemoryLimitMB(project));
    const stats = $derived(taskMemoryStats(task, limitMB, sandboxStatsStore.get(task.id)));
    const netStats = $derived(sandboxNetworkStore.get(task.id) ?? taskSandboxNetFallback(task));
    const memory = useMemoryAlert(() => task, () => limitMB);
    const memAlert = $derived(memory.alert);
    // Red means act or dismiss; orange is live pressure, which ends with the number.
    const memDot = $derived(memAlert ? 'alert' : (isNearMemoryLimit(stats) ? 'warning' : null));

    // Sandbox button tooltip — live usage, and what this task's run cost it.
    const sandboxTitle = $derived.by(() => {
        let title = t('task.header.sandboxEnabled');
        if (stats?.running) {
            title += stats.memory_limit_mb > 0
                ? ` · ${stats.memory_current_mb} / ${stats.memory_limit_mb} MB`
                : ` · ${stats.memory_current_mb} MB`;
        }
        const net = sandboxNetworkSummary(netStats);
        if (net) title += net;
        if (memAlert) {
            title += memoryAlertSentences(memAlert.alert).map(s => ` · ${s}`).join('');
        } else if (isMemoryLimitReached(stats)) {
            title += t('task.sandboxTip.peakReachedLimit');
        }
        return t('task.sandboxTip.clickForDetails', { title });
    });

    // Terminal button tooltip — always shows the effective shortcut (tooltips
    // keep the shortcut text even when keycap hints are hidden). Same helper the
    // top bar uses, so the shortcut sentence lives in exactly one place.
    const terminalButtonTitle = $derived(openTerminalTitle(appStore.config));

    // The same link `updateUrl` in App.svelte writes, so a tab opened from here shows what a click shows.
    const explorerHref = $derived(
        `${location.pathname}?project=${encodeURIComponent(task.project_id)}&task=${encodeURIComponent(task.id)}&view=task-explorer`
    );
    const terminalHref = $derived(taskTerminalHref(task.project_id, task.id));

    // Full worktree display path shown in the header (CSS-ellipsized when it
    // does not fit; the native `title` below only appears on hover).
    const fullPath = $derived(getWorktreeDisplayPath(workspaceDir || '', task.project_id, taskId));

    const isMobileCtx = useIsMobile();
    let pathSpanEl = $state<HTMLSpanElement | null>(null);
    let pathTipEl = $state<HTMLDivElement | null>(null);
    const pathTooltip = usePathTooltip({
        text: () => fullPath,
        isMobile: () => isMobileCtx.isMobile,
        anchor: () => pathSpanEl,
        tooltip: () => pathTipEl,
    });
</script>

<div class="header">
    <div class="header-left">
        <button class="btn-back" onclick={() => onClose(task.status)} aria-label={floating ? t('task.closeEscAria') : t('task.header.backAria')} title={floating ? t('task.closeEscAria') : t('task.header.backAria')}>
            <svg width="16" height="16" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                {#if floating}
                    <path d="M4 4l8 8M12 4l-8 8" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                {:else}
                    <path d="M10 3l-5 5 5 5" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                {/if}
            </svg>
        </button>
        <div class="header-main">
            {#if !floating && sandboxEnabled !== undefined}
                {#if sandboxEnabled}
                    <button class="icon-btn sandbox-btn" onclick={() => { showSandboxPanel = true; }} title={sandboxTitle} aria-label={sandboxTitle}>
                        <Icon src={shieldIcon} width={14} height={14} />
                        {#if memDot}
                            <span class={["mem-dot", (memDot === 'alert') && 'mem-dot-alert', (memDot === 'warning') && 'mem-dot-warn']} aria-hidden="true"></span>
                        {/if}
                    </button>
                {:else}
                    <span class="sandbox-badge" aria-label={t('sandbox.disabledAria')} title={t('sandbox.disabledAria')}>
                        <Icon src={shieldOffIcon} color="var(--color-status-red)" width={14} height={14} />
                    </span>
                {/if}
            {/if}
            <!-- svelte-ignore a11y_click_events_have_key_events — mobile-only tap target on the label (no keyboard equivalent; desktop uses the native title tooltip) -->
            <!-- svelte-ignore a11y_no_static_element_interactions -->
            <span class="project-prefix" bind:this={pathSpanEl} title={fullPath} aria-describedby={pathTooltip.position ? 'task-header-path-tooltip' : undefined} onclick={pathTooltip.handleTap}>{fullPath}</span>
            <span class="badge" style="background:{badge.color}18;color:{badge.color};border-color:{badge.color}40">
                {badge.text}
            </span>
        </div>
    </div>
    <div class="header-actions">
        {#if !floating}
            <a
                class="icon-btn"
                href={explorerHref}
                role="button"
                tabindex="0"
                draggable="false"
                onclick={(e) => handleLinkClick(e, () => onOpenExplorer?.())}
                onkeydown={(e) => handleLinkKeydown(e, () => onOpenExplorer?.())}
                aria-label={t('app.openExplorerAria')} title={t('app.openExplorerAria')}
            >
                <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                    <path d="M2 3h4l1.5 2H13l1.5 2.5V13a1 1 0 0 1-1 1H2a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1z" stroke="currentColor" stroke-width="1.3" stroke-linejoin="round"/>
                </svg>
            </a>
            <a
                class="icon-btn terminal-btn"
                href={terminalHref}
                role="button"
                tabindex="0"
                draggable="false"
                onclick={(e) => handleLinkClick(e, () => onOpenTerminal?.())}
                onkeydown={(e) => handleLinkKeydown(e, () => onOpenTerminal?.())}
                aria-label={t('app.shortcut.openTerminal')} title={terminalButtonTitle}
            >
                <Icon src={terminalIcon} width={14} height={14} />
            </a>
        {/if}
        <button class="icon-btn" onclick={onDelete} aria-label={t('board.deleteTask.aria')} title={t('board.deleteTask.aria')}>
            <Icon src={discardIcon} width={14} height={14} />
        </button>
        {#if floating}
            <button class="icon-btn" onclick={onOpenTask} aria-label={t('chat.tool.openTask')} title={t('chat.tool.openTask')}>
                <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                    <path d="M6.5 6.5L2 2M2 2h4M2 2v4M9.5 9.5L14 14M14 14h-4M14 14v-4" stroke="currentColor" stroke-width="1.3" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
            </button>
        {/if}
    </div>
</div>

{#if showSandboxPanel}
    <SandboxPanel {task} {stats} netStats={netStats} onClose={() => { showSandboxPanel = false; }} />
{/if}

{#if pathTooltip.position}
    <PathTooltip
        id="task-header-path-tooltip"
        text={fullPath}
        position={pathTooltip.position}
        copied={pathTooltip.copied}
        bind:tooltipEl={pathTipEl}
        onCopy={pathTooltip.copy}
    />
{/if}

<style>
    .header {
        display: flex;
        align-items: center;
        justify-content: space-between;
        padding: 8px 16px;
        border-bottom: 1px solid var(--color-border);
        flex-shrink: 0;
        gap: 12px;
        background: var(--color-surface-1);
    }
    .header-left {
        display: flex;
        align-items: center;
        gap: 10px;
        min-width: 0;
        flex: 1;
    }
    .btn-back {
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
    }
    .btn-back:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .header-main {
        display: flex;
        align-items: center;
        gap: 10px;
        min-width: 0;
        flex: 1;
    }
    .project-prefix {
        font-size: var(--text-base);
        font-weight: 400;
        color: var(--color-text-secondary);
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
        flex: 1 1 0;
        min-width: 0;
    }
    .badge {
        padding: 2px 8px;
        border-radius: var(--radius-lg);
        font-size: var(--text-xs);
        font-weight: 600;
        flex-shrink: 0;
        border: 1px solid;
        text-transform: uppercase;
        letter-spacing: 0.3px;
    }
    .sandbox-badge {
        display: inline-flex;
        align-items: center;
        justify-content: center;
        padding: 6px;
        border-radius: var(--radius-sm);
        color: var(--color-text-tertiary);
    }
    .sandbox-btn {
        position: relative;
    }
    .mem-dot {
        position: absolute;
        top: 4px;
        right: 4px;
        width: 8px;
        height: 8px;
        border-radius: 50%;
        pointer-events: none;
    }
    .mem-dot-alert {
        background: var(--color-status-red);
    }
    .mem-dot-warn {
        background: var(--color-status-orange);
    }
    .header-actions {
        display: flex;
        align-items: center;
        gap: 8px;
    }
    .icon-btn {
        padding: 6px 12px;
        border-radius: var(--radius-md);
        background: var(--color-surface-3);
        font-size: var(--text-base);
        display: inline-flex;
        align-items: center;
        justify-content: center;
        border: none;
        cursor: pointer;
        color: inherit;
        text-decoration: none;
    }
    .icon-btn:hover:not(:disabled) {
        opacity: 1;
        background: var(--color-accent-dark);
    }
</style>
