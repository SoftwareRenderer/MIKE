import { test, expect } from '@playwright/test';
import { execSync } from 'child_process';
import { createTaskViaApi, csrfFetch, isolatedProject, clearTasksAfterEach, gotoProject, ownProjectId,
  waitForTaskState, runHasEnded, waitForWorktree, getWorktreePath, writeFileInWorktree, clickCard, getTaskData } from './helpers';

// Runs a turn and commits through the board, so it owns its own project and releases its tasks.
isolatedProject();
clearTasksAfterEach();

test.beforeEach(async ({ page }) => {
  await gotoProject(page);
  await expect(page.locator('.project-item').first()).toBeVisible({ timeout: 60000 });
});

/** Stage a file of the spec's own in a task's worktree. `writeFileInWorktree` ignores a `git add` that
 * fails, so this reads the index and adds the file again. */
async function stageWorktreeFile(projectId: string, taskId: string, name: string, content: string): Promise<void> {
  writeFileInWorktree(projectId, taskId, name, content);
  const worktree = getWorktreePath(projectId, taskId);
  await expect.poll(async () => {
    if (execSync(`git -C ${worktree} diff --cached --name-only`, { encoding: 'utf-8' }).includes(name)) return true;
    execSync(`git -C ${worktree} add ${name}`);
    return false;
  }, { timeout: 20000, message: `${name} is not staged in the task worktree` }).toBe(true);
}

test('a commit made on the board leaves the review bar\'s commit button idle', async ({ page }) => {
  test.setTimeout(180000);
  const unique = Date.now();
  const projectId = ownProjectId();
  const title = `commit-slot-${unique} llm-fixture:text`;
  const taskId = await createTaskViaApi(page, projectId, title);

  // The turn its own prompt runs moves the task to Review. A transcript ending on the user's row makes
  // the bar answer with "Resume" instead of a commit button.
  await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/move`, {
    method: 'POST',
    body: { status: 'in_progress' },
  });
  await waitForWorktree(projectId, taskId);
  await waitForTaskState(page, projectId, taskId, runHasEnded, 120000);

  // Nothing below writes to the worktree while a turn runs: the turn's own writes land later.
  await stageWorktreeFile(projectId, taskId, `slot-${unique}.txt`, 'committed from the board\n');

  // Click the commit on the CARD, not in the chat: the chat clears the project's commit slot when its own
  // request returns, the card does not. A slot nobody released draws the spinner below.
  const cardCommit = page.locator('.card', { hasText: title })
    .getByRole('button', { name: /and move to Done$/ });
  await expect(cardCommit).toBeVisible({ timeout: 20000 });
  await cardCommit.click({ force: true });

  // Filter the commit dialog by its own field: `[role="dialog"]` is never unique.
  const dialog = page.locator('[role="dialog"]').filter({ has: page.locator('.commit-textarea') });
  await expect(dialog).toBeVisible({ timeout: 10000 });
  await dialog.locator('.commit-textarea').fill(`committed from the board ${unique}`);
  const confirm = page.locator('.modal-footer .btn-primary');
  await expect(confirm).toBeEnabled({ timeout: 15000 });
  await confirm.click();
  await expect.poll(async () => (await getTaskData(page, projectId, taskId)).status, { timeout: 30000 }).toBe('done');

  // Move the task back to Review through its own bar, inside the app. The commit slot lives in this
  // page's memory: a page load empties it, and the spec proves nothing.
  await clickCard(page, taskId);
  await page.locator('.chat-review-bar[data-bar="done"] button', { hasText: 'Review' }).click();
  await expect(page.locator('.chat-review-bar[data-bar="review"]')).toBeVisible({ timeout: 15000 });

  // Give the button something to commit. With the branch merged the bar answers with "Move to Done", and
  // a screen holding no commit button proves nothing.
  await stageWorktreeFile(projectId, taskId, `slot-${unique}-again.txt`, 'work after the merge\n');

  const commitButton = page.locator('.chat-review-bar[data-bar="review"] .btn-commit-and-done');
  await expect(commitButton).toBeVisible({ timeout: 20000 });
  // The sentence names the branch it hands the work to, so only its tail is fixed.
  await expect(commitButton,
    'the review bar is stuck on "Committing…": the project\'s commit slot was never released').toHaveText(
    /and move to Done$/);
});
