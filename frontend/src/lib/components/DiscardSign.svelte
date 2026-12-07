<!--
    The discard shape has one home, so every control offering the action draws this one geometry. It is not
    the trash can of `discard.svg`, this app's Delete shape: a discard puts a tracked path back to HEAD.
-->
<script lang="ts">
    let { size }: { size: number } = $props();
</script>

<svg width={size} height={size} viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M10.9 3.9A5 5 0 1 0 13 8"/><path d="m11.3 9.9 1.7-1.9 1.7 1.9"/></svg>
