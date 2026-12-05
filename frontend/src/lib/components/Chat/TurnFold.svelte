<!--
    The one line that replaces a folded turn: the counted tool cards and reasoning the reader is not looking
    at. The line is the only way back to them, so it opens on a click.

    The count is the anchor and the wait is the transient row, so they are two buttons stacked in one column: the
    count keeps its place while the wait is announced and forgotten. Either one opens or shuts the run. Shut, the
    count names what the line hides; open, it names the click that shuts it again.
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

    let countLabel = $derived(expanded ? t('chat.fold.hideResults', { count }) : t('chat.fold.toolsUsed', { count }));
    let title = $derived(expanded ? t('chat.fold.hide') : t('chat.fold.show'));
</script>

<div class="turn-fold">
    {#if count > 0}
        <button type="button" class="turn-fold-row turn-fold-count chip-btn" onclick={onToggle} aria-expanded={expanded} {title}>
            <Icon src={gearIcon} width={12} height={12} />{countLabel}
        </button>
    {/if}
    {#if working}
        <button type="button" class="turn-fold-row turn-fold-working chip-btn" onclick={onToggle} aria-expanded={expanded} {title}>
            <TurnWorking {toolCalls} {reasoningChars} {content} />
        </button>
    {/if}
</div>

<style>
    /* The chip each row wears is `.chip-btn` in `styles/shared.css`; this is where the line sits and how its two
       rows lay out. */
    .turn-fold {
        display: flex;
        flex-direction: column;
        align-items: flex-start;
        gap: 2px;
        margin: 2px 0 6px;
    }
    /* Each row stands alone, so appearing or disappearing never moves the other one. */
    .turn-fold-row {
        display: flex;
        align-items: center;
        gap: 6px;
        font: inherit;
        font-size: var(--text-xs);
    }
    .turn-fold-count {
        gap: 4px;
    }
</style>
