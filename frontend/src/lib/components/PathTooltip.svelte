<script lang="ts">
    import { t } from '$lib/i18n';
    import type { PathTooltipPosition } from '$lib/composables/use-path-tooltip.svelte';

    let {
        id,
        text,
        position,
        copied,
        tooltipEl = $bindable<HTMLDivElement | null>(null),
        onCopy,
    }: {
        id: string;
        text: string;
        position: PathTooltipPosition;
        copied: boolean;
        tooltipEl?: HTMLDivElement | null;
        onCopy: () => void;
    } = $props();
</script>

<div {id} class="path-tooltip" role="tooltip" bind:this={tooltipEl} style:top="{position.top}px" style:left="{position.left}px">
    <span class="path-tooltip-text">{text}</span>
    <button
        type="button"
        class={["path-tooltip-copy", copied && 'copied']}
        title={copied ? t('task.header.copied') : t('task.header.copyPathAria')}
        aria-label={copied ? t('task.header.pathCopiedAria') : t('task.header.copyPathAria')}
        onclick={onCopy}
    >
        {#if copied}
            <svg width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                <path d="M3 8.5l3 3 7-7" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
            </svg>
            <span>{t('task.header.copied')}</span>
        {:else}
            <svg width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                <rect x="5.5" y="5.5" width="8" height="8" rx="1.5" stroke="currentColor" stroke-width="1.3"/>
                <path d="M10.5 5.5v-2a1 1 0 0 0-1-1h-6a1 1 0 0 0-1 1v6a1 1 0 0 0 1 1h2" stroke="currentColor" stroke-width="1.3"/>
            </svg>
            <span>{t('app.copy')}</span>
        {/if}
    </button>
</div>

<style>
    /* Fixed positioning avoids clipping; the copy button re-enables pointer events. */
    .path-tooltip {
        position: fixed;
        z-index: var(--z-overlay);
        max-width: min(80vw, 360px);
        padding: 6px 10px;
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        background: var(--color-surface-3);
        box-shadow: var(--shadow-popover);
        font-family: var(--font-mono);
        font-size: var(--text-xs);
        line-height: 1.4;
        color: var(--color-text-primary);
        display: flex;
        align-items: center;
        gap: 8px;
        pointer-events: none;
    }
    .path-tooltip-text {
        flex: 1;
        min-width: 0;
        word-break: break-all;
    }
    .path-tooltip-copy {
        pointer-events: auto;
        display: inline-flex;
        align-items: center;
        gap: 4px;
        flex-shrink: 0;
        padding: 2px 8px;
        border: 1px solid var(--color-border);
        border-radius: var(--radius-sm);
        background: var(--color-surface-2);
        color: var(--color-text-secondary);
        font-family: inherit;
        font-size: var(--text-2xs);
        line-height: 1.5;
        cursor: pointer;
        white-space: nowrap;
        transition: background var(--dur-fast) ease, color var(--dur-fast) ease;
    }
    .path-tooltip-copy:hover {
        border-color: var(--color-text-tertiary);
        color: var(--color-text-primary);
    }
    .path-tooltip-copy.copied {
        background: var(--color-surface-2);
        color: var(--color-status-green);
    }
</style>
