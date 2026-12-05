<!--
    The spinner row a producing run shows: `chat.fold.processing` and the rate averaged over the wait this screen
    has seen. The words say the run is producing what the reader cannot see, not that the model is thinking.

    The component renders a fragment, so the caller owns the row element: the fold line and the line under the
    conversation each wrap it in their own row. It mounts only while the run produces, so each stretch of
    producing averages its own wait.
-->
<script lang="ts">
    import { t } from '$lib/i18n';
    import Spinner from '$lib/components/Spinner.svelte';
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
         *  never shown: its bubble and cursor already say the run is running. */
        content?: string;
    }

    let { toolCalls = [], reasoningChars = 0, content = '' }: Props = $props();

    let elapsed = $state(0);
    // Not $state: an effect that reads the clock it writes would re-run itself.
    let startedAt: number | null = null;
    let timerRef: ReturnType<typeof setInterval> | null = null;

    // Nothing reports when the run began producing, so the row times the wait it is shown for.
    $effect(() => {
        if (startedAt === null) startedAt = Date.now();
        const began = startedAt;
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
<span class="turn-working-part">{t('chat.fold.processing')}</span>
{#if rate}
    <span class="turn-working-part" aria-hidden="true">{rate}</span>
{/if}

<style>
    .turn-working-part + .turn-working-part::before {
        content: '·';
        margin-right: 6px;
    }
</style>
