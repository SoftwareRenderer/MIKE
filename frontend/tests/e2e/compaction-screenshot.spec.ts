import { test, expect } from '@playwright/test';
import {
  isolatedProject,
  gotoProject,
  getProjectId,
  createTaskViaApi,
  navigateToTask,
  waitForSendButton,
  waitForChatForm,
  csrfFetch,
  waitForTaskState,
  runHasEnded,
} from './helpers';

isolatedProject();

test('capture the chat after a mock compaction', async ({ page }) => {
  test.setTimeout(120000);
  await gotoProject(page);
  await page.waitForSelector('.card', { timeout: 10000 });
  const projectId = await getProjectId(page);
  const taskId = await createTaskViaApi(
    page,
    projectId,
    `compaction-screenshot-${Date.now()} llm-fixture:text`,
  );
  await navigateToTask(page, taskId, projectId);
  await waitForChatForm(page);
  await waitForSendButton(page, 60000);

  const summarized = await csrfFetch(
    page,
    `/api/projects/${projectId}/tasks/${taskId}/summarize`,
    { method: 'POST' },
  );
  expect(summarized.ok).toBe(true);

  await expect(page.locator('.summarization-entry')).toBeVisible({ timeout: 60000 });
  await expect(
    page.locator('.chat-message.user').filter({ hasText: 'Context compaction will interrupt' }),
  ).toBeVisible();
  await waitForTaskState(page, projectId, taskId, runHasEnded, 60000);
  await page.locator('.task-detail-page').screenshot({ path: '/tmp/mike-compaction.png' });
});
