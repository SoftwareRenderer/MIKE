import { describe, it, expect, afterEach } from 'vitest';
import { setLocale } from '$lib/i18n/runtime.svelte';
import { isStoragePressured, storageTasksSentence, storageUsageSentence } from '../storage-usage';
import type { StorageUsage, TaskSpaceFigure } from '$lib/types';
import { t } from '$lib/i18n';

/** A `storage_usage` reading of `used` of `total` bytes. */
const reading = (used: number, total = 1000): StorageUsage => ({ total_bytes: total, avail_bytes: total - used });
const figure = (bytes: number, count: number): TaskSpaceFigure => ({ tasks_bytes: bytes, tasks_count: count });
const GiB = 1024 ** 3;

afterEach(() => {
    setLocale('en');
});

describe('isStoragePressured', () => {
    it('warns past four fifths of the filesystem, and not at it', () => {
        expect(isStoragePressured(reading(800))).toBe(false);
        expect(isStoragePressured(reading(801))).toBe(true);
        expect(isStoragePressured(reading(0))).toBe(false);
    });

    it('never warns without a reading', () => {
        expect(isStoragePressured(null)).toBe(false);
        // A zero total is no reading, not a tiny denominator.
        expect(isStoragePressured({ total_bytes: 0, avail_bytes: 0 })).toBe(false);
        // avail above total is an empty disk, not a used one.
        expect(isStoragePressured({ total_bytes: 1000, avail_bytes: 1200 })).toBe(false);
    });
});

describe('storageUsageSentence', () => {
    it('says what is used, of how much, and the share', () => {
        expect(storageUsageSentence(reading(430, 1024))).toBe(t('board.column.storageUsed', { used: '430 B', total: '1 KB', percent: '42%' }));
    });

    it('counts a filesystem in the units it is sized in', () => {
        expect(storageUsageSentence(reading(400 * GiB, 494 * GiB)))
            .toBe(t('board.column.storageLow', { used: '400 GB', total: '494 GB', percent: '81%' }));
    });

    it('keeps the Storage prefix on the reading the warning is for', () => {
        // The pressure variant, because this reading is over the warning ratio; the percent arrives
        // already formatted, which is the part this pins.
        expect(storageUsageSentence(reading(900, 1024)))
            .toBe(t('board.column.storageLow', { used: '900 B', total: '1 KB', percent: '88%' }));
    });

    it('has nothing to say without a reading', () => {
        expect(storageUsageSentence(null)).toBeNull();
        expect(storageUsageSentence({ total_bytes: 0, avail_bytes: 0 })).toBeNull();
    });

    it('prices the numbers in the active locale and the words in the catalogue', () => {
        setLocale('de');
        const percent = new Intl.NumberFormat('de', { style: 'percent', maximumFractionDigits: 0 }).format(1.5 / 4);
        const sentence = storageUsageSentence(reading(1.5 * GiB, 4 * GiB));
        expect(sentence).toContain('1,5 GB');
        expect(sentence).toContain(percent);
    });
});

describe('storageTasksSentence', () => {
    it('names the bytes and the checkouts they are spread over', () => {
        expect(storageTasksSentence(figure(12 * GiB, 8))).toBe(t('board.column.storageTasks', { size: '12 GB', count: 8 }));
    });

    it('is one worktree when it is one worktree', () => {
        expect(storageTasksSentence(figure(512, 1))).toBe(t('board.column.storageTasks', { size: '512 B', count: 1 }));
    });

    it('says so in words when no task has a worktree', () => {
        expect(storageTasksSentence(figure(0, 0))).toBe(t('board.column.storageTasks', { size: '0 B', count: 0 }));
    });

    it('has nothing to say before the worktrees have been walked', () => {
        // Absent, not zero: a server that could not price a checkout sends no figure, and a project this
        // browser never opened has none either.
        expect(storageTasksSentence(null)).toBeNull();
    });

    it('prices the size in the active locale', () => {
        setLocale('de');
        expect(storageTasksSentence(figure(1.5 * GiB, 3))).toContain('1,5 GB');
    });
});
