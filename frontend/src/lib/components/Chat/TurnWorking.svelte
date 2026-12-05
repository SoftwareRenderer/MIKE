<!--
    The row a folded run shows while it is busy. It names one of two states: the run produces what the line hides
    (`chat.fold.processing`, beside the rate averaged over this wait), or a call the line hides is still running
    (`chat.fold.waitingForTools`, beside the time the oldest open call has been open). Both report a run that is
    busy with what the reader cannot see. Neither reports the model thinking.

    The component renders a fragment, so the caller owns the row element. Only the line under the conversation
    asks for the waiting state: a run that the reader opened shows the card of each open call, and that card
    carries its own spinner and elapsed time. The row mounts only while one state holds, so each producing period
    averages its own wait.
-->
<script lang="ts">
    import { t } from '$lib/i18n';
    import Spinner from '$lib/components/Spinner.svelte';
    import { formatElapsed } from '$lib/utils/format-time';
    import { formatReasoningRate, generatedChars } from '$lib/utils/reasoning-rate';
    import type { ToolCallInfo } from '$lib/types';

    /** RATE_TICK_MS is how often the clock is re-read. The rate averages the whole wait, so it cannot move
     *  within half a second. */
    const RATE_TICK_MS = 500;

    interface Props {
        /** toolCalls holds every call of the run, including those with a card of their own: their argument text
         *  was generated too. */
        toolCalls?: ToolCallInfo[];
        reasoningChars?: number;
        /** content is the run's own text, which `generatedChars()` counts into the rate. A row that has any is
         *  never shown as producing: its bubble and cursor already report the run as running. */
        content?: string;
        /** True while an open call of the run is still running. This row then reports the waiting state, and the
         *  producing state when it is false. */
        waiting?: boolean;
        /** When the oldest open call began. No value means no open call reported one, so the wait is timed from
         *  the moment this row was shown — the clock the rate averages over. */
        waitedSince?: number | null;
    }

    let { toolCalls = [], reasoningChars = 0, content = '', waiting = false, waitedSince = null }: Props = $props();

    let elapsed = $state(0);
    // Not $state: an effect that reads the clock it writes would re-run itself.
    let startedAt: number | null = null;
    let timerRef: ReturnType<typeof setInterval> | null = null;

    // An open call reports its own start. Producing has no such report, so its row times the wait it is shown for.
    // This effect reads `waitedSince`, so the counter starts again when the oldest open call changes.
    $effect(() => {
        if (startedAt === null) startedAt = Date.now();
        const began = waiting ? waitedSince ?? startedAt : startedAt;
        elapsed = Date.now() - began;
        if (timerRef === null) {
            timerRef = setInterval(() => {
                elapsed = Date.now() - began;
            }, RATE_TICK_MS);
        }
        return () => {
            if (timerRef !== null) {
                clearInterval(timerRef);
                timerRef = null;
            }
        };
    });

    let rate = $derived(formatReasoningRate(generatedChars({ reasoningChars, content, toolCalls }), elapsed));
</script>

<Spinner size={12} decorative />
{#if waiting}
    <span class="turn-working-part">{t('chat.fold.waitingForTools')}</span>
    <!-- Not announced: this number changes every half second. -->
    <span class="turn-working-part" aria-hidden="true">{formatElapsed(elapsed)}</span>
{:else}
    <span class="turn-working-part">{t('chat.fold.processing')}</span>
    {#if rate}
        <span class="turn-working-part" aria-hidden="true">{rate}</span>
    {/if}
{/if}

<style>
    .turn-working-part + .turn-working-part::before {
        content: '·';
        margin-right: 6px;
    }
</style>
