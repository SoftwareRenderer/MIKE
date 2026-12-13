import { test, expect } from '@playwright/test';
import {
    isolatedProject, ownProjectId, createTaskViaApi, ensureTaskStarted, navigateToTask, sendTurn,
    clearTasksAfterEach, csrfFetch, apiGetJson, readStored,
} from './helpers';

isolatedProject();
clearTasksAfterEach();

/** The one token this spec's notice row carries, so the screen is asked which row it is showing. */
const NOTICE = 'notice-row-memory-freed-7f3c';

/**
 * A notice row the server holds. It carries a `kind`, as every notice does, which is what lets an open paint
 * past it to the round's last answer; `error` is the notice role a person may post.
 */
async function postNoticeRow(page: import('@playwright/test').Page, projectId: string, taskId: string): Promise<string> {
    const res = await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/messages`, {
        method: 'POST',
        body: { role: 'error', kind: 'memory_resumed', content: `Memory available; ${NOTICE}` },
    });
    if (!res.ok) throw new Error(`postNoticeRow: ${res.status} ${JSON.stringify(res.data)}`);
    return res.data.id as string;
}

const noticeCard = (page: import('@playwright/test').Page) => page.locator('.error-card', { hasText: NOTICE });

/** The ids of one task's mirrored conversation, which an open draws before, or instead of, a read. */
async function mirroredIds(page: import('@playwright/test').Page, projectId: string, taskId: string): Promise<string[]> {
    const held = await readStored<any>(page, 'board-cache', `messages:${projectId}:${taskId}`);
    const rows = held?.data?.messages;
    return Array.isArray(rows) ? rows.map((r: any) => r.id) : [];
}

/**
 * A notice the reader dismissed stays dismissed.
 *
 * The screen draws this browser's own copy of the conversation while a read is out, or when none can be had,
 * and a read only widens that copy — so a row the server deleted has to leave it with the delete, or the next
 * open draws it back. The reload below refuses its window read, so what is on screen can only be the mirror.
 */
test('a dismissed notice is not drawn again by the browser’s own copy of the conversation', async ({ page }) => {
    test.setTimeout(150000);
    const projectId = ownProjectId();
    const taskId = await createTaskViaApi(page, projectId, 'dismissed notice');
    await ensureTaskStarted(page, projectId, taskId);
    // The turn leaves the conversation ending on a review result, the state an open draws from the mirror.
    await sendTurn(page, projectId, taskId, 'the turn that opens this task');
    const noticeId = await postNoticeRow(page, projectId, taskId);

    await navigateToTask(page, taskId, projectId);
    await expect(noticeCard(page)).toBeVisible({ timeout: 30000 });
    // Only a browser that held the row can be asked to forget it.
    await expect.poll(() => mirroredIds(page, projectId, taskId), { timeout: 15000 }).toContain(noticeId);

    const dismissed = page.waitForResponse(
        r => r.request().method() === 'DELETE' && r.url().includes('/messages') && r.status() === 200,
        { timeout: 15000 }).catch(() => null);
    await noticeCard(page).locator('.btn-dismiss').click();
    expect(await dismissed, 'the dismissal never reached the server').not.toBeNull();

    const rows = await apiGetJson<any[]>(page, `/api/projects/${projectId}/tasks/${taskId}/messages?limit=25`);
    expect((rows || []).some(r => r.id === noticeId), 'the server still holds the dismissed row').toBe(false);

    await page.route('**/messages*', route =>
        route.request().method() === 'GET' ? route.abort() : route.fallback());
    await page.reload();
    await expect(page.locator('.chat-messages')).toBeVisible({ timeout: 30000 });
    await expect(noticeCard(page)).toHaveCount(0);
    expect(await mirroredIds(page, projectId, taskId)).not.toContain(noticeId);
});
