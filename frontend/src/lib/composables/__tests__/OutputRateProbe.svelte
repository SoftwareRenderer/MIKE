<script lang="ts">
    import { useOutputRate } from '../use-output-rate.svelte';

    /**
     * Test-only: the rule under test is an `$effect`, and when it first runs is part of the rule.
     * `Chat/TurnWorking.svelte` registers the same composable.
     */
    let { stretch = 'producing', chars = 0, waitedSince = null }: { stretch?: string | null; chars?: number; waitedSince?: number | null } = $props();

    const rate = useOutputRate(
        () => stretch,
        (which) => (which === 'producing' ? chars : 0),
        (which) => (which === 'waiting' ? waitedSince : null),
    );
</script>

<span class="waited">{rate.waited}</span>
<span class="priced">{rate.priced}</span>
