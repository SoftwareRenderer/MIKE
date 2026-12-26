import { useClickOutside } from './use-click-outside.svelte';

export interface PathTooltipPosition {
    top: number;
    left: number;
}

interface PathTooltipOptions {
    text: () => string;
    isMobile: () => boolean;
    anchor: () => HTMLSpanElement | null | undefined;
    tooltip: () => HTMLDivElement | null | undefined;
}

const VISIBLE_MS = 2500;
const COPIED_MS = 1500;
const MARGIN = 8;

export function usePathTooltip(opts: PathTooltipOptions) {
    let position = $state<PathTooltipPosition | null>(null);
    let copied = $state(false);
    let visibleTimer: ReturnType<typeof setTimeout> | null = null;
    let copiedTimer: ReturnType<typeof setTimeout> | null = null;

    function clear() {
        if (visibleTimer) {
            clearTimeout(visibleTimer);
            visibleTimer = null;
        }
        if (copiedTimer) {
            clearTimeout(copiedTimer);
            copiedTimer = null;
        }
        window.removeEventListener('resize', clear);
        window.removeEventListener('orientationchange', clear);
        position = null;
        copied = false;
    }

    function armVisibleTimer() {
        if (visibleTimer) clearTimeout(visibleTimer);
        visibleTimer = setTimeout(clear, VISIBLE_MS);
    }

    useClickOutside(() => opts.anchor(), () => clear(), {
        event: 'pointerdown',
        capture: true,
        alsoInside: () => [opts.tooltip()],
    });

    function handleTap() {
        const text = opts.text();
        if (!opts.isMobile() || !text) return;
        if (position) {
            clear();
            return;
        }
        const rect = opts.anchor()?.getBoundingClientRect();
        if (!rect) return;

        const estimatedWidth = Math.min(360, window.innerWidth * 0.8);
        const left = Math.max(MARGIN, Math.min(rect.left, window.innerWidth - MARGIN - estimatedWidth));
        position = { top: rect.bottom + 6, left };
        armVisibleTimer();
        window.addEventListener('resize', clear);
        window.addEventListener('orientationchange', clear);

        // Clamp against the rendered width after the tooltip has laid out.
        requestAnimationFrame(() => {
            const tip = opts.tooltip();
            if (!tip || !position) return;
            const box = tip.getBoundingClientRect();
            if (box.right > window.innerWidth - MARGIN) {
                tip.style.left = `${Math.max(MARGIN, window.innerWidth - MARGIN - box.width)}px`;
            } else if (box.left < MARGIN) {
                tip.style.left = `${MARGIN}px`;
            }
        });
    }

    async function copy() {
        const text = opts.text();
        if (!text) return;
        try {
            if (navigator.clipboard?.writeText) {
                await navigator.clipboard.writeText(text);
            } else {
                const textarea = document.createElement('textarea');
                textarea.value = text;
                textarea.style.position = 'fixed';
                textarea.style.opacity = '0';
                document.body.appendChild(textarea);
                textarea.select();
                document.execCommand('copy');
                textarea.remove();
            }
            copied = true;
            if (copiedTimer) clearTimeout(copiedTimer);
            copiedTimer = setTimeout(() => { copied = false; }, COPIED_MS);
            armVisibleTimer();
        } catch {
            // Keep the tooltip open so a denied clipboard can be retried.
        }
    }

    $effect(() => () => clear());

    return {
        get position() { return position; },
        get copied() { return copied; },
        handleTap,
        copy,
    };
}
