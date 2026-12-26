import { describe, it, expect, afterEach, vi } from 'vitest';
import {
    formatDate, formatDateTime, formatDuration, formatElapsed,
    formatAgeAndTooltip, formatTimestamp, timeAgo, dataAgeText,
} from '$lib/utils/format-time';
import { registerCatalog, setLocale } from '$lib/i18n/runtime.svelte';
import { t } from '$lib/i18n';

const MIN = 60_000, HOUR = 3_600_000, DAY = 86_400_000;
const WEEK = 7 * DAY, MONTH = 30 * DAY, YEAR = 365 * DAY;
const ago = (ms: number) => new Date(Date.now() - ms);

describe('timeAgo', () => {
    it('answers "just now" below a minute', () => {
        expect(timeAgo(ago(30_000))).toBe(t('time.justNow'));
    });

    it('counts minutes, then hours, then days', () => {
        expect(timeAgo(ago(5 * MIN))).toBe(t('time.minuteAgo', { n: '5' }));
        expect(timeAgo(ago(3 * HOUR))).toBe(t('time.hourAgo', { n: '3' }));
        expect(timeAgo(ago(2 * DAY))).toBe(t('time.dayAgo', { n: '2' }));
    });

    it('accepts an epoch number, an ISO string and a Date alike', () => {
        const when = ago(10 * MIN);
        expect(timeAgo(when.getTime())).toBe(t('time.minuteAgo', { n: '10' }));
        expect(timeAgo(when.toISOString())).toBe(t('time.minuteAgo', { n: '10' }));
        expect(timeAgo(when)).toBe(t('time.minuteAgo', { n: '10' }));
    });

    it('keeps counting in weeks, months and years on the compact scale', () => {
        expect(timeAgo(ago(3 * WEEK), { scale: 'compact' })).toBe(t('time.weekAgo', { n: '3' }));
        expect(timeAgo(ago(4 * WEEK))).toBe(t('time.weekAgo', { n: '4' }));
        expect(timeAgo(ago(6 * WEEK))).toBe(t('time.monthAgo', { n: '1' }));
        expect(timeAgo(ago(3 * MONTH))).toBe(t('time.monthAgo', { n: '3' }));
        expect(timeAgo(ago(2 * YEAR))).toBe(t('time.yearAgo', { n: '2' }));
    });

    it('switches to the date itself on the calendar scale', () => {
        const result = timeAgo(ago(10 * DAY), { scale: 'calendar' });
        expect(result).not.toContain('ago');
        expect(result).toMatch(/[A-Za-z]+ \d+/);
    });

    it('adds the year to a calendar date from another year', () => {
        expect(timeAgo(new Date(new Date().getFullYear() - 2, 2, 4), { scale: 'calendar' }))
            .toMatch(/\d{4}$/);
    });

    it('wraps every rung in the template, including "just now"', () => {
        expect(timeAgo(ago(30_000), { template: 'time.built' }))
            .toBe(t('time.built', { when: t('time.justNow') }));
        expect(timeAgo(ago(5 * MIN), { template: 'time.built' }))
            .toBe(t('time.built', { when: t('time.minuteAgo', { n: '5' }) }));
    });

    it('answers an empty string for a moment it cannot read, template or none', () => {
        // A caller reads "" as "use the raw text it was given instead", and one of them writes
        // `timeAgo(x, { template }) || t(...)`: a dangling "Built " with no date behind it would be
        // non-falsy and win.
        for (const when of ['not-a-date', '', NaN]) {
            expect(timeAgo(when)).toBe('');
            expect(timeAgo(when, { template: 'time.built' })).toBe('');
        }
    });
});

describe('dataAgeText', () => {
    it('answers nothing when nothing has landed — never synced is not "just now"', () => {
        // The banner only shows this with no live stream, so "just now" is the one claim it cannot make.
        expect(dataAgeText(null)).toBe('');
        expect(dataAgeText(NaN)).toBe('');
        expect(dataAgeText(Infinity)).toBe('');
    });

    it('ages a board that landed a while ago instead of holding it at "just now"', () => {
        expect(dataAgeText(Date.now() - 30_000)).toBe(t('time.justNow'));
        expect(dataAgeText(Date.now() - 3 * HOUR)).toBe(t('time.hourAgo', { n: '3' }));
        expect(dataAgeText(ago(2 * DAY).getTime())).toBe(t('time.dayAgo', { n: '2' }));
    });
});

describe('formatAgeAndTooltip', () => {
    it('says what the table calls a row with no timestamp, in label and tooltip alike', () => {
        expect(formatAgeAndTooltip('', 'never used'))
            .toEqual({ display: 'never used', tooltip: 'never used' });
    });

    it('words the label and the tooltip apart when the table does', () => {
        expect(formatAgeAndTooltip('', 'never used', 'unknown time'))
            .toEqual({ display: 'never used', tooltip: 'unknown time' });
    });

    it('counts age in the label and carries the moment in the tooltip', () => {
        const when = ago(3 * HOUR).toISOString();
        const { display, tooltip } = formatAgeAndTooltip(when, 'never used');
        expect(display).toBe(t('time.hourAgo', { n: '3' }));
        expect(tooltip).toBe(formatDateTime(when));
    });

    it('answers an input that is no moment with itself, both places', () => {
        expect(formatAgeAndTooltip('not-a-date', 'never used'))
            .toEqual({ display: 'not-a-date', tooltip: 'not-a-date' });
    });
});

describe('formatTimestamp', () => {
    it('returns empty for empty input', () => {
        const result = formatTimestamp('');
        expect(result.display).toBe('');
        expect(result.tooltip).toBe('');
    });

    it('returns empty for invalid date', () => {
        const result = formatTimestamp('not-a-date');
        expect(result.display).toBe('');
        expect(result.tooltip).toBe('');
    });

    it('returns time only for today', () => {
        const now = new Date().toISOString();
        const result = formatTimestamp(now);
        expect(result.display).toMatch(/\d+:\d+ (AM|PM)/);
        expect(result.tooltip).toBe('');
    });

    it('returns "Yesterday at ..." for yesterday', () => {
        const yesterday = new Date(Date.now() - 1 * 24 * 60 * 60 * 1000).toISOString();
        const result = formatTimestamp(yesterday);
        expect(result.display).toMatch(/^Yesterday at \d+:\d+ (AM|PM)$/);
    });

    it('returns "Last WEEKDAY at ..." for 2-7 days ago', () => {
        const threeDaysAgo = new Date(Date.now() - 3 * 24 * 60 * 60 * 1000).toISOString();
        const result = formatTimestamp(threeDaysAgo);
        expect(result.display).toMatch(/^Last \w+ at \d+:\d+ (AM|PM)$/);
    });

    it('returns "Mmm D, YYYY at ..." for older dates', () => {
        const tenDaysAgo = new Date(Date.now() - 10 * 24 * 60 * 60 * 1000).toISOString();
        const result = formatTimestamp(tenDaysAgo);
        expect(result.display).toMatch(/\w+ \d+, \d{4} at \d+:\d+ (AM|PM)/);
    });
});

describe('formatDuration', () => {
    it('shows ms for values under 1000', () => {
        expect(formatDuration(0)).toBe('0ms');
        expect(formatDuration(500)).toBe('500ms');
        expect(formatDuration(999)).toBe('999ms');
    });

    it('shows 1 decimal place for values 1s-9.99s', () => {
        expect(formatDuration(1000)).toBe('1.0s');
        expect(formatDuration(1200)).toBe('1.2s');
        expect(formatDuration(5500)).toBe('5.5s');
        expect(formatDuration(9999)).toBe('10.0s');
    });

    it('shows rounded integer for values >= 10s', () => {
        expect(formatDuration(10000)).toBe('10s');
        expect(formatDuration(15300)).toBe('15s');
        expect(formatDuration(59999)).toBe('60s');
    });

    it('shows minutes for values >= 60s', () => {
        expect(formatDuration(60000)).toBe('1m');
        expect(formatDuration(65000)).toBe('1m 5s');
        expect(formatDuration(120000)).toBe('2m');
        expect(formatDuration(150000)).toBe('2m 30s');
    });
});

describe('formatElapsed', () => {
    it('formats seconds less than 60', () => {
        expect(formatElapsed(0)).toBe('0s');
        expect(formatElapsed(1000)).toBe('1s');
        expect(formatElapsed(55000)).toBe('55s');
    });

    it('formats seconds with minutes and seconds', () => {
        expect(formatElapsed(60000)).toBe('1m');
        expect(formatElapsed(65000)).toBe('1m 5s');
        expect(formatElapsed(90000)).toBe('1m 30s');
    });

    it('formats minutes correctly', () => {
        expect(formatElapsed(120000)).toBe('2m');
        expect(formatElapsed(180000)).toBe('3m');
    });

    it('rounds down partial seconds', () => {
        expect(formatElapsed(1500)).toBe('1s');
        expect(formatElapsed(1999)).toBe('1s');
        expect(formatElapsed(61500)).toBe('1m 1s');
    });
});


// The active locale, not the browser, drives every phrase above. The `en` output is pinned by the
// tests at the top of this file; these pin that changing the locale changes the output, which is what
// "follows the active locale" has to mean. Test catalogs are installed through registerCatalog(), the
// same call an installed language pack goes through.
describe('active locale', () => {
    afterEach(() => setLocale(null));

    it('counts in the active locale (narrow ICU phrases, not the English rungs)', () => {
        setLocale('ja');
        expect(timeAgo(ago(5 * MIN))).toBe('5分前');
        expect(timeAgo(ago(3 * MONTH), { scale: 'compact' })).toBe('3か月前');
        setLocale('zh-Hans');
        expect(timeAgo(ago(5 * MIN))).toBe('5分钟前');
        expect(timeAgo(ago(3 * WEEK), { scale: 'compact' })).toBe('3周前');
    });

    it('prefers a pack phrase over ICU, and ICU over English for the rungs it omits', () => {
        // ICU's narrow French is "-5 min" — a diff, not a label — which is exactly why
        // a pack has to be able to overrule it.
        registerCatalog('fr', { 'time.minuteAgo': 'il y a {n} min' });
        setLocale('fr');
        expect(timeAgo(ago(5 * MIN))).toBe('il y a 5 min');
        // The pack has no hour key: ICU French answers, NOT the English "3h ago".
        expect(timeAgo(ago(3 * HOUR))).toBe(
            new Intl.RelativeTimeFormat('fr', { style: 'narrow' }).format(-3, 'hour')
        );
    });

    it('takes "just now" and the chat phrases from the pack — ICU cannot say them', () => {
        registerCatalog('ja', {
            'time.justNow': 'たった今',
            'time.yesterdayAt': '昨日 {time}',
            'time.lastWeekdayAt': '先週{weekday} {time}',
        });
        setLocale('ja');
        expect(timeAgo(ago(30_000))).toBe('たった今');
        const yesterday = formatTimestamp(new Date(Date.now() - DAY).toISOString());
        // 24-hour clock with no AM/PM: the time is localized too, not only the words.
        expect(yesterday.display).toMatch(/^昨日 \d{1,2}:\d{2}$/);
        expect(yesterday.display).not.toMatch(/AM|PM/);
        expect(formatTimestamp(new Date(Date.now() - 3 * DAY).toISOString()).display).toMatch(/^先週.+ \d{1,2}:\d{2}$/);
    });

    it('still prints the year only when it is not the current year, in any locale', () => {
        setLocale('ja');
        const year = new Date().getFullYear();
        expect(timeAgo(new Date(year, 2, 4), { scale: 'calendar' })).not.toContain(String(year));
        const other = new Date(year - 2, 2, 4);
        expect(timeAgo(other, { scale: 'calendar' })).toContain(String(other.getFullYear()));
    });

    it('leaves the unit-abbreviation durations alone — the tool card timer and the working row are pinned', () => {
        setLocale('ja');
        expect(formatElapsed(65_000)).toBe('1m 5s');
        expect(formatDuration(1200)).toBe('1.2s');
    });

    it('reuses locale-keyed formatters and rebuilds them after a locale change', () => {
        const dateTimeFormat = vi.spyOn(Intl, 'DateTimeFormat');
        const relativeTimeFormat = vi.spyOn(Intl, 'RelativeTimeFormat');
        try {
            setLocale('en-US');
            const when = new Date(Date.now() - 10 * DAY).toISOString();
            formatTimestamp(when);
            const dateTimeConstructions = dateTimeFormat.mock.calls.length;
            expect(dateTimeConstructions).toBeGreaterThan(0);
            formatTimestamp(when);
            expect(dateTimeFormat.mock.calls.length).toBe(dateTimeConstructions);

            timeAgo(ago(5 * MIN));
            const relativeConstructions = relativeTimeFormat.mock.calls.length;
            expect(relativeConstructions).toBeGreaterThan(0);
            timeAgo(ago(5 * MIN));
            expect(relativeTimeFormat.mock.calls.length).toBe(relativeConstructions);

            setLocale('de');
            formatTimestamp(when);
            expect(dateTimeFormat.mock.calls.length).toBeGreaterThan(dateTimeConstructions);
            timeAgo(ago(5 * MIN));
            expect(relativeTimeFormat.mock.calls.length).toBeGreaterThan(relativeConstructions);
        } finally {
            dateTimeFormat.mockRestore();
            relativeTimeFormat.mockRestore();
        }
    });
});

/**
 * formatDateTime is the absolute moment a row shows in its tooltip while the label counts age. The
 * shared answer is safe because an unreadable stamp answers itself everywhere.
 */
describe('formatDateTime / formatDate', () => {
    const moment = '2026-03-04T15:30:00';

    it('answers the text back when the stamp is not a moment', () => {
        expect(formatDateTime('not a date')).toBe('not a date');
        expect(formatDate('not a date')).toBe('not a date');
        expect(formatDateTime('')).toBe('');
    });

    it('prints the date and the time in the active locale, and the date alone on request', () => {
        setLocale('en');
        expect(formatDateTime(moment)).toBe('3/4/2026, 3:30:00 PM');
        expect(formatDate(moment)).toBe('3/4/2026');
        setLocale('ja');
        // Order, separators and the clock are ICU's, not the caller's: a literal would survive a locale switch.
        expect(formatDate(moment)).toBe('2026/3/4');
        expect(formatDateTime(moment)).toBe('2026/3/4 15:30:00');
    });
});
