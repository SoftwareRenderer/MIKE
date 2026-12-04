import { test, expect } from '@playwright/test';
import { isolatedProject, ownProjectId, createTaskViaApi, ensureTaskStarted, navigateToTask, sendTurn, clearTasksAfterEach } from './helpers';

isolatedProject();
clearTasksAfterEach();

/** A transcript drawn empty before the window read lands says the task has no conversation. */
test('a task whose conversation is still being read is shown as loading, not as empty', async ({ page }) => {
    test.setTimeout(90000);
    const projectId = ownProjectId();
    const taskId = await createTaskViaApi(page, projectId, 'open loading state');
    await ensureTaskStarted(page, projectId, taskId);
    await sendTurn(page, projectId, taskId, 'the message the window must bring back');

    // Delay the thread list only: the window read is applied after it, which is the gap under test.
    let release: () => void = () => {};
    const held = new Promise<void>(resolve => { release = resolve; });
    await page.route('**/threads*', async (route) => {
        if (route.request().method() !== 'GET') return route.continue();
        await held;
        return route.continue();
    });

    await navigateToTask(page, taskId, projectId);
    await expect(page.locator('.chat-loading')).toBeVisible({ timeout: 30000 });
    expect(await page.locator('text=No messages yet').count()).toBe(0);

    release();
    await expect(page.locator('.chat-message').first()).toBeVisible({ timeout: 30000 });
});
