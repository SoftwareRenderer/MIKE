import { test, expect, type Page } from '@playwright/test';
import {
    getProjectId,
    createTaskViaApi,
    navigateToTask,
    gotoProject,
    isolatedProject,
    clearTasksAfterEach,
} from './helpers';

// An unsaved message edit exists only in this browser. The navigations that must ask about it are browser
// behaviour a component test cannot stage: the header's close button, the Escape that closes the task view,
// and a Back. `docs/reconnection.md → An Unsaved Message Edit Is Not Left Silently`.

// The edit writes to a task, and a created task is a card on the board: own the project, release the task.
isolatedProject();
clearTasksAfterEach();

const EDIT_ACTION = 'button[aria-label="Start new thread from this message"]';
const CLOSE = 'button[aria-label="Back to board (Esc)"]';
const ASK = 'Discard this edit?';
const EDITED_TEXT = 'reworded, and unfinished';

/** A backlog task whose question is on screen, with an open editor holding text that was never saved. */
async function openUnsavedEdit(page: Page, label: string): Promise<{ projectId: string; taskId: string }> {
    const projectId = await getProjectId(page);
    const taskId = await createTaskViaApi(page, projectId, `${label} ${Date.now()}`);
    await navigateToTask(page, taskId, projectId);
    await expect(page.locator('.chat-message.user')).toHaveCount(1);
    await page.locator('.chat-message.user').first().locator(EDIT_ACTION).click();
    const field = page.locator('.edit-form textarea');
    await expect(field).toBeVisible();
    await field.fill(EDITED_TEXT);
    return { projectId, taskId };
}

/** The guard's dialog, found by its text: a `[role="dialog"]` locator is never unique. */
function ask(page: Page) {
    return page.getByRole('dialog').filter({ hasText: ASK });
}

async function answer(page: Page, button: 'Keep editing' | 'Discard'): Promise<void> {
    await ask(page).getByRole('button', { name: button, exact: true }).click();
    await expect(ask(page)).toHaveCount(0);
}

test.describe('Leaving a task view with an unsaved message edit', () => {
    test.beforeEach(async ({ page }) => {
        await gotoProject(page);
        await page.waitForSelector('.project-item');
    });

    test('the close button asks, and Keep editing leaves the screen unchanged', async ({ page }) => {
        await openUnsavedEdit(page, 'keep-the-edit');
        await page.locator(CLOSE).click();
        await expect(ask(page)).toBeVisible();
        await answer(page, 'Keep editing');
        await expect(page.locator('.task-detail-page')).toBeVisible();
        await expect(page.locator('.edit-form textarea')).toHaveValue(EDITED_TEXT);
    });

    test('Discard closes the task view', async ({ page }) => {
        await openUnsavedEdit(page, 'lose-the-edit');
        await page.locator(CLOSE).click();
        await expect(ask(page)).toBeVisible();
        await answer(page, 'Discard');
        await expect(page.locator('.task-detail-page')).toHaveCount(0);
    });

    test('an unchanged edit closes without a question', async ({ page }) => {
        const projectId = await getProjectId(page);
        const taskId = await createTaskViaApi(page, projectId, `untouched-editor ${Date.now()}`);
        await navigateToTask(page, taskId, projectId);
        await page.locator('.chat-message.user').first().locator(EDIT_ACTION).click();
        await expect(page.locator('.edit-form textarea')).toBeVisible();
        await page.locator(CLOSE).click();
        await expect(ask(page)).toHaveCount(0);
        await expect(page.locator('.task-detail-page')).toHaveCount(0);
    });

    test('the Escape that closes the task view asks', async ({ page }) => {
        await openUnsavedEdit(page, 'escape-the-edit');
        // Escape inside the field cancels the edit without asking. This one arrives outside the field, closes
        // the view, and so asks.
        await page.locator('.edit-form textarea').blur();
        await page.keyboard.press('Escape');
        await expect(ask(page)).toBeVisible();
        await answer(page, 'Keep editing');
        await expect(page.locator('.task-detail-page')).toBeVisible();
    });

    test('Back asks, and refusing keeps the task on the address bar', async ({ page }) => {
        const { projectId, taskId } = await openUnsavedEdit(page, 'back-away');
        // Two history entries, written the way the app writes them: the board behind the task view, with the
        // task view current.
        await page.evaluate(({ pid, tid }) => {
            history.pushState(null, '', `${location.pathname}?project=${pid}`);
            history.pushState(null, '', `${location.pathname}?project=${pid}&task=${tid}`);
        }, { pid: projectId, tid: taskId });
        await page.goBack();
        await expect(ask(page)).toBeVisible();
        await answer(page, 'Keep editing');
        await expect(page).toHaveURL(new RegExp(`task=${taskId}`));
        await expect(page.locator('.task-detail-page')).toBeVisible();
        await expect(page.locator('.edit-form textarea')).toHaveValue(EDITED_TEXT);
    });
});
