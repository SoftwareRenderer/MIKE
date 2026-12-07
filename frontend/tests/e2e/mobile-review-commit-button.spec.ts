import { test, expect, type Page } from '@playwright/test';
import { execSync } from 'child_process';
import { mkdirSync, writeFileSync } from 'fs';
import { dirname, join } from 'path';
import {
  createTaskViaApi, csrfFetch, isolatedProject, clearTasksAfterEach, gotoProject, ownProjectId,
  waitForTaskState, runHasEnded, waitForWorktree, getWorktreePath, clickCard,
} from './helpers';

// Each test runs a turn, so the file owns its project and releases its tasks when the test ends.
isolatedProject();
clearTasksAfterEach();

// Below the 768px breakpoint, where one column is on screen.
// `docs/api-contract.md → The manifest is read whether or not the panel is drawn`.
const PHONE = { width: 390, height: 844 };

// `data-bar` is what tells the four review bars apart; the class alone is never unique.
const commitButton = (page: Page) => page.locator('.chat-review-bar[data-bar="review"] .btn-commit-and-done');
const reviewBar = (page: Page) => page.locator('.chat-review-bar[data-bar="review"]');

/** stageWorktreeFile puts a file of the spec's own into a task's worktree and into its index.
 * `writeFileInWorktree` ignores a failed `git add`, so this reads the index and adds again. */
async function stageWorktreeFile(projectId: string, taskId: string, name: string): Promise<void> {
  const worktree = getWorktreePath(projectId, taskId);
  const target = join(worktree, name);
  mkdirSync(dirname(target), { recursive: true });
  writeFileSync(target, `work in ${name}\n`);
  await expect.poll(async () => {
    if (execSync(`git -C ${worktree} diff --cached --name-only`, { encoding: 'utf-8' }).includes(name)) return true;
    execSync(`git -C ${worktree} add ${name}`);
    return false;
  }, { timeout: 20000, message: `${name} is not staged in the task worktree` }).toBe(true);
}

/** runToReview runs the task's turn to the end: the worktree exists and the review bar offers the commit. */
async function runToReview(page: Page, projectId: string, unique: number): Promise<string> {
  const taskId = await createTaskViaApi(page, projectId, `mobile-commit-${unique} llm-fixture:text`);
  await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/move`, {
    method: 'POST', body: { status: 'in_progress' },
  });
  await waitForWorktree(projectId, taskId);
  await waitForTaskState(page, projectId, taskId, runHasEnded, 120000);
  return taskId;
}

test('a phone offers the commit from the chat, without the Changes panel ever being drawn', async ({ page }) => {
  test.setTimeout(180000);
  await page.setViewportSize(PHONE);
  let manifestReads = 0;
  page.on('request', r => {
    if (/\/tasks\/[^/]+\/diff\?parsed=1$/.test(r.url())) manifestReads++;
  });
  await gotoProject(page);
  const projectId = ownProjectId();
  const unique = Date.now();
  const taskId = await runToReview(page, projectId, unique);
  await stageWorktreeFile(projectId, taskId, `before-open-${unique}.txt`);

  await clickCard(page, taskId);
  await expect(reviewBar(page)).toBeVisible({ timeout: 20000 });
  // The Changes panel is the thing that must stay undrawn: `CardDetail` gates its content on `diffShown`,
  // so on a phone reading the chat the panel holds nothing at all while the bar already answers.
  await expect(page.locator('.column-diff .diff-content')).toHaveCount(0);
  await expect(commitButton(page)).toBeVisible({ timeout: 20000 });
  // One read per change, not one per settle: a manifest with a read in flight holds nothing.
  expect(manifestReads, `the task view read the whole manifest ${manifestReads} times while open`).toBeLessThan(10);
});

test('work staged while the phone shows the chat is offered as soon as the frame says so', async ({ page }) => {
  test.setTimeout(180000);
  await page.setViewportSize(PHONE);
  await gotoProject(page);
  const projectId = ownProjectId();
  const unique = Date.now();
  const taskId = await runToReview(page, projectId, unique);

  await clickCard(page, taskId);
  await expect(reviewBar(page)).toBeVisible({ timeout: 20000 });
  await expect(commitButton(page)).toHaveCount(0);

  await stageWorktreeFile(projectId, taskId, `after-open-${unique}.txt`);
  await expect(commitButton(page)).toBeVisible({ timeout: 20000 });
});
