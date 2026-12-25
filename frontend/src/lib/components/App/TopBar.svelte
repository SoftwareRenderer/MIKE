<script lang="ts">
    import type { Project } from '$lib/types';
    import Icon from '$lib/components/Icon.svelte';
    import UpdateDot from '../UpdateDot.svelte';
    import shieldIcon from '$lib/assets/icons/shield.svg?raw';
    import shieldOffIcon from '$lib/assets/icons/shield-off.svg?raw';
    import { toHomeRelative } from '$lib/utils/path';
    import { reviewBadgeText } from '$lib/utils/review-badge';
    import { t } from '$lib/i18n';
    import { projectTerminalHref } from '$lib/utils/app-link';
    import { useIsMobile } from '$lib/composables/use-is-mobile.svelte';
    import { appStore } from '$lib/stores';
    import { openTerminalTitle, handleLinkClick, handleLinkKeydown } from '$lib/utils/keyboard';
    import terminalIcon from '$lib/assets/icons/terminal.svg?raw';

    let {
        currentProject,
        currentBranch,
        onOpenMenu,
        onOpenSandboxConfig,
        onOpenExplorerView,
        onOpenTerminal,
        onShowStats,
        onShowConfig,
        reviewCount = 0,
    }: {
        currentProject: Project;
        currentBranch: string;
        onOpenMenu: () => void;
        onOpenSandboxConfig: () => void;
        onOpenExplorerView: () => void;
        onOpenTerminal: () => void;
        onShowStats: () => void;
        onShowConfig: () => void;
        reviewCount?: number;
    } = $props();

    let isMainBranch = $derived(currentBranch === 'main' || currentBranch === 'master');

    // Mobile has no room for the parent folders, so the button names the project;
    // the full path is one tap away in the explorer view's own header.
    const isMobileCtx = useIsMobile();
    const explorerLabel = $derived(
        isMobileCtx.isMobile
            ? currentProject.name || toHomeRelative(currentProject.path)
            : toHomeRelative(currentProject.path)
    );

    // Terminal button tooltip — always shows the effective shortcut (tooltips
    // keep the shortcut text even when keycap hints are hidden).
    const terminalButtonTitle = $derived(openTerminalTitle(appStore.config));

    // The same link `updateUrl` in App.svelte writes, so a tab opened from here shows what a click shows.
    const explorerHref = $derived(`${location.pathname}?project=${encodeURIComponent(currentProject.id)}&view=explorer`);
    const terminalHref = $derived(projectTerminalHref(currentProject.id));

    // The name counts every waiting task. The drawn figure can be capped.
    const reviewLabel = $derived(t('app.topbar.reviewBadge', { count: reviewCount }));
</script>

<header class="top-bar">
    <span class="menu-button">
        <button class="icon-btn btn" onclick={onOpenMenu} aria-label={t('app.sidebar.openMenuAria')} title={t('app.sidebar.openMenuAria')}>
            <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                <line x1="3" y1="6" x2="21" y2="6"/>
                <line x1="3" y1="12" x2="21" y2="12"/>
                <line x1="3" y1="18" x2="21" y2="18"/>
            </svg>
        </button>
        {#if reviewCount > 0}
            <span class="review-badge" role="img" aria-label={reviewLabel} title={reviewLabel}>
                {reviewBadgeText(reviewCount)}
            </span>
        {/if}
    </span>
    <button class="icon-btn btn sandbox-config-btn" onclick={onOpenSandboxConfig} aria-label={t('sandbox.title')} title={t('sandbox.title')}>
        {#if currentProject.sandbox_enabled}
            <Icon src={shieldIcon} width={14} height={14} />
        {:else}
            <Icon src={shieldOffIcon} color="var(--color-status-red)" width={14} height={14} />
        {/if}
    </button>
    <span class="project-title">
        <a
            class="icon-btn btn explorer-btn"
            href={explorerHref}
            role="button"
            tabindex="0"
            draggable="false"
            onclick={(e) => handleLinkClick(e, onOpenExplorerView)}
            onkeydown={(e) => handleLinkKeydown(e, onOpenExplorerView)}
            aria-label={t('app.openExplorerAria')} title={t('app.openExplorerAria')}
        >
            <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                <path d="M3 7v10a2 2 0 002 2h14a2 2 0 002-2V9a2 2 0 00-2-2h-6l-2-2H5a2 2 0 00-2 2z"/>
            </svg>
            <span class="project-path">{explorerLabel}</span>
            {#if currentBranch}
                <span class={["branch-badge", (isMainBranch) && 'main']} title={currentBranch}>
                    <svg width="12" height="12" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                        <circle cx="6" cy="6" r="2.5"/>
                        <circle cx="10" cy="10" r="2.5"/>
                        <line x1="7.8" y1="7.8" x2="8.2" y2="8.2"/>
                        <line x1="6" y1="3.5" x2="6" y2="2"/>
                        <line x1="10" y1="12.5" x2="10" y2="14"/>
                    </svg>
                    <span class="branch-badge-label">{currentBranch}</span>
                </span>
            {/if}
        </a>
    </span>
    <div class="actions">
        <a
            class="icon-btn btn terminal-btn"
            href={terminalHref}
            role="button"
            tabindex="0"
            draggable="false"
            onclick={(e) => handleLinkClick(e, onOpenTerminal)}
            onkeydown={(e) => handleLinkKeydown(e, onOpenTerminal)}
            aria-label={t('app.shortcut.openTerminal')} title={terminalButtonTitle}
        >
            <Icon src={terminalIcon} width={14} height={14} />
        </a>
        <button class="icon-btn btn desktop-only-btn" onclick={onShowStats} aria-label={t('app.sidebar.tokenUsageAria')} title={t('app.sidebar.tokenUsageAria')}>
            <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                <rect x="1" y="8" width="3" height="6" rx="0.5" fill="currentColor"/>
                <rect x="6.5" y="4" width="3" height="10" rx="0.5" fill="currentColor"/>
                <rect x="12" y="1" width="3" height="13" rx="0.5" fill="currentColor"/>
            </svg>
        </button>
        <button class="icon-btn btn desktop-only-btn" onclick={onShowConfig} aria-label={t('settings.title')} title={t('settings.title')}>
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                <circle cx="12" cy="12" r="3"/>
                <path d="M19.4 15a1.65 1.65 0 00.33 1.82l.06.06a2 2 0 010 2.83 2 2 0 01-2.83 0l-.06-.06a1.65 1.65 0 00-1.82-.33 1.65 1.65 0 00-1 1.51V21a2 2 0 01-2 2 2 2 0 01-2-2v-.09A1.65 1.65 0 009 19.4a1.65 1.65 0 00-1.82.33l-.06.06a2 2 0 01-2.83 0 2 2 0 010-2.83l.06-.06A1.65 1.65 0 004.68 15a1.65 1.65 0 00-1.51-1H3a2 2 0 01-2-2 2 2 0 012-2h.09A1.65 1.65 0 004.6 9a1.65 1.65 0 00-.33-1.82l-.06-.06a2 2 0 010-2.83 2 2 0 012.83 0l.06.06A1.65 1.65 0 009 4.68a1.65 1.65 0 001-1.51V3a2 2 0 012-2 2 2 0 012 2v.09a1.65 1.65 0 001 1.51 1.65 1.65 0 001.82-.33l.06-.06a2 2 0 012.83 0 2 2 0 010 2.83l-.06.06A1.65 1.65 0 0019.4 9a1.65 1.65 0 001.51 1H21a2 2 0 012 2 2 2 0 01-2 2h-.09a1.65 1.65 0 00-1.51 1z"/>
            </svg>
            <UpdateDot />
        </button>
    </div>
</header>

<style>

    .top-bar {
        display: flex;
        align-items: center;
        gap: 8px;
        padding: 8px 16px;
        border-bottom: 1px solid var(--color-border);
        background: var(--color-surface-1);
        flex-shrink: 0;
    }
    .project-title {
        flex: 1;
        min-width: 0;
        overflow: hidden;
        display: flex;
        align-items: center;
        gap: 8px;
        font-size: var(--text-base);
        font-weight: 500;
        color: var(--color-text-primary);
    }
    .icon-btn.explorer-btn {
        text-decoration: none;
        min-width: 0;
        gap: 6px;
        padding-left: 6px;
        font-weight: 500;
        color: var(--color-text-primary);
        justify-content: flex-start;
        position: relative;
        height: 28px;
    }
    .explorer-btn .project-path,
    .explorer-btn .branch-badge {
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
    }
    .branch-badge {
        display: inline-flex;
        align-items: center;
        gap: 4px;
        padding: 1px 8px;
        border-radius: var(--radius-pill);
        font-size: var(--text-xs);
        font-weight: 500;
        font-family: var(--font-mono);
        white-space: nowrap;
        border: 1px solid var(--color-branch-border);
        background: var(--color-branch-bg);
        color: var(--color-branch-text);
    }
    .branch-badge.main {
        border-color: var(--color-branch-main-border);
        background: var(--color-branch-main-bg);
        color: var(--color-branch-main-text);
    }
    .branch-badge svg {
        flex-shrink: 0;
    }
    .branch-badge-label {
        min-width: 0;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
    }
    .actions {
        display: flex;
        gap: 8px;
        flex-shrink: 0;
    }
    /* Geometry and type size only: the chip, its colours and its hover are `.btn`'s. `cursor` stays
       because two of these are anchors, and `app.css` gives a pointer to buttons alone. */
    .icon-btn {
        padding: 6px 12px;
        font-size: var(--text-base);
        cursor: pointer;
        position: relative;
    }
    .icon-btn.terminal-btn {
        /* Anchors take the global link colour; buttons do not. */
        color: inherit;
    }
    /* The badge sits beside the button, not inside it. A button's aria-label is its whole accessible name,
       so a label inside the button is not read. */
    .menu-button {
        display: inline-flex;
        position: relative;
    }
    /* The circle has one size, so the figure is capped instead of the circle widening. The size is the
       measured width of the capped figure at --text-3xs. */
    .review-badge {
        position: absolute;
        top: -6px;
        right: -4px;
        display: grid;
        place-items: center;
        width: 22px;
        height: 22px;
        border-radius: 50%;
        background: var(--color-status-orange);
        color: var(--color-text-inverse);
        font-size: var(--text-3xs);
        font-weight: 600;
        font-variant-numeric: tabular-nums;
        letter-spacing: -0.03em;
        line-height: 1;
        box-shadow: 0 0 0 2px var(--color-surface-1);
        pointer-events: none;
    }

    @media (max-width: 768px) {
        .desktop-only-btn {
            display: none;
        }
    }

    @media (max-width: 768px) {
        .explorer-btn {
            flex: 1;
            min-width: 0;
        }
        .explorer-btn .branch-badge {
            position: absolute;
            top: 50%;
            right: 8px;
            transform: translateY(-50%);
            background: var(--color-branch-solid);
            border-color: var(--color-branch-solid);
            font-size: var(--text-2xs);
            padding: 1px 6px;
            color: var(--color-btn-text);
        }
        .explorer-btn .branch-badge.main {
            background: var(--color-branch-main-solid);
            border-color: var(--color-branch-main-solid);
            color: var(--color-btn-text);
        }
    }

    @media (min-width: 769px) {
        .menu-button {
            display: none;
        }
        .explorer-btn {
            flex-shrink: 0;
        }
    }
</style>
