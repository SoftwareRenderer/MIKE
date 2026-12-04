<!--
    The one line that replaces a folded turn: the tool cards and reasoning the reader is not looking at,
    counted, with a spinner while they are still being produced. It is the only way back to them, so it
    opens on a click.

    `chat.fold.processing` means the turn is producing what the line hides, not that the model is thinking.
-->
<script lang="ts">
    import { t } from '$lib/i18n';
    import Spinner from '$lib/components/Spinner.svelte';
    import { formatReasoningRate, generatedChars } from '$lib/utils/reasoning-rate';
    import type { ToolCallInfo } from '$lib/types';

    /** The figure is an average over the whole wait, so half a second is finer than it moves. */
    const RATE_TICK_MS = 500;

    interface Props {
        count: number;
        /** Every call of the turn, including the ones with a card of their own: the rate prices the
         *  argument text of all of them. */
        toolCalls?: ToolCallInfo[];
        reasoningChars?: number;
        content?: string;
        /** The turn is producing what this line hides. */
        working: boolean;
        expanded: boolean;
        onToggle: () => void;
    }

    let { count, toolCalls = [], reasoningChars = 0, content = '', working, expanded, onToggle }: Props = $props();

    let elapsed = $state(0);
    // Non-reactive: an effect that reads the clock it writes would loop on itself.
    let startedAt: number | null = null;
    let timerRef: ReturnType<typeof setInterval> | null = null;

    // The line times its own wait: nothing says when the turn began producing what the line hides, and the
    // rate averages over the wait the reader has seen.
    $effect(() => {
        const stop = () => {
            if (timerRef !== null) {
                clearInterval(timerRef);
                timerRef = null;
            }
        };
        if (!working) {
            stop();
            elapsed = 0;
            startedAt = null;
            return;
        }
        if (startedAt === null) startedAt = Date.now();
        const began = startedAt;
        elapsed = Date.now() - began;
        if (timerRef === null) {
            timerRef = setInterval(() => {
                elapsed = Date.now() - began;
            }, RATE_TICK_MS);
        }
        return stop;
    });

    let rate = $derived(working ? formatReasoningRate(generatedChars({ reasoningChars, content, toolCalls }), elapsed) : '');
</script>

<button type="button" class="turn-fold" onclick={onToggle} aria-expanded={expanded} title={expanded ? t('chat.fold.hide') : t('chat.fold.show')}>
    {#if working}
        <Spinner size={12} decorative />
        <span class="turn-fold-part">{t('chat.fold.processing')}</span>
    {/if}
    {#if count > 0}
        <span class="turn-fold-part">{t('chat.fold.toolsUsed', { count })}</span>
    {/if}
    {#if rate}
        <span class="turn-fold-part" aria-hidden="true">{rate}</span>
    {/if}
</button>

<style>
    .turn-fold {
        display: flex;
        align-items: center;
        gap: 6px;
        margin: 2px 0 6px;
        padding: 2px 6px;
        border: none;
        border-radius: var(--radius-sm);
        background: none;
        color: var(--color-text-tertiary);
        font: inherit;
        font-size: var(--text-xs);
        cursor: pointer;
        transition: background var(--dur-base) ease, color var(--dur-base) ease;
    }
    .turn-fold:hover {
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .turn-fold-part + .turn-fold-part::before {
        content: '·';
        margin-right: 6px;
    }
</style>
