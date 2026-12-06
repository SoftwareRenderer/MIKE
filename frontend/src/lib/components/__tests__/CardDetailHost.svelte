<script lang="ts">
    // CardDetailHost renders CardDetail with one of two tasks. Svelte 5 components have no `$set`, and the
    // task view keeps the component mounted across a task switch, so `register` hands the test the move.
    import CardDetail from '$lib/components/CardDetail.svelte';
    import type { Task } from '$lib/types';

    let { taskA, taskB, floating = false, register = () => {} }: {
        taskA: Task;
        taskB: Task;
        floating?: boolean;
        register?: (showNext: () => void) => void;
    } = $props();

    let showingB = $state(false);
    const current = $derived(showingB ? taskB : taskA);
    $effect(() => { register(() => { showingB = true; }); });
</script>

<CardDetail task={current} {floating} onClose={() => {}} />
