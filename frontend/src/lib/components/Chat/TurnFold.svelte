<!--
    The one line that replaces a folded turn: the counted tool cards and reasoning the reader is not looking
    at. The line is the only way back to them, so it opens on a click.

    The count is the anchor and the spinner row is the transient one, so they are separate rows of the same
    button: the count keeps its place while the wait is announced and forgotten.

    `chat.fold.processing` says the turn is producing what the line hides. It does not say the model is thinking.
-->
<script lang="ts">
    import { t } from '$lib/i18n';
    import Spinner from '$lib/components/Spinner.svelte';
    import Icon from '$lib/components/Icon.svelte';
    import gearIcon from '$lib/assets/icons/gear.svg?raw';
    import { formatReasoningRate, generatedChars } from '$lib/utils/reasoning-rate';
    import type { ToolCallInfo } from '$lib/types';

    /** The rate averages the whole wait, so it cannot move within half a second. */
    const RATE_TICK_MS = 500;

    interface Props {
        count: number;
        /** The run's FoldRow.toolCalls: calls with a card of their own included, because their argument
         *  text was generated too. */
        toolCalls?: ToolCallInfo[];
        reasoningChars?: number;
        content?: string;
        /** The run's FoldRow.working. */
        working: boolean;
        expanded: boolean;
        onToggle: () => void;
    }

    let { count, toolCalls = [], reasoningChars = 0, content = '', working, expanded, onToggle }: Props = $props();

    let elapsed = $state(0);
    // Not $state: an effect that reads the clock it writes would re-run itself.
    let startedAt: number | null = null;
    let timerRef: ReturnType<typeof setInterval> | null = null;

    // The line times its own wait. Nothing reports when the run began producing what the line hides, and the
    // rate must average the wait the reader has seen.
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
    {#if count > 0}
        <span class="turn-fold-row turn-fold-count"><Icon src={gearIcon} width={12} height={12} />{t('chat.fold.toolsUsed', { count })}</span>
    {/if}
    {#if working}
        <span class="turn-fold-row turn-fold-working">
            <Spinner size={12} decorative />
            <span class="turn-fold-part">{t('chat.fold.processing')}</span>
            {#if rate}
                <span class="turn-fold-part" aria-hidden="true">{rate}</span>
            {/if}
        </span>
    {/if}
</button>

<style>
    .turn-fold {
        display: flex;
        flex-direction: column;
        align-items: flex-start;
        gap: 2px;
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
    /* Each row stands alone, so appearing or disappearing never moves the other one. */
    .turn-fold-row {
        display: flex;
        align-items: center;
        gap: 6px;
    }
    .turn-fold-part + .turn-fold-part::before {
        content: '·';
        margin-right: 6px;
    }
    .turn-fold-count {
        gap: 4px;
    }
</style>
