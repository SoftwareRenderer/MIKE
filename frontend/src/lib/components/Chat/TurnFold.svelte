<!--
    The one line that replaces a folded turn: the counted tool cards and reasoning the reader is not looking
    at. The line is the only way back to them, so it opens on a click.

    The count is the anchor and the spinner row is the transient one, so they are separate rows of the same
    button: the count keeps its place while the wait is announced and forgotten.
-->
<script lang="ts">
    import { t } from '$lib/i18n';
    import Icon from '$lib/components/Icon.svelte';
    import gearIcon from '$lib/assets/icons/gear.svg?raw';
    import TurnWorking from './TurnWorking.svelte';
    import type { ToolCallInfo } from '$lib/types';

    interface Props {
        count: number;
        /** The run's FoldRow.toolCalls: calls with a card of their own included, because their argument
         *  text was generated too. */
        toolCalls?: ToolCallInfo[];
        reasoningChars?: number;
        content?: string;
        /** The run's FoldRow.working. */
        working: boolean;
        expanded: boolean;
        onToggle: () => void;
    }

    let { count, toolCalls = [], reasoningChars = 0, content = '', working, expanded, onToggle }: Props = $props();
</script>

<button type="button" class="turn-fold" onclick={onToggle} aria-expanded={expanded} title={expanded ? t('chat.fold.hide') : t('chat.fold.show')}>
    {#if count > 0}
        <span class="turn-fold-row turn-fold-count"><Icon src={gearIcon} width={12} height={12} />{t('chat.fold.toolsUsed', { count })}</span>
    {/if}
    {#if working}
        <span class="turn-fold-row turn-fold-working"><TurnWorking {toolCalls} {reasoningChars} {content} /></span>
    {/if}
</button>

<style>
    .turn-fold {
        display: flex;
        flex-direction: column;
        align-items: flex-start;
        gap: 2px;
        margin: 2px 0 6px;
        padding: 2px 6px;
        border: none;
        border-radius: var(--radius-sm);
        background: none;
        color: var(--color-text-tertiary);
        font: inherit;
        font-size: var(--text-xs);
        cursor: pointer;
        transition: background var(--dur-base) ease, color var(--dur-base) ease;
    }
    .turn-fold:hover {
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    /* Each row stands alone, so appearing or disappearing never moves the other one. */
    .turn-fold-row {
        display: flex;
        align-items: center;
        gap: 6px;
    }
    .turn-fold-count {
        gap: 4px;
    }
</style>
