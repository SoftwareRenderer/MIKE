<!--
    The row a folded run shows while it is busy. It names one of two states: the run produces what the line hides
    (`chat.fold.processing`, beside the rate averaged over this wait), or a call the line hides is still running
    (`chat.fold.waitingForTools`, beside the time the oldest open call has been open). Both report a run that is
    busy with what the reader cannot see. Neither reports the model thinking.

    The component renders a fragment, so the caller owns the row element. Only the line under the conversation
    asks for the waiting state: a run that the reader opened shows the card of each open call, and that card
    carries its own spinner and elapsed time.
-->
<script lang="ts">
    import { t } from '$lib/i18n';
    import Spinner from '$lib/components/Spinner.svelte';
    import { formatElapsed } from '$lib/utils/format-time';
    import { formatReasoningRate, generatedChars } from '$lib/utils/reasoning-rate';
    import { useOutputRate } from '$lib/composables/use-output-rate.svelte';
    import type { ToolCallInfo } from '$lib/types';

    const PRODUCING = 'producing';
    const WAITING = 'waiting';

    interface Props {
        /** Every call of the run, those with a card of their own included: their argument text was generated
         *  too. */
        toolCalls?: ToolCallInfo[];
        reasoningChars?: number;
        /** The run's own text, which `generatedChars()` counts into the rate. A row with any is never shown as
         *  producing: its bubble and cursor already report the run as running. */
        content?: string;
        waiting?: boolean;
        /** When the oldest open call began. None means no open call reported one, so the waiting figure is timed
         *  from the moment this row was shown. */
        waitedSince?: number | null;
    }

    let { toolCalls = [], reasoningChars = 0, content = '', waiting = false, waitedSince = null }: Props = $props();

    // The fallback for an open call that reports no start of its own.
    const shownAt = Date.now();

    const busy = useOutputRate(
        () => (waiting ? WAITING : PRODUCING),
        (which) => (which === PRODUCING ? generatedChars({ reasoningChars, content, toolCalls }) : 0),
        (which) => (which === WAITING ? waitedSince ?? shownAt : null),
    );

    let rate = $derived(formatReasoningRate(busy.priced, busy.waited));
    let waited = $derived(formatElapsed(busy.waited));
</script>

<Spinner size={12} decorative />
{#if waiting}
    <span class="turn-working-part">{t('chat.fold.waitingForTools')}</span>
    <!-- Not announced: this number changes every half second. -->
    <span class="turn-working-part" aria-hidden="true">{waited}</span>
{:else}
    <span class="turn-working-part">{t('chat.fold.processing')}</span>
    {#if rate}
        <span class="turn-working-part" aria-hidden="true">{rate}</span>
    {/if}
{/if}

<style>
    /* The row of the status band these sit in has a fixed height, so a part clips rather than wrapping. */
    .turn-working-part {
        min-width: 0;
        overflow: hidden;
        white-space: nowrap;
        text-overflow: ellipsis;
    }
    .turn-working-part + .turn-working-part::before {
        content: '·';
        margin-right: 6px;
    }
</style>
