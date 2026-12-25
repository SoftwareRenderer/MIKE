<script lang="ts">
    import { getTaskMessageFull } from '$lib/api';
    import { t } from '$lib/i18n';
    import Spinner from '$lib/components/Spinner.svelte';
    import { formatReasoningRate, generatedChars } from '$lib/utils/reasoning-rate';
    import { useOutputRate } from '$lib/composables/use-output-rate.svelte';
    import type { ToolCallInfo } from '$lib/types';

    interface Props {
        reasoningContent?: string;
        hasReasoning?: boolean;
        /** The prop of the same name on ChatEntry. */
        reasoningRowId?: string;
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
        reasoningPending?: { chars: number };
        /** `collapse_reasoning`: the reasoning text is meant to be read on demand, so no row opens by
         * itself. */
        collapseReasoning?: boolean;
    }

    let { reasoningContent, hasReasoning = false, reasoningRowId, projectId, taskId, isStreaming = false, toolCalls = [], content = '', reasoningExpandedOverride, onReasoningToggle, resolvedReasoningOverride, onReasoningResolved, reasoningPending, collapseReasoning = false }: Props = $props();

    // The text the server withheld is being fetched.
    let reasoningLoading = $state(false);

    /** The fetched text wins over the prop's. */
    let effectiveReasoning = $derived(resolvedReasoningOverride ?? reasoningContent);

    /** The row reasoned and nothing was sent — redacted by the read, or held back by the collapse. */
    let withheld = $derived(!effectiveReasoning || effectiveReasoning === '[HIDDEN]');

    /** readFrom is where a withheld row's text is read back from, or null when nothing can answer for it.
     * It is the row the frames named, never the entry id this browser made. */
    let readFrom = $derived(
        reasoningRowId && projectId && taskId ? { projectId, taskId, rowId: reasoningRowId } : null
    );

    /** showReasoningToggle is whether a click has anything to show: text in hand, or a row to read back. A
     * read already made is the last word, so one that answered with no text retires the toggle. */
    let showReasoningToggle = $derived(
        !withheld || (hasReasoning && !!readFrom && resolvedReasoningOverride === undefined)
    );

    /** Thinking that is arriving but not shown: the count says what is happening and how fast. */
    let pending = $derived(isStreaming && withheld && !!reasoningPending && reasoningPending.chars > 0);

    // Priced on a tick rather than on the count frame: see `formatReasoningRate`. The sample is taken when the
    // count first arrives, so an entry that spans calls prices only this one.
    const thinking = useOutputRate(
        () => (pending ? 'thinking' : null),
        () => generatedChars({ reasoningChars: reasoningPending?.chars ?? 0, content, toolCalls }),
    );

    let pendingRate = $derived(pending ? formatReasoningRate(thinking.priced, thinking.waited) : '');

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
        if (withheld && readFrom && !resolvedReasoningOverride) {
            reasoningLoading = true;
            try {
                const fullMsg = await getTaskMessageFull(readFrom.projectId, readFrom.taskId, readFrom.rowId);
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
    <div class={["reasoning-block", (reasoningExpanded) && 'expanded']}>
        <button class="reasoning-toggle chip-btn" onclick={handleReasoningToggle} aria-expanded={reasoningExpanded} title={reasoningExpanded ? t('chat.reasoning.hide') : t('chat.reasoning.show')} disabled={reasoningLoading}>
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
    /* The chip it wears is `.chip-btn` in `styles/shared.css`; this is how the toggle sits and its size. */
    .reasoning-toggle {
        display: inline-flex;
        align-items: center;
        gap: 4px;
        font-size: var(--text-xs);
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
