<script lang="ts">
    import FileEditor from '../FileEditor.svelte';

    /**
     * Test-only wrapper that owns the pane's saved offset and whether its tab is the shown one, so a test
     * can change either after the pane was built. A rerender cannot: it re-runs every effect in `FileEditor`.
     */
    let { projectId, projectPath, filePath, initiallyShown, register }: {
        projectId: string;
        projectPath: string;
        filePath: string;
        /** Whether this tab is the shown one when the pane mounts. */
        initiallyShown: boolean;
        register: (controls: { top: (value: number) => void; shown: (value: boolean) => void }) => void;
    } = $props();

    let top = $state(0);
    // svelte-ignore state_referenced_locally — the mount value is the state the test then moves.
    let shown = $state(initiallyShown);

    // svelte-ignore state_referenced_locally — the setters are meant to close over this instance's state.
    register({
        top: (value) => { top = value; },
        shown: (value) => { shown = value; },
    });
</script>

<FileEditor
    {projectId}
    {projectPath}
    {filePath}
    targetLine={0}
    initialScrollTop={top}
    active={shown}
    onClose={() => {}}
/>
