<script lang="ts">
    import { getTaskMessageFull } from '$lib/api';
    import { t } from '$lib/i18n';
    import Spinner from '$lib/components/Spinner.svelte';
    import { formatReasoningRate, generatedChars } from '$lib/utils/reasoning-rate';
    import type { ToolCallInfo } from '$lib/types';

    /** The figure is an average over the whole wait, so half a second is finer than it moves. */
    const PENDING_RATE_TICK_MS = 500;

    interface Props {
        reasoningContent?: string;
        hasReasoning?: boolean;
        messageId?: string;
        projectId?: string;
        taskId?: string;
        isStreaming?: boolean;
        toolCalls?: ToolCallInfo[];
        content?: string;
        reasoningExpandedOverride?: boolean;
        onReasoningToggle?: (expanded: boolean) => void;
        resolvedReasoningOverride?: string;
        onReasoningResolved?: (content: string) => void;
        /** How much of this reasoning the server counted and never sent, while it is still arriving. */
        reasoningPending?: { chars: number; startedAt: number };
        /** `collapse_reasoning`: the reasoning text is meant to be read on demand, so no row opens by
         * itself. */
        collapseReasoning?: boolean;
    }

    let { reasoningContent, hasReasoning = false, messageId, projectId, taskId, isStreaming = false, toolCalls = [], content = '', reasoningExpandedOverride, onReasoningToggle, resolvedReasoningOverride, onReasoningResolved, reasoningPending, collapseReasoning = false }: Props = $props();

    // Resolved reasoning content — fetched on-demand when backend suppresses it
    let reasoningLoading = $state(false);

    /** Effective reasoning content: resolved (fetched) value, or the prop value. */
    let effectiveReasoning = $derived(resolvedReasoningOverride ?? reasoningContent);

    /** The row reasoned and nothing was sent — redacted by the read, or held back by the collapse. */
    let withheld = $derived(!effectiveReasoning || effectiveReasoning === '[HIDDEN]');

    /** Whether to show the reasoning toggle. */
    let showReasoningToggle = $derived(hasReasoning || !!reasoningContent);

    /** Thinking that is arriving but not shown: the count says what is happening and how fast. */
    let pending = $derived(isStreaming && withheld && !!reasoningPending && reasoningPending.chars > 0);

    let pendingElapsed = $state(0);
    // Non-reactive timerRef: state would loop this effect on itself.
    let timerRef: ReturnType<typeof setInterval> | null = null;

    // Why the figure is priced on a tick rather than on the count frame: see `formatReasoningRate`.
    $effect(() => {
        const wait = reasoningPending;
        const stop = () => {
            if (timerRef !== null) {
                clearInterval(timerRef);
                timerRef = null;
            }
        };
        if (!pending || !wait) {
            stop();
            return;
        }
        const startedAt = wait.startedAt;
        pendingElapsed = Date.now() - startedAt;
        if (timerRef === null) {
            timerRef = setInterval(() => {
                pendingElapsed = Date.now() - startedAt;
            }, PENDING_RATE_TICK_MS);
        }
        return stop;
    });

    let pendingRate = $derived(pending ? formatReasoningRate(generatedChars({ reasoningChars: reasoningPending!.chars, content, toolCalls }), pendingElapsed) : '');

    // Withheld text opens on a click, never on its own. The heuristic belongs to the uncollapsed wire, where
    // the text was sent unasked: there it opens what reads at a glance.
    let reasoningExpanded = $derived(
        reasoningExpandedOverride !== undefined
            ? reasoningExpandedOverride
            : !collapseReasoning && !!effectiveReasoning && effectiveReasoning !== '[HIDDEN]' && ((effectiveReasoning.length <= 200 && !content) || (toolCalls.length > 0 && !content) || (isStreaming && toolCalls.length === 0))
    );

    async function handleReasoningToggle() {
        const nextExpanded = !reasoningExpanded;
        if (onReasoningToggle) onReasoningToggle(nextExpanded);

        if (!nextExpanded) {
            return;
        }
        if (withheld && messageId && projectId && taskId && !resolvedReasoningOverride) {
            reasoningLoading = true;
            try {
                const fullMsg = await getTaskMessageFull(projectId, taskId, messageId);
                if (onReasoningResolved) onReasoningResolved(fullMsg.reasoning_content || '');
            } catch (e) {
                console.error('Failed to fetch full reasoning:', e);
            } finally {
                reasoningLoading = false;
            }
        }
    }
</script>

{#if pending}
    <div class="reasoning-pending" role="status">
        <Spinner size={12} decorative />
        <span class="reasoning-pending-label">{t('chat.reasoning.processing')}{#if pendingRate} · <span aria-hidden="true">{pendingRate}</span>{/if}</span>
    </div>
{:else if showReasoningToggle}
    <div class="reasoning-block" class:expanded={reasoningExpanded}>
        <button class="reasoning-toggle" onclick={handleReasoningToggle} aria-expanded={reasoningExpanded} title={reasoningExpanded ? t('chat.reasoning.hide') : t('chat.reasoning.show')} disabled={reasoningLoading}>
            <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                <path d="M12 3l1.5 4.5L18 9l-4.5 1.5L12 15l-1.5-4.5L6 9l4.5-1.5L12 3z"/>
            </svg>
            {reasoningExpanded ? t('chat.reasoning.hide') : t('chat.reasoning.show')}
        </button>
        {#if reasoningExpanded}
            {#if reasoningLoading}
                <div class="reasoning-content reasoning-loading">{t('chat.reasoning.loading')}</div>
            {:else if effectiveReasoning && effectiveReasoning !== '[HIDDEN]'}
                <div class="reasoning-content">{effectiveReasoning}</div>
            {/if}
        {/if}
    </div>
{/if}

<style>
    .reasoning-block {
        margin-bottom: 6px;
    }
    /* The collapsed turn's stand-in for the text: same corner of the entry, nothing to click. */
    .reasoning-pending {
        display: flex;
        align-items: center;
        gap: 6px;
        margin-bottom: 6px;
        padding: 2px 6px;
        color: var(--color-text-tertiary);
        font-size: var(--text-xs);
    }
    .reasoning-toggle {
        display: inline-flex;
        align-items: center;
        gap: 4px;
        background: none;
        border: none;
        color: var(--color-text-tertiary);
        font-size: var(--text-xs);
        padding: 2px 6px;
        border-radius: var(--radius-sm);
        transition: all var(--dur-base) ease;
    }
    .reasoning-toggle:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    /* Disabled while its own reasoning is loading, so the cursor says wait, not the global not-allowed. */
    .reasoning-toggle:disabled {
        cursor: wait;
    }
    .reasoning-content {
        margin-top: 4px;
        padding: 8px 12px;
        background: var(--color-surface-0);
        border-radius: var(--radius-sm);
        font-size: var(--text-sm);
        line-height: 1.5rem;
        color: var(--color-text-secondary);
        white-space: pre-wrap;
        font-style: italic;
    }
    .reasoning-loading {
        color: var(--color-text-tertiary);
    }
</style>
