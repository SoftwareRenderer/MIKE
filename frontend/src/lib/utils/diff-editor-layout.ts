/**
 * How wide the Task View diff column has to be for the inline file editor to be worth showing inside it.
 */

/**
 * Below this rendered diff-column width, opening a file from a diff line maximizes the editor.
 *
 * @knipignore The maximizing decision is asserted on both sides of this width.
 */
export const DIFF_EDITOR_FULLSCREEN_MAX_WIDTH = 900;

/**
 * shouldAutoFullscreenDiffEditor answers whether a click on a diff line maximizes the editor it opens.
 *
 * `enabled` is this browser's "Auto maximize code viewer" preference. The click that opens a file reads
 * it, so turning it off affects the next file, not one already open.
 *
 * `widthPx` is the rendered diff column, so the Context/Chat resize handles count, not only the window.
 * Mobile never maximizes: its tabs already give the panel the whole window. A hidden column measures 0,
 * which says the width is unknown, so the editor stays inline.
 */
export function shouldAutoFullscreenDiffEditor(widthPx: number, isMobile: boolean, enabled: boolean): boolean {
    if (!enabled) return false;
    if (isMobile) return false;
    if (!(widthPx > 0)) return false;
    return widthPx < DIFF_EDITOR_FULLSCREEN_MAX_WIDTH;
}
