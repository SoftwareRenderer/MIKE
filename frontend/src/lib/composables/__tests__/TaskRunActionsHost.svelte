<script lang="ts">
    // TaskRunActionsHost mounts the review-bar composable with the deps a test supplies, and shows the four
    // flags as text so a press can be read back.
    import { untrack } from 'svelte';
    import { useTaskRunActions, type TaskRunActionDeps } from '$lib/composables/use-task-run-actions.svelte';

    // The test builds the deps once and never replaces them, so the snapshot is what the host means.
    let { deps }: { deps: TaskRunActionDeps } = $props();
    const actions = useTaskRunActions(untrack(() => deps));
</script>

<div>
    <button data-action="start" onclick={() => { void actions.start(); }}>start</button>
    <button data-action="stop" onclick={() => { void actions.stop(); }}>stop</button>
    <button data-action="commit" onclick={() => { void actions.commit(); }}>commit</button>
    <button data-action="move-to-done" onclick={() => { void actions.moveToDone(); }}>move-to-done</button>
    <button data-action="summarize" onclick={() => { void actions.summarize(); }}>summarize</button>
    <span data-flag="committing">{actions.committing}</span>
    <span data-flag="starting">{actions.starting}</span>
    <span data-flag="stopping">{actions.stopping}</span>
</div>
