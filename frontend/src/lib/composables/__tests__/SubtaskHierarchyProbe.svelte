<script lang="ts">
    import type { Task } from '$lib/types';
    import { useSubtaskHierarchy } from '../use-subtask-hierarchy.svelte';

    /**
     * Test-only: a real component instance, because the composable under test keeps its state in
     * `$derived` and `$effect` and needs a component effect scope to run them in.
     */
    let { tasks, target }: { tasks: Task[]; target: string } = $props();

    let hierarchy = useSubtaskHierarchy(() => tasks, () => undefined);
</script>

<button class="toggle" onclick={() => hierarchy.toggleTaskExpanded(target)}>toggle</button>
