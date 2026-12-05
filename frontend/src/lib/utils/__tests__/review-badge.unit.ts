import { describe, it, expect } from 'vitest';
import { reviewTotal, reviewBadgeText } from '$lib/utils/review-badge';

/**
 * THE FIGURE ON THE MENU BUTTON'S BADGE.
 *
 * `project_counts` answers one row of counts per project, so the client makes the total. A total that read
 * one project, or a column other than Review, would show too few waiting tasks.
 */

function counts(backlog: number, in_progress: number, review: number) {
    return { backlog, in_progress, review };
}

describe('reviewTotal', () => {
    it('sums Review across every project the frame names', () => {
        expect(reviewTotal({
            'proj-1': counts(0, 0, 2),
            'proj-2': counts(0, 0, 3),
            'proj-3': counts(0, 0, 1),
        })).toBe(6);
    });

    it('counts no column but Review', () => {
        expect(reviewTotal({
            'proj-1': counts(9, 8, 0),
            'proj-2': counts(7, 6, 4),
        })).toBe(4);
    });

    it('is zero when no project waits', () => {
        expect(reviewTotal({})).toBe(0);
        expect(reviewTotal({ 'proj-1': counts(3, 2, 0) })).toBe(0);
    });

    it('ignores a project with no Review figure', () => {
        const frame = {
            'proj-1': { backlog: 1, in_progress: 1 } as unknown as { review: number },
            'proj-2': counts(0, 0, 2),
        };
        expect(reviewTotal(frame)).toBe(2);
    });
});

describe('reviewBadgeText', () => {
    it.each([
        [1, '1'],
        [9, '9'],
        [10, '10'],
        [99, '99'],
    ])('returns the total as text for %i', (total, text) => {
        expect(reviewBadgeText(total)).toBe(text);
    });

    it.each([100, 127, 9999])('caps a total above the circle at 99+ for %i', (total) => {
        expect(reviewBadgeText(total)).toBe('99+');
    });
});
