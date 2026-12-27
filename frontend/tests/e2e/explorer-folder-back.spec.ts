import { test, expect, type Page } from '@playwright/test';
import { mkdirSync, writeFileSync } from 'node:fs';
import {
    csrfFetch, deleteStored, enText, gotoProject, isolatedProject, ownProjectId, ownProjectPath, waitForWorktree,
} from './helpers';

// The folder an explorer lists is the address bar's, and the browser's Back is what walks it, so the trail is
// measured against a real address bar and a real `/api/fs`. The listing following that folder, and a folder
// click reporting exactly one move, is in
// `components/__tests__/file-browser-folder-url.unit.svelte.ts`.
// `docs/link-rows.md → The folder being browsed`.

isolatedProject();

const EXPLORER = '.explorer-view';
const LISTING = '.file-browser-list';
const ROW_SELECTOR = '.file-browser-item';
const PATH_FIELD = '.file-browser-path-input';
const BREADCRUMB = '.breadcrumb-item';

/** fileParam answers with what the address bar names as `file`, decoded: a folder ends in `/`, and nothing
 *  names the root. */
function fileParam(page: Page): string {
    return new URL(page.url()).searchParams.get('file') ?? '';
}

// A row is found by the name it shows: the path the app spells for it depends on this install's mounts.
const dirRow = (page: Page, name: string) =>
    page.locator(`${LISTING} ${ROW_SELECTOR}.dir`).filter({ has: page.locator('.file-name', { hasText: name }) });
const fileRow = (page: Page, name: string) =>
    page.locator(`${LISTING} ${ROW_SELECTOR}`).filter({ has: page.locator('.file-name', { hasText: name }) });

/** seedFolders puts two nested folders and one file under `dir`, where its listing will find them. */
function seedFolders(dir: string): void {
    mkdirSync(`${dir}/alpha/beta`, { recursive: true });
    writeFileSync(`${dir}/alpha/top.txt`, 'top\n');
    writeFileSync(`${dir}/alpha/beta/note.txt`, 'note\n');
}

test.describe('Browser Back walks the folder trail', () => {
    test('the project explorer returns one folder per press, and Forward re-enters it', async ({ page }) => {
        const projectId = ownProjectId();
        const dir = ownProjectPath();
        if (!dir) throw new Error('this spec must call isolatedProject() to own a project directory');
        seedFolders(dir);
        // A tab another spec left open in this project's explorer would be restored by the mount and put the
        // listing in its file's folder instead of the root.
        await gotoProject(page, '/');
        await deleteStored(page, 'editor-tabs', projectId);

        await gotoProject(page, `/?project=${projectId}&view=explorer`);
        await expect(page.locator(EXPLORER)).toBeVisible({ timeout: 20000 });
        await expect(dirRow(page, 'alpha')).toBeVisible({ timeout: 20000 });
        // The root as this install spells it — the container mount for a sandboxed project.
        const root = await page.locator(PATH_FIELD).inputValue();
        expect(fileParam(page)).toBe('');

        await dirRow(page, 'alpha').click();
        await expect(dirRow(page, 'beta')).toBeVisible();
        expect(fileParam(page)).toBe(`${root}/alpha/`);

        await dirRow(page, 'beta').click();
        await expect(fileRow(page, 'note.txt')).toBeVisible();
        expect(fileParam(page)).toBe(`${root}/alpha/beta/`);

        await page.goBack();
        await expect(dirRow(page, 'beta')).toBeVisible();
        await expect(fileRow(page, 'note.txt')).toHaveCount(0);
        expect(fileParam(page)).toBe(`${root}/alpha/`);
        expect(await page.locator(PATH_FIELD).inputValue()).toBe(`${root}/alpha`);

        await page.goBack();
        await expect(dirRow(page, 'alpha')).toBeVisible();
        expect(fileParam(page)).toBe('');

        await page.goForward();
        await expect(dirRow(page, 'beta')).toBeVisible();
        expect(fileParam(page)).toBe(`${root}/alpha/`);

        await page.goForward();
        await expect(fileRow(page, 'note.txt')).toBeVisible();
        expect(fileParam(page)).toBe(`${root}/alpha/beta/`);

        // A file the person opened is a Back entry of its own: Back returns to the folder the row was in.
        await fileRow(page, 'note.txt').click();
        await expect(page.locator('.editor-tab.active .editor-tab-name')).toHaveText('note.txt', { timeout: 20000 });
        expect(fileParam(page)).toBe(`${root}/alpha/beta/note.txt`);

        await page.goBack();
        await expect(fileRow(page, 'note.txt')).toBeVisible();
        expect(fileParam(page)).toBe(`${root}/alpha/beta/`);

        // The Review Changes panel replaces the listing, so what comes back is what the address names.
        const review = page.locator(EXPLORER).getByRole('button', { name: enText('explorer.shared.reviewChanges') });
        await review.click();
        await expect(page.locator('.explorer-changes-column')).toBeVisible();
        await review.click();
        await expect(page.locator('.explorer-changes-column')).toBeHidden();
        await expect(fileRow(page, 'note.txt')).toBeVisible();
        expect(fileParam(page)).toBe(`${root}/alpha/beta/`);
    });

    test('the task explorer walks the same trail, in its breadcrumb', async ({ page }) => {
        const projectId = ownProjectId();
        const created = await csrfFetch(page, `/api/projects/${projectId}/tasks`, {
            method: 'POST',
            body: { title: `Folder back ${Date.now()}`, prompt: 'x', status: 'backlog' },
        });
        expect(created.ok, `create task: ${JSON.stringify(created.data)}`).toBe(true);
        const taskId = created.data.id as string;

        // Finish initialization before writing the fixture: `.git` appears while git is still checking out
        // the worktree, and a seed written in that window can be removed by the rest of the creation.
        const initialized = await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/init`, { method: 'POST' });
        expect(initialized.ok, `init task: ${JSON.stringify(initialized.data)}`).toBe(true);
        const worktree = await waitForWorktree(projectId, taskId);
        seedFolders(worktree);
        await gotoProject(page, `/?project=${projectId}&task=${taskId}&view=task-explorer`);
        await expect(page.locator(EXPLORER)).toBeVisible({ timeout: 20000 });

        await expect(dirRow(page, 'alpha')).toBeVisible({ timeout: 20000 });
        expect(fileParam(page)).toBe('');

        await dirRow(page, 'alpha').click();
        await expect(dirRow(page, 'beta')).toBeVisible();
        expect(fileParam(page).endsWith('/alpha/')).toBe(true);
        await expect(page.locator(BREADCRUMB).last()).toHaveText('alpha');

        await dirRow(page, 'beta').click();
        await expect(fileRow(page, 'note.txt')).toBeVisible();
        expect(fileParam(page).endsWith('/alpha/beta/')).toBe(true);

        await page.goBack();
        await expect(dirRow(page, 'beta')).toBeVisible();
        await expect(fileRow(page, 'note.txt')).toHaveCount(0);
        expect(fileParam(page).endsWith('/alpha/')).toBe(true);
        await expect(page.locator(BREADCRUMB).last()).toHaveText('alpha');

        await page.goBack();
        await expect(dirRow(page, 'alpha')).toBeVisible();
        expect(fileParam(page)).toBe('');
    });
});
