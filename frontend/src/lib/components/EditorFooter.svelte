<script lang="ts">
    import { fetchLSPSandboxMemory } from '$lib/api/lsp';
    import { t } from '$lib/i18n';
    import Spinner from './Spinner.svelte';
    import { formatSandboxMemory, isSandboxMemoryWarning } from '$lib/utils/memory-stats';
    import type { LSPSandboxMemory } from '$lib/types';

    let { cursorLine, cursorCol, lineCount, charCount, onFind, onWrapToggle, lspReady, lspConnecting, lspError, lspLanguage, lspServerName, lspServerVersion, lspMessage, lspWorkspace, lspFile }: {
        cursorLine: number;
        cursorCol: number;
        lineCount: number;
        charCount: number;
        onFind: () => void;
        onWrapToggle: (enabled: boolean) => void;
        lspReady?: boolean;
        lspConnecting?: boolean;
        lspError?: string;
        lspLanguage?: string;
        lspServerName?: string;
        lspServerVersion?: string;
        lspMessage?: string;
        // Absolute host paths identifying the LSP workspace + open file; used
        // to fetch the LSP sandbox's memory usage for the status tooltip.
        lspWorkspace?: string;
        lspFile?: string;
    } = $props();

    let lspTooltipVisible = $state(false);
    let lspSandboxStats = $state<LSPSandboxMemory | null>(null);
    let lspMemoryLoading = $state(false);
    // Monotonic fetch sequence: closing the tooltip (or reopening it) invalidates
    // any in-flight fetch so a stale result never lands in a (re)opened tooltip.
    let lspMemoryFetchSeq = 0;
    let showFileStats = $state(false);
    let wordWrap = $state(false);

    const lspStatusLabel = $derived(lspReady ? lspLanguage || 'LSP' : '-');

    // Whether the memory controller took the container comes from the container's own record: once it is
    // gone there is no cgroup left to read.
    const lspSandboxOOM = $derived(!!lspSandboxStats?.ended && !!lspSandboxStats?.oom_killed);
    const lspOOMSentence = $derived.by(() => {
        if (!lspSandboxOOM) return '';
        const name = lspSandboxStats?.extension_name || t('lsp.unknownExtensionName');
        return (lspSandboxStats?.memory_limit_mb ?? 0) > 0 ? t('lsp.sandboxOOM', { name }) : t('lsp.sandboxOOMUnbounded', { name });
    });

    // The memory row is only meaningful when the editor provides the LSP
    // workspace/file context (and the LSP footer section is rendered).
    const lspMemoryRowVisible = $derived(!!lspWorkspace && !!lspFile);

    /** Every fault that stops this file's language server working, so the button's border and the
     *  tooltip's status row cannot disagree about what is broken. The OOM verdict comes from the
     *  tooltip's memory fetch, so a sandbox the kernel killed is known only once it has been opened. */
    const lspFault = $derived(!!lspError || lspSandboxOOM);

    async function toggleLspTooltip() {
        lspTooltipVisible = !lspTooltipVisible;
        if (lspTooltipVisible && lspMemoryRowVisible) {
            // One-shot fetch on open (no polling while open).
            const seq = ++lspMemoryFetchSeq;
            lspSandboxStats = null;
            lspMemoryLoading = true;
            const stats = await fetchLSPSandboxMemory(lspWorkspace!, lspFile!);
            if (seq === lspMemoryFetchSeq) {
                lspSandboxStats = stats;
                lspMemoryLoading = false;
            }
        } else {
            lspMemoryFetchSeq++;
            lspSandboxStats = null;
            lspMemoryLoading = false;
        }
    }

    function toggleWordWrap() {
        wordWrap = !wordWrap;
        onWrapToggle(wordWrap);
    }
</script>

<div class="editor-footer">
    <div class="footer-left">
        {#if lspReady !== undefined}
            <button
                type="button"
                class="footer-btn footer-toggle"
                class:active={lspTooltipVisible}
                class:lsp-error={lspFault}
                onclick={toggleLspTooltip}
                aria-label={t('lsp.statusAria')}
            >
                {#if lspConnecting}
                    <Spinner size={12} decorative />
                {/if}
                {lspStatusLabel}
            </button>
            {#if lspTooltipVisible}
                <!-- svelte-ignore a11y_click_events_have_key_events -->
                <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
                <div class="lsp-tooltip" role="tooltip" onclick={(e) => e.stopPropagation()}>
                    <div class="lsp-tooltip-row">
                        <span class="lsp-tooltip-label">{t('lsp.provider')}</span>
                        <span class="lsp-tooltip-value">{lspServerName || '—'}{lspServerVersion ? ` ${lspServerVersion}` : ''}</span>
                    </div>
                    <div class="lsp-tooltip-row">
                        <span class="lsp-tooltip-label">{t('lsp.status')}</span>
                        <span class="lsp-tooltip-value" class:lsp-ready={lspReady} class:lsp-error={lspFault}>
                            {#if lspOOMSentence}{lspOOMSentence}{:else if lspError}{lspError}{:else if lspReady}{t('lsp.connected')}{:else}{t('lsp.connecting')}{/if}
                        </span>
                    </div>
                    {#if lspMemoryRowVisible}
                        <div class="lsp-tooltip-row">
                            <span class="lsp-tooltip-label">{t('lsp.sandboxMemory')}</span>
                            <span class="lsp-tooltip-value" class:lsp-error={isSandboxMemoryWarning(lspSandboxStats) || lspSandboxOOM}>
                                {lspMemoryLoading ? '…' : lspSandboxOOM ? t('lsp.sandboxMemoryLimitWas', { limit: lspSandboxStats?.memory_limit_mb ?? 0 }) : formatSandboxMemory(lspSandboxStats)}
                            </span>
                        </div>
                    {/if}
                    {#if lspMessage || lspOOMSentence}
                        <div class="lsp-tooltip-row">
                            <span class="lsp-tooltip-label">{t('lsp.log')}</span>
                            <div class="lsp-tooltip-log">{lspMessage || lspOOMSentence}</div>
                        </div>
                    {/if}
                </div>
            {/if}
        {/if}
        <button type="button" class="footer-btn" onclick={() => { showFileStats = !showFileStats }}>
            {#if showFileStats}
                {t('editor.fileStats', { lines: lineCount, chars: charCount })}
            {:else}
                {t('editor.cursorPosition', { line: cursorLine, col: cursorCol })}
            {/if}
        </button>
        <button type="button" class="footer-btn footer-toggle" class:active={wordWrap} title={t('editor.wrapTitle')} onclick={toggleWordWrap}>
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                <path d="M3 7h18"/>
                <path d="M3 17h12"/>
                <polyline points="15 10 18 10 18 13"/>
                <path d="M15 13h3"/>
            </svg>
            {t('editor.wrap')}
        </button>
    </div>
    <div class="footer-right">
        <button class="footer-btn" title={t('editor.findTitle')} onclick={onFind}>
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                <circle cx="11" cy="11" r="8"/>
                <line x1="21" y1="21" x2="16.65" y2="16.65"/>
            </svg>
            {t('editor.find')}
        </button>
    </div>
</div>

<style>
    .editor-footer {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 12px;
        padding: 4px 10px;
        border-top: 1px solid var(--color-border);
        flex-shrink: 0;
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
        background: var(--color-surface-2);
        position: relative;
    }
    .footer-left {
        display: flex;
        align-items: center;
        gap: 12px;
    }
    .footer-right {
        display: flex;
        align-items: center;
        gap: 12px;
    }
    .lsp-tooltip {
        position: absolute;
        bottom: calc(100% + 4px);
        left: 0;
        background: var(--color-surface-3);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        padding: 6px 12px;
        z-index: var(--z-dropdown);
        box-shadow: var(--shadow-popover);
        font-size: var(--text-xs);
        min-width: 180px;
    }
    .lsp-tooltip-row {
        display: flex;
        justify-content: space-between;
        gap: 16px;
        padding: 2px 0;
    }
    .lsp-tooltip-row:not(:last-child) {
        border-bottom: 1px solid var(--color-border);
    }
    .lsp-tooltip-label {
        color: var(--color-text-secondary);
    }
    .lsp-tooltip-value {
        color: var(--color-text-primary);
        font-family: var(--font-mono);
        text-align: right;
    }
    .lsp-tooltip-value.lsp-ready {
        color: var(--color-status-green);
    }
    .lsp-tooltip-value.lsp-error {
        color: var(--color-status-red);
    }
    .lsp-tooltip-log {
        max-width: 280px;
        max-height: 120px;
        overflow-y: auto;
        text-align: left;
        font-family: var(--font-mono);
        font-size: var(--text-2xs);
        color: var(--color-text-secondary);
        white-space: pre-wrap;
        word-break: break-word;
        line-height: 1.4;
    }
    .footer-btn,
    :global(.ext-footer-btn) {
        display: flex;
        align-items: center;
        gap: 4px;
        /* The transparent border reserves the space the fault's red fills, so the colour arriving never
           changes the button's size. */
        padding: 1px 7px;
        border: 1px solid transparent;
        border-radius: var(--radius-sm);
        background: var(--color-surface-3);
        color: var(--color-text-secondary);
        cursor: pointer;
        font-size: var(--text-xs);
        font-family: var(--font-mono);
        flex-shrink: 0;
    }
    .footer-btn:hover,
    :global(.ext-footer-btn:hover) {
        opacity: 1;
        background: var(--color-surface-4);
        color: var(--color-text-primary);
    }
    .footer-btn.active,
    :global(.ext-footer-btn.active) {
        background: var(--color-surface-4);
        color: var(--color-text-primary);
    }
    .footer-btn.active:hover,
    :global(.ext-footer-btn.active:hover) {
        opacity: 1;
        background: var(--color-surface-5);
        color: var(--color-text-primary);
    }
    .footer-btn.footer-toggle.active,
    :global(.ext-footer-btn.footer-toggle.active) {
        outline: 1px solid var(--color-accent-light);
        outline-offset: -1px;
    }
    /* The fault is a border, not the `.active` outline: while the tooltip is open the accent outline is
       spent on the open state, and a border keeps the fault visible beside it. */
    .footer-btn.lsp-error {
        border-color: var(--color-status-red);
    }
</style>
