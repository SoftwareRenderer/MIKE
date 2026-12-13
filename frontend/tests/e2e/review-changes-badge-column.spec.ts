import { test, expect } from '@playwright/test';
import { mkdirSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'path';
import { csrfFetch, gitIn, openChangesPanel, signedInPage } from './helpers';

// The Review Changes row puts the status letter in a column of its own at the row's right edge. Two shapes of
// path break it: a top-level file, whose row has no folder span to grow and push the letter right, and a long
// name, whose row pushes the letter past the row's edge — where `.changes-scroll`'s `overflow-x: hidden` hides
// it. Both are layout, so both are measured here rather than asserted in vitest.

const REPO = '/tmp/kanban-test-repo-badge-column';
const LONG = 'a-filename-long-enough-to-overrun-the-changes-panel.ts';

async function badgeBoxes(page: import('@playwright/test').Page) {
    return page.$$eval('.changes-file-badge', (els) =>
        els.map((e) => {
            const box = e.getBoundingClientRect();
            const row = e.closest('.changes-file-item')!.getBoundingClientRect();
            return {
                letter: (e.textContent || '').trim(),
                path: e.closest('.changes-file-item')!.getAttribute('title') || '',
                left: Math.round(box.left),
                right: Math.round(box.right),
                rowRight: Math.round(row.right),
            };
        })
    );
}

test.describe.serial('Review Changes: the status letter holds one column', () => {
    let projectId = '';

    test.beforeAll(async ({ browser }) => {
        rmSync(REPO, { recursive: true, force: true });
        mkdirSync(join(REPO, 'src/deep'), { recursive: true });
        gitIn(REPO, 'init');
        gitIn(REPO, 'config user.email "test@kanban.local"');
        gitIn(REPO, 'config user.name "Test"');
        for (const [file, body] of [
            ['tracked.txt', 'committed\n'],
            ['README.md', 'committed\n'],
            ['src/deep/nested.ts', 'committed\n'],
            ['src/deep/other.ts', 'committed\n'],
            [LONG, 'committed\n'],
            [`src/deep/${LONG}`, 'committed\n'],
        ] as [string, string][]) {
            writeFileSync(join(REPO, file), body);
        }
        gitIn(REPO, 'add -A');
        gitIn(REPO, 'commit -m "badge column fixture"');
        // Every path above carries a letter, and the untracked one is a second top-level row.
        for (const file of ['tracked.txt', 'README.md', 'src/deep/nested.ts', 'src/deep/other.ts', LONG, `src/deep/${LONG}`]) {
            writeFileSync(join(REPO, file), 'edited by the spec\n');
        }
        writeFileSync(join(REPO, 'scratch.txt'), 'never committed\n');

        const { context, page } = await signedInPage(browser);
        try {
            const res = await csrfFetch(page, '/api/projects', { method: 'POST', body: { path: REPO } });
            if (!res.ok) throw new Error(`create badge column project: ${JSON.stringify(res.data)}`);
            projectId = res.data.id;
        } finally {
            await context.close();
        }
    });

    test.afterAll(async ({ browser }) => {
        const { context, page } = await signedInPage(browser);
        try {
            if (projectId) await csrfFetch(page, `/api/projects/${projectId}`, { method: 'DELETE' });
        } catch { /* ignore teardown errors */ } finally {
            await context.close();
        }
        rmSync(REPO, { recursive: true, force: true });
    });

    test.beforeEach(async ({ page }) => {
        test.setTimeout(90000);
        await openChangesPanel(page, projectId);
        await expect(page.locator('.changes-file-row')).toHaveCount(7, { timeout: 15000 });
    });

    test('a top-level path and a nested path put their letter in the same column', async ({ page }) => {
        const boxes = await badgeBoxes(page);
        expect(boxes.map((b) => b.path).sort()).toEqual([
            'README.md', 'scratch.txt', 'src/deep/nested.ts', 'src/deep/other.ts', 'tracked.txt',
            `src/deep/${LONG}`, LONG,
        ].sort());
        // One left edge across rows of differing name length and depth is the column. Flush against the row's
        // right padding is what keeps it a column and not merely a shared ragged edge.
        const lefts = new Set(boxes.map((b) => b.left));
        expect([...lefts], `the status letters sit at ${[...lefts].join(', ')} px, not one column`).toEqual([boxes[0].left]);
        for (const box of boxes) {
            expect(box.rowRight - box.right, `${box.path}'s letter is not at the row's right edge`).toBeLessThan(10);
        }
    });

    test('a long name truncates instead of pushing the letter out of the row', async ({ page }) => {
        const boxes = await badgeBoxes(page);
        const longRoot = boxes.find((b) => b.path === LONG)!;
        const longNested = boxes.find((b) => b.path === `src/deep/${LONG}`)!;
        // The two long names are the rows that used to overrun their own row, which `overflow-x: hidden` then
        // turned into a row with no letter at all.
        expect(longRoot.right, 'the long top-level name kept its letter inside the row').toBeLessThanOrEqual(longRoot.rowRight);
        expect(longNested.right, 'the long nested name kept its letter inside the row').toBeLessThanOrEqual(longNested.rowRight);
    });
});
