/**
 * format-time.ts holds the shared time formatting.
 *
 * Everything user-facing here is locale-driven: phrases come from the i18n catalog, or from
 * `Intl.RelativeTimeFormat` when the active pack has no key for a rung, and dates and times go through
 * `Intl.DateTimeFormat` on the **active locale** — never the browser default, never a hardcoded English
 * string. See `$lib/i18n/runtime.svelte`.
 */
import { activeLocale, packText, t } from '$lib/i18n/runtime.svelte';
import type { MessageKey } from '$lib/i18n/en';

const DATE_TIME_OPTIONS = {
    year: 'numeric',
    month: 'numeric',
    day: 'numeric',
    hour: 'numeric',
    minute: 'numeric',
    second: 'numeric',
} satisfies Intl.DateTimeFormatOptions;
const DATE_OPTIONS = {
    year: 'numeric',
    month: 'numeric',
    day: 'numeric',
} satisfies Intl.DateTimeFormatOptions;
const TIME_OPTIONS = { hour: 'numeric', minute: '2-digit' } satisfies Intl.DateTimeFormatOptions;
const FULL_DATE_OPTIONS = { month: 'long', day: 'numeric', year: 'numeric' } satisfies Intl.DateTimeFormatOptions;
const SHORT_DATE_OPTIONS = { month: 'short', day: 'numeric', year: 'numeric' } satisfies Intl.DateTimeFormatOptions;
const CALENDAR_OPTIONS = { month: 'short', day: 'numeric' } satisfies Intl.DateTimeFormatOptions;
const CALENDAR_YEAR_OPTIONS = {
    month: 'short',
    day: 'numeric',
    year: 'numeric',
} satisfies Intl.DateTimeFormatOptions;
const WEEKDAY_OPTIONS = { weekday: 'long' } satisfies Intl.DateTimeFormatOptions;

// The locale is part of every key: switching packs must select formatters constructed for that locale.
const dateTimeFormatters = new Map<string | undefined, Map<string, Intl.DateTimeFormat>>();
const relativeTimeFormatters = new Map<string | undefined, Intl.RelativeTimeFormat>();

function dateTimeFormatter(
    locale: string | undefined,
    name: string,
    options: Intl.DateTimeFormatOptions,
): Intl.DateTimeFormat {
    let byName = dateTimeFormatters.get(locale);
    if (byName === undefined) {
        byName = new Map();
        dateTimeFormatters.set(locale, byName);
    }
    let formatter = byName.get(name);
    if (formatter === undefined) {
        formatter = new Intl.DateTimeFormat(locale, options);
        byName.set(name, formatter);
    }
    return formatter;
}

function relativeTimeFormatter(locale: string | undefined): Intl.RelativeTimeFormat {
    let formatter = relativeTimeFormatters.get(locale);
    if (formatter === undefined) {
        formatter = new Intl.RelativeTimeFormat(locale, { style: 'narrow' });
        relativeTimeFormatters.set(locale, formatter);
    }
    return formatter;
}

/** minutesSeconds is the `1m 30s` rung both duration answers end on: whole minutes, seconds only when nonzero. */
function minutesSeconds(totalSec: number): string {
    const min = Math.floor(totalSec / 60);
    const sec = totalSec % 60;
    return sec === 0 ? `${min}m` : `${min}m ${sec}s`;
}

/**
 * formatElapsed is elapsed milliseconds as "6s" or "1m 30s". It is not localized: those are unit
 * abbreviations, not phrases. The tool card's running-for line and the working row's waited figure are
 * pinned to this shape.
 */
export function formatElapsed(ms: number): string {
    const totalSec = Math.floor(ms / 1000);
    return totalSec < 60 ? `${totalSec}s` : minutesSeconds(totalSec);
}

/**
 * formatDuration is a tool call's duration as "342ms", "1.2s" or "15s". Same reasoning as
 * `formatElapsed`: abbreviations, not phrases. It reads the sub-second rung the elapsed counter has none
 * of, because a tool call that took 342ms is worth knowing.
 */
export function formatDuration(ms: number): string {
    if (ms >= 1000) {
        const totalSec = Math.floor(ms / 1000);
        if (totalSec >= 60) return minutesSeconds(totalSec);
        const sec = ms / 1000;
        if (sec >= 10) return `${Math.round(sec)}s`;
        return `${sec.toFixed(1)}s`;
    }
    return `${ms}ms`;
}

/**
 * RelativeTimeScale is how `timeAgo` phrases something older than a day.
 *
 * - `compact` keeps counting: 2w ago, 3mo ago, 1y ago. Right when the *age* is the fact (a commit lane,
 *   a sync indicator).
 * - `calendar` switches to the date itself: "Mar 4". Right when the *moment* is the fact and "23mo ago"
 *   answers a question nobody asked.
 */
export type RelativeTimeScale = 'compact' | 'calendar';

/** RelativeUnit is a unit `Intl.RelativeTimeFormat` knows, which is a rung `timeAgo` can count in. */
type RelativeUnit = 'second' | 'minute' | 'hour' | 'day' | 'week' | 'month' | 'year';

/**
 * relativePhrase is "N units ago" in the active locale, from one of two sources in order:
 *
 * 1. The active pack's `time.<unit>Ago` key — ICU is not always usable (French narrow renders "-5 min",
 *    a diff rather than a label), so a pack must be able to overrule it.
 * 2. `Intl.RelativeTimeFormat(locale, { style: 'narrow' })` otherwise. Narrow yields "5m ago" and
 *    "2mo ago"; `long` prints "5 minutes ago" and breaks every pinned assertion, so the style stays narrow.
 *
 * With no locale chosen the `en` catalog answers.
 */
function relativePhrase(unit: RelativeUnit, n: number): string {
    const fromPack = packText(`time.${unit}Ago`, { n });
    if (fromPack !== undefined) return fromPack;
    return relativeTimeFormatter(activeLocale()).format(-n, unit);
}

/**
 * timeAgo answers "how long ago" for anything readable as a moment: an ISO string, an epoch millisecond
 * number, or a Date. It returns '' when the input is not a moment at all.
 *
 * `template` is a **core** catalog key that wraps the phrase around a `{when}` token (`time.built` =
 * "Built {when}"), `MessageKey`-typed because the caller chooses it in code and a pack never supplies it.
 * A template, not a prefix string, because "Built " is not a prefix in every language — the wording and
 * its position belong to the catalog. An unreadable date answers '' before anything is wrapped, which is
 * what lets a caller write `timeAgo(x, { template }) || fallback` without rendering a dangling "Built ".
 */
export function timeAgo(
    when: string | number | Date,
    options: { scale?: RelativeTimeScale; template?: MessageKey } = {}
): string {
    const { scale = 'compact', template } = options;
    const date = when instanceof Date ? when : new Date(when);
    if (isNaN(date.getTime())) return '';

    const p = (phrase: string) => (template === undefined ? phrase : t(template, { when: phrase }));
    const diffMs = Date.now() - date.getTime();
    const diffMin = Math.floor(diffMs / 60_000);
    if (diffMin < 1) return p(t('time.justNow'));
    if (diffMin < 60) return p(relativePhrase('minute', diffMin));

    const diffHr = Math.floor(diffMin / 60);
    if (diffHr < 24) return p(relativePhrase('hour', diffHr));

    const diffDay = Math.floor(diffHr / 24);
    if (diffDay < 7) return p(relativePhrase('day', diffDay));

    if (scale === 'calendar') {
        // The year only earns its place when the date is not in the current one.
        const sameYear = date.getFullYear() === new Date().getFullYear();
        const locale = activeLocale();
        const formatter = sameYear
            ? dateTimeFormatter(locale, 'calendar', CALENDAR_OPTIONS)
            : dateTimeFormatter(locale, 'calendarYear', CALENDAR_YEAR_OPTIONS);
        return p(formatter.format(date));
    }

    const diffWeek = Math.floor(diffDay / 7);
    if (diffWeek < 5) return p(relativePhrase('week', diffWeek));
    const diffMonth = Math.floor(diffDay / 30);
    if (diffMonth < 12) return p(relativePhrase('month', diffMonth));
    return p(relativePhrase('year', Math.floor(diffDay / 365)));
}

/** formatRelativeTime is "2m ago", "3h ago" or "2d ago", and the date itself past a week. */
export function formatRelativeTime(isoStr: string): string {
    if (!isoStr) return '';
    return timeAgo(isoStr, { scale: 'calendar' });
}

/**
 * formatAgeAndTooltip answers both questions a row asks about one timestamp: how old it is, which goes in
 * `display`, and when it was, which goes in `tooltip`. A table words a missing timestamp in its own
 * phrases, so the caller supplies them; `display` falls back to the moment when the age has no words.
 */
export function formatAgeAndTooltip(
    isoStr: string,
    missingLabel: string,
    missingTooltip?: string,
): { display: string; tooltip: string } {
    if (!isoStr) {
        return { display: missingLabel, tooltip: missingTooltip ?? missingLabel };
    }
    const tooltip = formatDateTime(isoStr);
    return { display: formatRelativeTime(isoStr) || tooltip, tooltip };
}

/** formatTimestamp is a chat message's time as "3:45 PM" or "Yesterday at 3:45 PM", with the
 * full date as its hover tooltip. */
export function formatTimestamp(isoStr: string): { display: string; tooltip: string } {
    const date = new Date(isoStr);
    if (isNaN(date.getTime())) return { display: '', tooltip: '' };

    const now = new Date();
    const todayStart = new Date(now.getFullYear(), now.getMonth(), now.getDate());
    const msgStart = new Date(date.getFullYear(), date.getMonth(), date.getDate());
    const diffMs = todayStart.getTime() - msgStart.getTime();
    const diffDays = Math.round(diffMs / (1000 * 60 * 60 * 24));

    const locale = activeLocale();
    const timeStr = dateTimeFormatter(locale, 'time', TIME_OPTIONS).format(date);
    const fullDate = dateTimeFormatter(locale, 'fullDate', FULL_DATE_OPTIONS).format(date);

    if (diffDays === 0) {
        return { display: timeStr, tooltip: '' };
    } else if (diffDays === 1) {
        return { display: t('time.yesterdayAt', { time: timeStr }), tooltip: fullDate };
    } else if (diffDays >= 2 && diffDays <= 7) {
        const weekday = dateTimeFormatter(locale, 'weekday', WEEKDAY_OPTIONS).format(date);
        return { display: t('time.lastWeekdayAt', { weekday, time: timeStr }), tooltip: fullDate };
    } else {
        const shortDate = dateTimeFormatter(locale, 'shortDate', SHORT_DATE_OPTIONS).format(date);
        return { display: t('time.onDateAt', { date: shortDate, time: timeStr }), tooltip: fullDate };
    }
}

/**
 * formatDateTime is an absolute date and time in the active locale — the tooltip of a row whose visible
 * label counts age instead. An input that is not a moment answers itself. `formatTimestamp` is the other
 * question: a chat message's own label, with the day folded in.
 */
export function formatDateTime(when: string): string {
    const date = new Date(when);
    return isNaN(date.getTime())
        ? when
        : dateTimeFormatter(activeLocale(), 'dateTime', DATE_TIME_OPTIONS).format(date);
}

export function formatDate(when: string): string {
    const date = new Date(when);
    return isNaN(date.getTime())
        ? when
        : dateTimeFormatter(activeLocale(), 'date', DATE_OPTIONS).format(date);
}

/**
 * dataAgeText is the age of what is on screen, for the banner that admits there is no live stream.
 * `null` — nothing has landed since this client opened — answers empty, not "just now".
 */
export function dataAgeText(lastSyncedAt: number | null): string {
    if (lastSyncedAt === null || !Number.isFinite(lastSyncedAt)) return '';
    return timeAgo(lastSyncedAt);
}
