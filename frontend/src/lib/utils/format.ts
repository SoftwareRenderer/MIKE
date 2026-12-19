/**
 * Shared text and number formatting.
 *
 * Number formatting follows the ACTIVE locale (`$lib/i18n/runtime.svelte`), never the browser default,
 * and never a value cached against an older locale. Currency stays USD throughout — this is grouping
 * and symbol shape, not conversion.
 */
import { activeLocale } from '$lib/i18n/runtime.svelte';

/**
 * escapeHtml escapes the HTML special characters of a string. Quotes are included so the result is safe
 * in an attribute as well as a text node.
 */
export function escapeHtml(text: string): string {
    return text
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&#39;');
}

/**
 * truncate is the one shortening of plain text for display: past `max` characters the string is cut and
 * the house ellipsis ends it. `max` counts the characters of the input, so the result runs one longer —
 * the ellipsis marks the cut, it is not more text to budget for. Shorter text comes back untouched.
 * A path is elided by `truncatePath`, a diff file by `truncateIndex`, a tool result in bytes.
 */
export function truncate(text: string, max: number): string {
    return text.length > max ? text.slice(0, max) + '…' : text;
}

/** formatTokens is the compact token count: 1234 → "1.2K", 2500000 → "2.5M", 999 → "999". */
export function formatTokens(n: number): string {
    if (n >= 1_000_000) return compactNumber(n / 1_000_000, 1) + 'M';
    if (n >= 1_000) return compactNumber(n / 1_000, 1) + 'K';
    return compactNumber(n, 0);
}

/**
 * formatBytes is a byte count with a binary unit: 900 → "900 B", 2048 → "2.0 KB", 5 MiB → "5.0 MB".
 * Sizes here are file contents counted in 1024-byte blocks, so the units are binary although the label
 * reads "KB"/"MB".
 */
export function formatBytes(bytes: number): string {
    if (bytes < 1024) return `${compactNumber(bytes, 0)} B`;
    if (bytes < 1024 * 1024) return `${compactNumber(bytes / 1024, 1)} KB`;
    return `${compactNumber(bytes / (1024 * 1024), 1)} MB`;
}

/**
 * formatMB is memory in whole megabytes, grouped per the active locale: 13624 → "13,624 MB". A ceiling
 * the operator compares against installed RAM, so it is neither `formatBytes`' one-decimal compaction
 * nor memory-stats' ungrouped cap.
 */
export function formatMB(mb: number): string {
    return new Intl.NumberFormat(activeLocale(), { maximumFractionDigits: 0 }).format(mb) + ' MB';
}

/**
 * compactNumber renders a number in the active locale without digit grouping, at `digits` decimals. The
 * decimal separator localizes ("1,2K" in `de`) while the mantissa stays a scale: grouping inside a
 * compact number ("1,000.0K") would be wrong, and `999_999 → "1000.0K"` is a pinned output. `toFixed`
 * runs before the reprint, so one rounding step decides.
 */
function compactNumber(value: number, digits: number): string {
    return Number(value.toFixed(digits)).toLocaleString(activeLocale(), {
        minimumFractionDigits: digits,
        maximumFractionDigits: digits,
        useGrouping: false,
    });
}

/**
 * usdSymbol is the bare USD symbol of the active locale ("$", "US$", "$US"), for decorating a form
 * field. `formatCost` does not use it: ICU places that symbol, which puts it after the amount in German
 * and French. The cache is keyed by the locale each symbol came from.
 */
const usdSymbolByLocale = new Map<string | undefined, string>();
export function usdSymbol(): string {
    const locale = activeLocale();
    const cached = usdSymbolByLocale.get(locale);
    if (cached !== undefined) return cached;
    const parts = new Intl.NumberFormat(locale, {
        style: 'currency',
        currency: 'USD',
        minimumFractionDigits: 2,
        maximumFractionDigits: 2,
    }).formatToParts(1);
    const symbol = parts.find(p => p.type === 'currency')?.value || '$';
    usdSymbolByLocale.set(locale, symbol);
    return symbol;
}

/**
 * formatCost formats a USD cost with locale-aware grouping: 4 decimals below $1, 2 above. A non-positive
 * cost renders as `empty` ("" hides the cost, "-" is a "no data" cell).
 *
 * One ICU currency format does symbol, placement, grouping and decimal separator, because assembling
 * them by hand is how a prefix-only symbol ends up in front of an amount in a language that writes it
 * after. `toFixed` runs first, then print at exactly that many decimals.
 */
export function formatCost(cost: number, empty = ''): string {
    if (cost <= 0) return empty;
    const digits = cost < 1 ? 4 : 2;
    return new Intl.NumberFormat(activeLocale(), {
        style: 'currency',
        currency: 'USD',
        minimumFractionDigits: digits,
        maximumFractionDigits: digits,
    }).format(Number(cost.toFixed(digits)));
}
