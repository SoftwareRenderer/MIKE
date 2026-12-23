import { test, expect, type Page } from '@playwright/test';
import { execSync } from 'child_process';
import { rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import {
    isolatedProject, gotoProject, ownProjectId, ownProjectPath, csrfFetch, descenderProblems,
    getTaskData, waitForTaskState,
} from './helpers';

// Overflow is layout, so it is measured in a real browser: jsdom has no layout engine. Both Explorer headers
// carry the same markup, so both are measured, and the selection bar is measured here for the same reason:
// a fold is a line break, and no unit lane can see one.

// The one naming request answers both names, so this fixture owns both: the title long enough to fill the
// header, and the five words whose slug is the whole budget a model's words may fill.
const NAMING_FIXTURE = 'title_branch_long';
// exec takes the model's words verbatim into task/<slug> (backend/exec/merge.go), and types.BranchNameSlug
// refuses a slug that cannot still carry the collision tail inside types.MaxBranchName (50) — so 38 is as
// long as a name a model chose gets. An ID-named branch is 43 characters of a different shape, too short to
// be this one.
const MODEL_BRANCH_SLUG = 'reconcile-dependency-cache-boards-sync';
const PROJECT_BRANCH = 'feature/reconcile-dependency-cache-across-workspaces-and-reg'.slice(0, 50);
// Widths run narrowest first, so the first failure is the worst one. 280 is below any phone viewport, and it
// is where the project path squeezes the branch trigger hardest.
const WIDTHS = [280, 320, 420, 480, 768, 1024, 1440];
// NARROW_PX is the panel width below which the branch list is drawn for a thumb. It matches the
// `@container explorer-header` block in styles/explorer.css.
const NARROW_PX = 420;
const TAP_PX = 44;
// The phone size `SelectionActionBar.svelte` gives a bar button; below it a button was squeezed, not folded.
const BAR_TAP_PX = 36;
// Phone widths, up to the media query's edge, where the bar's buttons no longer fit on one line.
const BAR_WIDTHS = [280, 320, 375, 420, 768];
// LONG_PRESS_MS in `use-file-selection.svelte.ts` is 450; a real browser needs the margin.
const HOLD_MS = 600;
const BAR_FILES = ['bar-a.txt', 'bar-b.txt', 'bar-c.txt'];

/** headerOverflow names what is drawn outside the viewport or outside its panel, and returns '' when nothing is. */
async function headerOverflow(page: Page): Promise<string> {
    return page.evaluate(() => {
        const header = document.querySelector('.explorer-header');
        if (!header) return 'no .explorer-header';
        const problems: string[] = [];
        for (const b of Array.from(header.querySelectorAll('button'))) {
            const r = b.getBoundingClientRect();
            if (r.width === 0) problems.push('a header button has zero width');
            else if (r.left < 0 || Math.round(r.right) > window.innerWidth) {
                problems.push(`${b.className.split(' ')[0]} drawn at ${Math.round(r.left)}..${Math.round(r.right)} outside 0..${window.innerWidth}`);
            }
        }
        if (header.scrollWidth > header.clientWidth) {
            problems.push(`header overflows its panel: scrollWidth ${header.scrollWidth} > ${header.clientWidth}`);
        }
        return problems.join('; ');
    });
}

/** The badge must truncate its label instead of overflowing, and stay two lines tall at most. */
async function badgeProblems(page: Page): Promise<string> {
    return page.evaluate(() => {
        const header = document.querySelector('.explorer-header');
        const badge = document.querySelector('.explorer-branch-badge');
        const label = badge?.querySelector('.branch-badge-label');
        if (!badge || !label) return 'no .explorer-branch-badge';
        const problems: string[] = [];
        if (badge.scrollWidth > badge.clientWidth) {
            problems.push(`badge content overflows: ${badge.scrollWidth} > ${badge.clientWidth}`);
        }
        if (label.scrollWidth <= label.clientWidth) {
            problems.push(`branch name was not truncated: ${label.scrollWidth} <= ${label.clientWidth}`);
        }
        // One line is 43px and two is 57px. A third line means the path is no longer clamped.
        const h = header!.getBoundingClientRect().height;
        if (h > 64) problems.push(`header grew to ${Math.round(h)}px tall`);
        return problems.join('; ');
    });
}

/**
 * Every header control must be the element a click there hits. headerOverflow cannot see a button that
 * outgrew its wrapper but still leaves the panel's own scroll width alone.
 */
async function coveredControls(page: Page): Promise<string> {
    return page.evaluate(() => {
        const header = document.querySelector('.explorer-header');
        if (!header) return 'no .explorer-header';
        const name = (el: Element) =>
            (typeof el.className === 'string' ? el.className : el.getAttribute('class') || el.tagName).split(' ')[0];
        const problems: string[] = [];
        for (const b of Array.from(header.querySelectorAll('button'))) {
            const r = b.getBoundingClientRect();
            if (r.width === 0 || r.height === 0) {
                problems.push(`${name(b)} has no box to click`);
                continue;
            }
            const top = document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2);
            if (!top) problems.push(`${name(b)}: nothing at its centre`);
            else if (!b.contains(top)) {
                problems.push(
                    `${name(b)} at ${Math.round(r.x)}..${Math.round(r.right)} is covered by ${name(top)}`
                );
            }
        }
        return problems.join('; ');
    });
}

/** The open branch list stays inside the panel and truncates its own labels instead of being cut. */
async function openListProblems(page: Page): Promise<string> {
    return page.evaluate(() => {
        const view = document.querySelector('.explorer-view');
        const list = document.querySelector('.explorer-dropdown-list');
        if (!view || !list) return 'no open .explorer-dropdown-list';
        const problems: string[] = [];
        const panel = view.getBoundingClientRect();
        const box = list.getBoundingClientRect();
        if (box.left < panel.left || box.right > panel.right) {
            problems.push(
                `branch list spans ${Math.round(box.left)}..${Math.round(box.right)}, outside the panel ` +
                `${Math.round(panel.left)}..${Math.round(panel.right)}`
            );
        }
        for (const item of Array.from(list.querySelectorAll('.explorer-dropdown-item'))) {
            // A row that spills hides the ref it names. An ellipsis inside the label is fine, because the row
            // itself must hold its content.
            if (item.scrollWidth > item.clientWidth) {
                problems.push(
                    `row content overflows its row: ${item.scrollWidth} > ${item.clientWidth}`
                );
            }
        }
        for (const label of Array.from(list.querySelectorAll('.explorer-dropdown-name'))) {
            // An ellipsis must still name the branch: the full ref is reachable on hover.
            if (label.getAttribute('title') !== label.textContent) {
                problems.push('truncated branch name has no title with the full ref');
            }
        }
        return problems.join('; ');
    });
}

/** Below NARROW_PX every row is a thumb target, and the ref it names is drawn whole. */
async function narrowListProblems(page: Page, tapPx: number): Promise<string> {
    return page.evaluate((minRowHeight) => {
        const list = document.querySelector('.explorer-dropdown-list');
        if (!list) return 'no open .explorer-dropdown-list';
        const problems: string[] = [];
        for (const row of Array.from(list.querySelectorAll('button.explorer-dropdown-item'))) {
            const h = Math.round(row.getBoundingClientRect().height);
            if (h < minRowHeight) problems.push(`row is ${h}px tall, below the ${minRowHeight}px tap minimum`);
            const label = row.querySelector('.explorer-dropdown-name') as HTMLElement | null;
            if (!label) problems.push('row has no .explorer-dropdown-name');
            else if (label.scrollWidth > label.clientWidth || label.scrollHeight > label.clientHeight) {
                problems.push(`ref is cut rather than wrapped: content ${label.scrollWidth}x${label.scrollHeight}`
                    + ` in box ${label.clientWidth}x${label.clientHeight}`);
            }
        }
        return problems.join('; ');
    }, tapPx);
}

/** holdRow holds a row under a finger until the listing selects it. This is the gesture that opens the bar:
 *  a tap would open the file, and a finger's own `contextmenu` is refused. */
async function holdRow(page: Page, name: string): Promise<void> {
    const row = page.locator('.file-browser-item', { hasText: name }).first();
    await expect(row, `row ${name} is listed`).toBeVisible({ timeout: 10000 });
    await row.dispatchEvent('pointerdown', { pointerType: 'touch', isPrimary: true, clientX: 30, clientY: 30 });
    await page.waitForTimeout(HOLD_MS);
    await row.dispatchEvent('pointerup', { pointerType: 'touch' });
}

/** selectionBarProblems names what a thumb could not reach, and answers '' when every button is whole. */
async function selectionBarProblems(page: Page): Promise<string> {
    return page.evaluate((minTap) => {
        const bar = document.querySelector('.file-selection-bar');
        const listing = document.querySelector('.file-browser');
        if (!bar || !listing) return 'no .file-selection-bar over a .file-browser';
        const problems: string[] = [];
        if (bar.scrollWidth > bar.clientWidth) {
            problems.push(`bar overflows the listing: scrollWidth ${bar.scrollWidth} > ${bar.clientWidth}`);
        }
        // The count is all the bar says about the selection, so a fold must not cut it.
        const count = bar.querySelector('.selection-count');
        if (count && count.scrollWidth > count.clientWidth) {
            problems.push(`count "${count.textContent}" is cut to ${count.clientWidth}px of its ${count.scrollWidth}px`);
        }
        // The bar is placed against the listing, and a thumb must reach the button from the viewport.
        const box = listing.getBoundingClientRect();
        const left = Math.max(box.left, 0);
        const right = Math.min(box.right, window.innerWidth);
        const buttons = Array.from(bar.querySelectorAll<HTMLButtonElement>('button'));
        if (!buttons.some(b => b.getAttribute('aria-label') === 'Info')) {
            problems.push('the bar offers no Info button, and a phone has no other way to it');
        }
        for (const b of buttons) {
            const r = b.getBoundingClientRect();
            const label = b.getAttribute('aria-label') || b.className;
            if (r.width < minTap || r.height < minTap) {
                problems.push(`${label} is ${Math.round(r.width)}x${Math.round(r.height)}, below the ${minTap}px tap minimum`);
            }
            if (r.left < left - 1 || Math.round(r.right) > Math.round(right) + 1) {
                problems.push(`${label} drawn at ${Math.round(r.left)}..${Math.round(r.right)}, outside `
                    + `${Math.round(left)}..${Math.round(right)}`);
            }
            const hit = document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2);
            if (!hit || !b.contains(hit)) problems.push(`${label} is not the element at its own centre`);
        }
        return problems.join('; ');
    }, BAR_TAP_PX);
}

test.describe.serial('Explorer header with a long branch name', () => {
    isolatedProject();

    // The bar test's own files, taken out again so the project leaves no leftover behind.
    test.afterAll(() => {
        const repo = ownProjectPath();
        if (!repo) return;
        for (const rel of BAR_FILES) rmSync(join(repo, rel), { force: true });
    });

    test('task explorer keeps its buttons on screen at every width', async ({ page }) => {
        const projectId = ownProjectId();
        // The name comes from the naming request, not from the person's prompt, so the fixture that answers it
        // is what makes the branch long enough to overflow. Backlog status keeps the executor out of this spec.
        const created = await csrfFetch(page, `/api/projects/${projectId}/tasks`, {
            method: 'POST',
            body: { prompt: `reconcile the cache probe with the board llm-fixture:${NAMING_FIXTURE}`, status: 'backlog' },
        });
        expect(created.ok, `create task: ${JSON.stringify(created.data)}`).toBe(true);
        const taskId = created.data.id;

        // The name is taken when the worktree is made, so the naming answer is awaited before the view that
        // makes it is mounted — a worktree created first would carry the ID name until some later safe point.
        await waitForTaskState(page, projectId, taskId, t => !!t.title && !t.title_generating);
        await gotoProject(page, `/?project=${projectId}&task=${taskId}&view=task-explorer`);
        await waitForTaskState(page, projectId, taskId, t => !!t.branch);
        const branch = String((await getTaskData(page, projectId, taskId)).branch);
        expect(MODEL_BRANCH_SLUG.length, 'the fixture fills the budget a model\'s words may fill')
            .toBe(38);
        expect(branch, `branch ${JSON.stringify(branch)} is not the name the fixture chose`)
            .toBe(`task/${MODEL_BRANCH_SLUG}`);

        for (const width of WIDTHS) {
            await page.setViewportSize({ width, height: 800 });
            await gotoProject(page, `/?project=${projectId}&task=${taskId}&view=task-explorer`);
            await expect(page.locator('.explorer-branch-badge'), `${width}px: branch name shown`)
                .toContainText(branch);
            await expect(() => headerOverflow(page), `${width}px: header fits`).resolves.toBe('');
            await expect(() => badgeProblems(page), `${width}px: badge truncates`).resolves.toBe('');
            for (const sel of ['.project-path', '.branch-badge-label']) {
                await expect(() => descenderProblems(page, sel), `${width}px: ${sel} keeps its descenders`)
                    .resolves.toBe('');
            }
        }
    });

    test('project explorer keeps its selector and buttons on screen at every width', async ({ page }) => {
        const projectId = ownProjectId();
        const repo = ownProjectPath();
        expect(repo, 'isolatedProject() did not claim a repo').toBeTruthy();
        execSync(`git -C ${repo} checkout -q -B ${PROJECT_BRANCH}`);

        for (const width of WIDTHS) {
            await page.setViewportSize({ width, height: 800 });
            for (const view of ['explorer', 'review']) {
                // view=explorer shows the branch dropdown, and view=review shows the badge variant of it.
                await gotoProject(page, `/?project=${projectId}&view=${view}`);
                const label = page.locator(view === 'review' ? '.branch-badge-label' : '.explorer-name');
                await expect(label, `${width}px/${view}: branch name shown`).toHaveText(PROJECT_BRANCH);
                await expect(() => headerOverflow(page), `${width}px/${view}: header fits`).resolves.toBe('');
                await expect(() => descenderProblems(page, '.project-path'), `${width}px/${view}: path keeps its descenders`)
                    .resolves.toBe('');
                await expect(() => coveredControls(page), `${width}px/${view}: nothing painted over a control`)
                    .resolves.toBe('');
                if (view === 'review') {
                    await expect(() => badgeProblems(page), `${width}px/${view}: badge truncates`).resolves.toBe('');
                }
            }
        }
    });

    test('the open branch list stays in the panel and lists the branch you are on', async ({ page }) => {
        const projectId = ownProjectId();
        expect(ownProjectPath(), 'isolatedProject() did not claim a repo').toBeTruthy();
        execSync(`git -C ${ownProjectPath()} checkout -q -B ${PROJECT_BRANCH}`);

        for (const width of WIDTHS) {
            await page.setViewportSize({ width, height: 800 });
            await gotoProject(page, `/?project=${projectId}&view=explorer`);
            await expect(page.locator('.explorer-name'), `${width}px: branch name shown`)
                .toHaveText(PROJECT_BRANCH);
            await page.click('.explorer-dropdown-btn');
            await expect(page.locator('.explorer-dropdown-list')).toBeVisible();
            // The branch the header shows is a row of the list.
            const listed = await page.locator('.explorer-dropdown-name').allTextContents();
            expect(listed, `${width}px: the list names the checked-out branch`).toContain(PROJECT_BRANCH);
            await expect(() => openListProblems(page), `${width}px: branch list inside the panel`)
                .resolves.toBe('');
            await expect(() => coveredControls(page), `${width}px: controls clickable with the list open`)
                .resolves.toBe('');
            if (width <= NARROW_PX) {
                await expect(() => narrowListProblems(page, TAP_PX), `${width}px: rows are thumb-sized`)
                    .resolves.toBe('');
            }
            await page.keyboard.press('Escape');
            // Escape closes the branch list, not the panel behind it.
            await expect(page.locator('.explorer-dropdown-list'), `${width}px: Escape closed the list`)
                .toHaveCount(0);
            await expect(page.locator('.explorer-selector'), `${width}px: explorer still open`).toBeVisible();
        }
    });

    test('the selection bar folds its buttons instead of running past the listing', async ({ page }) => {
        const projectId = ownProjectId();
        const repo = ownProjectPath();
        expect(repo, 'isolatedProject() did not claim a repo').toBeTruthy();
        for (const name of BAR_FILES) writeFileSync(join(repo!, name), 'body');

        for (const width of BAR_WIDTHS) {
            await page.setViewportSize({ width, height: 800 });
            await gotoProject(page, `/?project=${projectId}&view=explorer`);
            await expect(page.locator('.file-browser-list'), `${width}px: listing open`)
                .toBeVisible({ timeout: 10000 });
            // Both shapes the bar takes: one held row, which adds Rename and is the widest, and three, whose
            // count line is the longest.
            await holdRow(page, BAR_FILES[0]);
            await expect(page.locator('.file-selection-bar'), `${width}px: the bar came up`)
                .toBeVisible({ timeout: 10000 });
            await expect(() => selectionBarProblems(page), `${width}px: one held row`).resolves.toBe('');
            for (const name of BAR_FILES.slice(1)) await holdRow(page, name);
            await expect(
                () => selectionBarProblems(page),
                `${width}px: three held rows`,
            ).resolves.toBe('');
        }
    });
});
