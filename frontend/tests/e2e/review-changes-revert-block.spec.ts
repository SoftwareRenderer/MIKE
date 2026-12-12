import { test, expect, type Locator, type Page } from '@playwright/test';
import { execSync } from 'node:child_process';
import { mkdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'path';
import { csrfFetch, gitIn, openChangesPanel, signedInPage } from './helpers';

// Uses its own repo and project (/tmp/kanban-test-repo-revert-block) rather than the shared
// kanban-test-repo: a revert rewrites the working tree, and other specs read that one. What is left for this
// lane is what git does to the bytes after a click that named four numbers; the control's own behaviour is in
// `diff-viewer-revert-block.unit.svelte.ts` and the refusals in `backend/api/git_revert_blocks_test.go`.

const REPO = '/tmp/kanban-test-repo-revert-block';
const FILE = 'tracked.txt';
const EDIT_A = 'line 5 edited by the spec';
const EDIT_B = 'line 10 edited by the spec';

const COMMITTED = Array.from({ length: 14 }, (_, i) => `line ${i + 1}`).join('\n') + '\n';
/** Two edits five lines apart: git's own context merges them into one hunk, so the panel draws one hunk
 *  carrying two change blocks. Reverting one and leaving the other is the whole claim of this control. */
const EDITED = COMMITTED
    .replace('line 5\n', `${EDIT_A}\n`)
    .replace('line 10\n', `${EDIT_B}\n`);

function resetWorktree() {
    gitIn(REPO, 'checkout -- .');
    gitIn(REPO, 'clean -fdq');
    writeFileSync(join(REPO, FILE), EDITED);
}

function gitOut(args: string): string {
    return execSync(`git ${args}`, { cwd: REPO, encoding: 'utf-8' }).trim();
}

let projectId = '';

async function openPanelWithRows(page: Page) {
    await openChangesPanel(page, projectId);
    const section = page.locator('.diff-file-section', { hasText: FILE });
    await expect(section.locator('.diff-row').first()).toBeVisible({ timeout: 15000 });
    return section;
}

/** revertControl reveals one block's control the way a reader does — the pointer enters the gutter row the
 *  run opens — and returns it. The button is `pointer-events: none` until that hover lands. */
async function revertControl(section: Locator, which: 'first' | 'last') {
    const button = section.locator('button[aria-label="Revert this change"]')[which]();
    await button.locator('xpath=..').hover();
    await expect(button).toBeVisible();
    return button;
}

test.describe.serial('Review Changes: revert one change block', () => {
    test.beforeAll(async ({ browser }) => {
        rmSync(REPO, { recursive: true, force: true });
        mkdirSync(REPO, { recursive: true });
        gitIn(REPO, 'init');
        gitIn(REPO, 'config user.email "test@kanban.local"');
        gitIn(REPO, 'config user.name "Test"');
        writeFileSync(join(REPO, FILE), COMMITTED);
        gitIn(REPO, 'add tracked.txt');
        gitIn(REPO, 'commit -m "revert-block fixture"');
        resetWorktree();

        const { context, page } = await signedInPage(browser);
        try {
            const res = await csrfFetch(page, '/api/projects', { method: 'POST', body: { path: REPO } });
            if (!res.ok) throw new Error(`create revert-block project: ${JSON.stringify(res.data)}`);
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
        resetWorktree();
    });

    test('reverting one block leaves the other run, the index and the file alone', async ({ page }) => {
        const section = await openPanelWithRows(page);
        // One hunk, two runs: the panel offers exactly one control per run the reader can see.
        await expect(section.locator('button[aria-label="Revert this change"]')).toHaveCount(2);

        await (await revertControl(section, 'first')).click();
        await expect(page.locator('.toast.success', { hasText: 'Change reverted' })).toBeVisible({ timeout: 15000 });

        const written = readFileSync(join(REPO, FILE), 'utf-8');
        expect(written).toBe(COMMITTED.replace('line 10\n', `${EDIT_B}\n`));
        // An unstaged revert writes the worktree only: HEAD and the index are what they were.
        expect(gitOut('diff --cached --name-only')).toBe('');
        expect(gitOut('diff --name-only')).toBe(FILE);
    });

    test('the toast’s Undo puts the reverted run back', async ({ page }) => {
        const section = await openPanelWithRows(page);
        await (await revertControl(section, 'first')).click();
        const toast = page.locator('.toast.success', { hasText: 'Change reverted' });
        await expect(toast).toBeVisible({ timeout: 15000 });

        await toast.locator('button.toast-action', { hasText: 'Undo' }).click();
        await expect(page.locator('.toast.success', { hasText: 'Change put back' })).toBeVisible({ timeout: 15000 });

        expect(readFileSync(join(REPO, FILE), 'utf-8')).toBe(EDITED);
        // The offer retires with the click, so the same token is never offered twice.
        await expect(toast.locator('button.toast-action')).toHaveCount(0);
    });

    test('a panel that has fallen behind is refused and the file keeps what it holds', async ({ page }) => {
        const section = await openPanelWithRows(page);
        // Someone edits the file elsewhere, so every span the panel is holding now points one line off.
        writeFileSync(join(REPO, FILE), EDITED.replace('line 1\n', 'line 1\ninserted elsewhere\n'));

        await (await revertControl(section, 'first')).click();
        await expect(page.locator('.toast.error')).toContainText('changed since the panel read it', { timeout: 15000 });

        expect(readFileSync(join(REPO, FILE), 'utf-8')).toBe(EDITED.replace('line 1\n', 'line 1\ninserted elsewhere\n'));
        expect(gitOut('diff --cached --name-only')).toBe('');
    });
});
