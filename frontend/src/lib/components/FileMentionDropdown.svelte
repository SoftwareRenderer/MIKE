<script lang="ts">
    import { Z } from '$lib/constants/z-layers';
    import { t } from '$lib/i18n';
    import { useClickOutside } from '$lib/composables/use-click-outside.svelte';

    interface Props {
        results: Array<{ path: string }>;
        position: { top: number; bottom: number; left: number; width: number } | null;
        activeIndex: number;
        onSelect: (path: string) => void;
        onClose: () => void;
    }

    let { results, position, activeIndex, onSelect, onClose }: Props = $props();

    let dropdownEl: HTMLUListElement | null = $state(null);
    let visible = $derived(position !== null && results.length > 0);

    // The box is anchored by its bottom edge, so it stays pinned to the input while its height
    // changes as results filter in and out. A box taller than the room above the input hangs below it.
    let dropdownBottom = $state(0);
    let dropdownLeft = $state(0);
    let dropdownWidth = $state(0);
    const MIN_WIDTH = 260;
    const MAX_WIDTH = 400;

    /**
     * placeMentionDropdown measures the box on the frame it opens: the box is rendered only while a
     * mention is being typed, so the element's own mount is the opening, and its removal is the closing
     * that used to reset the placement. The position is measured once on open and then locked, so a result
     * update moves nothing — and the lock is the attachment's own, because a box that is already placed
     * stays where it was put.
     */
    function placeMentionDropdown() {
        let placed = false;
        return (node: HTMLUListElement) => {
            if (placed) return;
            dropdownBottom = 0;
            dropdownLeft = 0;
            dropdownWidth = 0;
            const at = position;
            if (!at || results.length === 0) return;

            const raf = requestAnimationFrame(() => {
                const rect = node.getBoundingClientRect();
                const viewportWidth = window.innerWidth;
                const viewportHeight = window.innerHeight;

                // Lock width to the input width, clamped to [MIN, MAX].
                const width = Math.max(MIN_WIDTH, Math.min(MAX_WIDTH, at.width));
                dropdownWidth = width;

                // CSS `bottom` is distance from viewport bottom, so convert viewport coords.
                let bottom = viewportHeight - at.top;
                if (at.top - rect.height < 8) {
                    bottom = viewportHeight - at.bottom;
                }
                let left = at.left;
                if (left + width > viewportWidth - 8) {
                    left = viewportWidth - width - 8;
                }
                if (left < 8) left = 8;

                dropdownBottom = bottom;
                dropdownLeft = left;
                placed = true;
            });
            return () => cancelAnimationFrame(raf);
        };
    }

    function handleClick(path: string) {
        onSelect(path);
    }

    useClickOutside(() => dropdownEl, () => onClose(), { event: 'mousedown' });
</script>

{#if visible}
    <!-- One layer above the dialog: the caller mounts this outside `BaseModal` (a fixed element cannot
         escape its dialog's stacking context from inside), so its siblings include the overlay itself. -->
    <ul
        {@attach placeMentionDropdown()}
        class="mention-dropdown"
        bind:this={dropdownEl}
        style="position:fixed; bottom:{dropdownBottom}px; left:{dropdownLeft}px; width:{dropdownWidth}px; z-index:{Z.modalStacked};"
        role="listbox"
        aria-label={t('chat.mention.suggestionsAria')}
        onclick={(e) => e.stopPropagation()}
        onkeydown={(e) => { if (e.key === 'Escape') onClose(); }}
    >
        {#each results as result, i}
            <li
                class="mention-item"
                class:active={i === activeIndex}
                role="option"
                aria-selected={i === activeIndex}
                tabindex="-1"
                onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') e.preventDefault(); }}
                onclick={() => handleClick(result.path)}
            >
                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                    <path d="M14 2H6a2 2 0 00-2 2v16a2 2 0 002 2h12a2 2 0 002-2V8z"/>
                    <polyline points="14,2 14,8 20,8"/>
                </svg>
                <span class="mention-path">{result.path}</span>
            </li>
        {/each}
    </ul>
{/if}

<style>
    .mention-dropdown {
        max-height: 240px;
        overflow-y: auto;
        background: var(--color-surface-1);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        box-shadow: var(--shadow-popover);
        padding: 4px;
        margin: 0;
        list-style: none;
    }
    .mention-item {
        display: flex;
        align-items: center;
        gap: 8px;
        padding: 6px 10px;
        border-radius: var(--radius-sm);
        cursor: pointer;
        font-size: var(--text-sm);
        font-family: var(--font-mono, monospace);
        color: var(--color-text-secondary);
        transition: background var(--dur-fast) ease, color var(--dur-fast) ease;
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
    }
    .mention-item:hover,
    .mention-item.active {
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }
    .mention-item.active {
        outline: 1px solid rgb(from var(--color-accent) r g b / 0.27);
    }
    .mention-item svg {
        flex-shrink: 0;
        opacity: 0.5;
    }
    .mention-path {
        overflow: hidden;
        text-overflow: ellipsis;
    }

    @media (max-width: 768px) {
        .mention-dropdown {
            width: calc(100vw - 16px) !important;
        }
    }
</style>
