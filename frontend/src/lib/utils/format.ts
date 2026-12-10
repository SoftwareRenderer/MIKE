/**
 * format.ts holds the shared text and number formatting.
 *
 * Number formatting here follows the ACTIVE locale (`$lib/i18n/runtime.svelte`), never the browser
 * default, and never a value cached against an older locale. Currency stays USD throughout — this is
 * grouping and symbol shape, not currency conversion.
 */
import { activeLocale } from '$lib/i18n/runtime.svelte';

/**
 * escapeHtml escapes the HTML special characters of a string. Quotes are included so the result is safe
 * in an attribute as well as a text node — callers build HTML strings that carry `class="…"` attributes
 * next to the escaped content.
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
 * truncate is the one shortening of text for display: past `max` characters the string is cut and the
 * house ellipsis ends it. `max` counts the characters of the input, so the result runs one longer — the
 * ellipsis is the mark that a cut happened, not more text to budget for. Anything shorter comes back
 * untouched, so a call site never asks whether the text fit.
 *
 * A truncation of something other than plain text is not this function's: a path is elided in its middle
 * by `truncatePath`, a diff file is cut by row count by `truncateIndex`, and a tool result is capped in
 * bytes rather than characters.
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
 * Sizes here are file contents, counted in 1024-byte blocks, so the units are binary even though the
 * label reads "KB"/"MB".
 */
export function formatBytes(bytes: number): string {
    if (bytes < 1024) return `${compactNumber(bytes, 0)} B`;
    if (bytes < 1024 * 1024) return `${compactNumber(bytes / 1024, 1)} KB`;
    return `${compactNumber(bytes / (1024 * 1024), 1)} MB`;
}

/**
 * formatMB is memory in whole megabytes, grouped per the active locale: 13624 → "13,624 MB".
 *
 * formatBytes compacts to one decimal for file sizes, and memory-stats' formatMemoryLimitMB answers
 * "No limit" for 0 and prints a project's cap ungrouped. A ceiling an operator compares against
 * installed RAM is neither of those.
 */
export function formatMB(mb: number): string {
    return new Intl.NumberFormat(activeLocale(), { maximumFractionDigits: 0 }).format(mb) + ' MB';
}

/**
 * compactNumber renders a number in the active locale without digit grouping, at `digits` decimals. It
 * is what makes `formatTokens` and `formatBytes` locale-aware without changing their shape: the decimal
 * separator localizes ("1,2K" in `de`) while the mantissa stays a scale, not an amount — grouping
 * inside a compact number ("1,000.0K") would be wrong, and `999_999 → "1000.0K"` is a pinned output.
 * `toFixed` runs first, then the reprint, so no second rounding step can move a value a tenth.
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
 * and French. The cache is keyed by the locale each symbol was derived from, so a language change
 * cannot leave a stale one behind.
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
 * formatCost formats a USD cost with locale-aware grouping: 4 decimals below $1, 2 above. A
 * non-positive cost renders as `empty` ("" for the chat badge's "hide the cost entirely" semantics, "-"
 * for the stats table's "no data" cell).
 *
 * One ICU currency format does the whole job — symbol, placement, grouping, decimal separator — because
 * assembling them by hand is how a prefix-only symbol ends up in front of an amount in a language that
 * writes it after. The digits rule goes through `Intl`: `toFixed` first, then print at exactly that many
 * decimals, so one rounding step decides.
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
