<!--
    The put-back shape has one home, so every control that returns work draws this one geometry: the
    editor's Undo, the changes panel's discard, and a diff block's revert. It is not the trash can of
    `discard.svg`, this app's Delete shape: a discard puts a tracked path back to HEAD.
-->
<script lang="ts">
    let { size }: { size: number } = $props();
</script>

<svg width={size} height={size} viewBox="0 0 16 16" fill="none" aria-hidden="true"><path d="M6 2.7 2.7 6 6 9.3" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/><path d="M2.7 6h7a3.7 3.7 0 0 1 0 7.4H7.4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/></svg>
