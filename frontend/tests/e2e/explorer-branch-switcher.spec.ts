import { test, expect } from '@playwright/test';
import { execSync } from 'node:child_process';
import { writeFileSync, rmSync } from 'node:fs';
import { apiGetJson, gitIn, gotoProject, isolatedProject, ownProjectId, ownProjectPath, serverApi } from './helpers.ts';

/**
 * Switching branches in the explorer's header, against a real repository: only what git and the server can
 * stage. Payload-shaped rules live in `explorer-header-branch-list.unit.svelte.ts` (docs/testing.md).
 */

const BLOCKER = 'branch-switch-blocker.txt';

test.describe('Explorer branch switcher', { tag: '@explorer-branch' }, () => {
    isolatedProject();

    test('a branch another worktree holds is not offered, and the list says what it left out', async ({ page }) => {
        const repo = repoPath();
        const projectId = ownProjectId();
        // The name carries a slash that is not MIKE's namespace, because the rule is the holder and not the prefix.
        const HELD_BRANCH = 'held/by/worktree';
        // The directory is worker-scoped, so two workers cannot remove each other's worktree.
        const heldDir = `/tmp/kanban-held-worktree-w${process.env.TEST_PARALLEL_INDEX ?? '0'}`;
        execSync(`git -C ${repo} worktree prune`);
        execSync(`rm -rf ${heldDir}`);
        execSync(`git -C ${repo} worktree add -q -B ${HELD_BRANCH} ${heldDir} HEAD`);

        try {
            await gotoProject(page, `/?project=${projectId}&view=explorer`);
            await page.click('.explorer-dropdown-btn');
            await expect(page.locator('.explorer-dropdown-filter')).toBeVisible();

            const names = await page.locator('.explorer-dropdown-name').allTextContents();
            expect(names, 'git refuses this checkout, so it is not a choice').not.toContain(HELD_BRANCH);
            // The short list is accounted for; how the note words the count is the catalog's, claimed in
            // `explorer-header-branch-list.unit.svelte.ts`.
            await expect(page.locator('.explorer-dropdown-note')).toBeVisible();
            // No task owns this ref, so nothing promises a row to find by typing.
            await expect(page.locator('.explorer-dropdown-hint')).toHaveCount(0);
        } finally {
            execSync(`git -C ${repo} worktree remove --force ${heldDir}`);
        }
    });

    test('a switch git refuses says so, with git\'s reason attached', async ({ page }) => {
        const repo = repoPath();
        const projectId = ownProjectId();
        const heldDir = `/tmp/kanban-blocker-worktree-w${process.env.TEST_PARALLEL_INDEX ?? '0'}`;
        execSync(`git -C ${repo} worktree prune`);
        execSync(`rm -rf ${heldDir}`);
        // A committed file collides with an untracked one here, so git refuses the switch itself.
        execSync(`git -C ${repo} worktree add -q -B refuse-me ${heldDir} HEAD`);
        writeFileSync(`${heldDir}/${BLOCKER}`, 'committed on the other branch\n');
        execSync(`git -C ${heldDir} add ${BLOCKER}`);
        execSync(`git -C ${heldDir} commit -qm "collide"`);
        execSync(`git -C ${repo} worktree remove --force ${heldDir}`);
        writeFileSync(`${repo}/${BLOCKER}`, 'untracked here\n');

        try {
            await gotoProject(page, `/?project=${projectId}&view=explorer`);
            await page.click('.explorer-dropdown-btn');
            await page.fill('.explorer-dropdown-filter', 'refuse-me');
            await page.click('.explorer-dropdown-rows .explorer-dropdown-item >> text=refuse-me');

            const toast = page.locator('.toast').first();
            await expect(toast).toBeVisible({ timeout: 15_000 });
            const notice = (await toast.textContent()) ?? '';
            expect(notice).toContain('refuse-me');
            expect(notice.toLowerCase(), 'the reason is the useful half').toContain('would be overwritten by checkout');
        } finally {
            execSync(`git -C ${repo} checkout -q master`, { stdio: 'ignore' });
            execSync(`git -C ${repo} branch -q -D refuse-me`, { stdio: 'ignore' });
            rmSync(`${repo}/${BLOCKER}`, { force: true });
        }
    });

    test('a filtered branch a task holds opens the task explorer', async ({ page }, testInfo) => {
        const projectId = ownProjectId();
        const base = (testInfo.project.use as { baseURL?: string })?.baseURL || 'https://localhost:3000';

        // init makes the worktree — the thing that makes a ref held — without running a turn.
        const created = await serverApi(base, `/api/projects/${projectId}/tasks`, {
            method: 'POST', body: { title: 'Holds a branch', prompt: 'holds a branch' },
        });
        expect(created.ok, `create task: ${created.status}`).toBe(true);
        const taskId = created.data.id as string;
        const init = await serverApi(base, `/api/projects/${projectId}/tasks/${taskId}/init`, { method: 'POST' });
        expect(init.ok, `init task: ${init.status}`).toBe(true);
        const branch = init.data.branch as string;
        expect(branch).toBeTruthy();

        // A file only that branch carries, so the listing proves whose worktree is on screen.
        const config = await apiGetJson<{ workspace_dir: string }>(page, '/api/config');
        const worktree = `${config?.workspace_dir}/${projectId}/${taskId}`;
        const ownFile = 'only-on-task-branch.txt';
        writeFileSync(`${worktree}/${ownFile}`, 'only here\n');
        gitIn(worktree, `add ${ownFile}`);
        gitIn(worktree, 'commit -qm "a file only this branch carries"');

        await gotoProject(page, `/?project=${projectId}&view=explorer`);
        await page.click('.explorer-dropdown-btn');
        await page.fill('.explorer-dropdown-filter', branch.split('/').pop() as string);
        await page.click('.explorer-dropdown-held .explorer-dropdown-item');

        // The task's explorer, not the board: the badge names that branch and the listing carries that file.
        await expect(page).toHaveURL(/view=task-explorer/);
        await expect(page.locator('.explorer-view .branch-badge-label')).toHaveText(branch);
        await expect(page.locator('.file-entry', { hasText: ownFile })).toBeVisible();
    });

    test('the keyboard reaches a row and Enter moves the checkout', async ({ page }) => {
        const repo = repoPath();
        const projectId = ownProjectId();
        const before = execSync(`git -C ${repo} rev-parse --abbrev-ref HEAD`).toString().trim();
        execSync(`git -C ${repo} rev-parse --verify feature/switch-target 2>/dev/null || git -C ${repo} branch feature/switch-target HEAD`);

        try {
            await gotoProject(page, `/?project=${projectId}&view=explorer`);
            await page.click('.explorer-dropdown-btn');
            await expect(page.locator('.explorer-dropdown-filter')).toBeVisible();
            await page.fill('.explorer-dropdown-filter', 'switch-target');

            await page.keyboard.press('ArrowDown');
            // This asserts focus, not the `active` class, which marks the branch this checkout is on.
            await expect(page.locator('.explorer-dropdown-item:focus')).toContainText('feature/switch-target');
            await page.keyboard.press('Enter');

            await expect.poll(() => execSync(`git -C ${repo} rev-parse --abbrev-ref HEAD`).toString().trim(),
                { timeout: 15_000 }).toBe('feature/switch-target');
        } finally {
            execSync(`git -C ${repo} checkout -q ${before} 2>/dev/null || true`);
        }
    });
});

/** The isolated project claimed this worker's repo, and these tests edit it. */
function repoPath(): string {
    const path = ownProjectPath();
    if (!path) throw new Error('this spec claims no project of its own');
    return path;
}
