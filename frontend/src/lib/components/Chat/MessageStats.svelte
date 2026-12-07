<script lang="ts">
    interface Props {
        /** The model this row's turn ran on, as the server named it. */
        name: string;
    }

    let { name }: Props = $props();
</script>

<div class="message-stats">
    <span class="stats-model-name">{name}</span>
</div>

<style>
    .message-stats {
        padding: 2px 4px 4px;
    }
    .stats-model-name {
        font-size: var(--text-xs);
        color: var(--color-text-secondary);
    }
</style>
