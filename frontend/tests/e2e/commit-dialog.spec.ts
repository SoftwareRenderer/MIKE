import { test, expect, type Page } from '@playwright/test';
import { execSync } from 'child_process';
import { getProjectId, createTaskViaApi, csrfFetch, navigateToTask, worktreeExists, writeFileInWorktree, waitForWorktree, waitForTaskState, runHasEnded, isolatedProject, gotoProject } from './helpers';

// Each test file gets its own project: see isolatedProject() in helpers.ts.
isolatedProject();

// `-k`: the lane server signs its address with a CA of its own — docs/testing.md → Test environment.
function getConfig() {
  return JSON.parse(execSync('curl -sk https://localhost:3000/api/config', { encoding: 'utf-8' }));
}

/**
 * Drive a task into the state the commit dialog needs: worktree created, prompt answered (the
 * review bar shows "Resume" otherwise), one file STAGED (this flow never commits untracked
 * files), task in review, commit button rendered. Returns [taskId, commitButton].
 */
async function taskWithStagedChanges(page: Page, projectId: string, title: string, file: string) {
  const taskId = await createTaskViaApi(page, projectId, title);
  await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/move`, {
    method: 'POST',
    body: { status: 'in_progress' },
  });
  await waitForWorktree(projectId, taskId);
  await waitForTaskState(page, projectId, taskId, runHasEnded, 120000);
  writeFileInWorktree(projectId, taskId, file, `${file} content`);
  await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/move`, {
    method: 'POST',
    body: { status: 'review' },
  });
  await navigateToTask(page, taskId);
  await expect(page.locator('.chat-review-bar')).toBeVisible({ timeout: 60000 });
  const commitBtn = page.locator('.btn-commit-and-done');
  await expect(commitBtn).toBeVisible({ timeout: 60000 });
  return { taskId, commitBtn };
}

test.describe.serial('Commit Dialog', () => {
  let projectId: string;

  test.beforeEach(async ({ page }) => {
    await gotoProject(page);
    await page.waitForSelector('.project-item', { timeout: 60000 });
    projectId = await getProjectId(page);
  });

  test('should move task to Done without dialog when no changes', async ({ page }) => {
    const taskId = await createTaskViaApi(page, projectId, `commit-no-changes-${Date.now()}`);
    expect(taskId).not.toBe('');

    const moveResult = await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/move`, {
      method: 'POST',
      body: { status: 'review' },
    });
    expect(moveResult.ok).toBe(true);

    await navigateToTask(page, taskId);
    await expect(page.locator('.task-detail-page')).toBeVisible();

    await expect(page.locator('.chat-review-bar')).toBeVisible({ timeout: 60000 });

    // The review bar's Done button sits on the left; with no changes there is nothing to commit.
    const doneBtn = page.locator('.btn-move:has-text("Done")');
    if (await doneBtn.isVisible().catch(() => false)) {
      await doneBtn.click();
    } else {
      // Falls back to the first `.btn-commit-done`: the Done or Resume variant of the review bar.
      const commitBtn = page.locator('.btn-commit-done').first();
      await expect(commitBtn).toBeVisible({ timeout: 60000 });
      await commitBtn.click();
    }

    await expect(async () => {
      const task = await page.evaluate(async ({ pid, tid }) => {
        const res = await fetch(`/api/projects/${pid}/tasks/${tid}`);
        return res.ok ? res.json() : null;
      }, { pid: projectId, tid: taskId });
      expect(task?.status).toBe('done');
    }).toPass({ timeout: 60000 });

    // No changes means there is no commit dialog to confirm. This flow must never create one, so the
    // dialog is counted: `not.toBeVisible().catch(() => {})` is an assertion that cannot fail, and a
    // counted node is what reports one that appears.
    await expect(
      page.locator('[role="dialog"]').filter({ has: page.locator('.commit-textarea') }),
    ).toHaveCount(0);
  });

  test('should show commit dialog with changes and allow editing', async ({ page }) => {
    const taskId = await createTaskViaApi(page, projectId, `commit-with-changes-${Date.now()}`);
    expect(taskId).not.toBe('');

    // Moving only schedules worktree creation — wait for it, instead of falling through to a
    // branch that passes without opening the dialog.
    await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/move`, {
      method: 'POST',
      body: { status: 'in_progress' },
    });
    await waitForWorktree(projectId, taskId);
    // Wait for the run to end, not just for its last message: the executor can still be
    // writing the index after the answer. A trailing user row would also offer "Resume".
    await waitForTaskState(page, projectId, taskId, runHasEnded, 120000);

    // A staged file is what gates the commit button: `HandleCommitAndDone` commits
    // staged changes only, so an untracked file leaves the plain "Move to Done" variant.
    writeFileInWorktree(projectId, taskId, 'test-file.txt', 'test content for commit');

    await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/move`, {
      method: 'POST',
      body: { status: 'review' },
    });

    await navigateToTask(page, taskId);
    await expect(page.locator('.task-detail-page')).toBeVisible();

    await expect(page.locator('.chat-review-bar')).toBeVisible({ timeout: 60000 });

    // The diff stats arriving says changes exist.
    await expect(async () => {
      const diff = await page.evaluate(async ({ pid, tid }) => {
        const res = await fetch(`/api/projects/${pid}/tasks/${tid}/diff`);
        return res.ok ? await res.json() : null;
      }, { pid: projectId, tid: taskId });
      expect(diff).not.toBeNull();
    }).toPass({ timeout: 60000 });

    // The commit button is the one gated on staged changes — `.btn-commit-done` alone
    // also matches the Resume and plain Move-to-Done variants of the review bar.
    const commitBtn = page.locator('.btn-commit-and-done');
    await expect(commitBtn).toBeVisible({ timeout: 60000 });
    await commitBtn.click();

    // The commit dialog is named by the field only it draws: `[role="dialog"]` alone is never a
    // unique locator in this app.
    const commitDialog = page.locator('[role="dialog"]').filter({ has: page.locator('.commit-textarea') });
    await expect(commitDialog).toBeVisible({ timeout: 60000 });

    // The dialog shows "Generating commit message..." before the textarea holds the message.
    const textarea = page.locator('.commit-textarea');
    await expect(textarea).toBeVisible({ timeout: 60000 });

    // The message has to arrive over the preview stream — each frame the server writes is painted
    // into this textarea, so a non-empty value here is the client decoding the frame stream, and an
    // empty one is that decode silently producing nothing.
    await expect(textarea).not.toHaveValue('', { timeout: 20000 });
    expect((await textarea.inputValue()).trim()).not.toBe('');

    // Editing the message cancels the streaming generation.
    await textarea.fill('Edited commit message for testing');

    // The confirm button becomes enabled once streaming finishes or is cancelled.
    const confirmBtn = page.locator('.modal-footer .btn-primary');
    await expect(confirmBtn).toBeEnabled({ timeout: 60000 });

    await confirmBtn.click();

    await expect(async () => {
      const task = await page.evaluate(async ({ pid, tid }) => {
        const res = await fetch(`/api/projects/${pid}/tasks/${tid}`);
        return res.ok ? res.json() : null;
      }, { pid: projectId, tid: taskId });
      expect(task?.status).toBe('done');
    }).toPass({ timeout: 60000 });
  });

  test('should cancel commit dialog and keep task in review', async ({ page }) => {
    const { taskId, commitBtn } = await taskWithStagedChanges(page, projectId, `commit-cancel-${Date.now()}`, 'cancel-test.txt');
    await commitBtn.click();

    // Wait for dialog to appear: `[role="dialog"]` is never unique, so filter by the dialog's own field.
    const commitDialog = page.locator('[role="dialog"]').filter({ has: page.locator('.commit-textarea') });
    await expect(commitDialog).toBeVisible({ timeout: 60000 });

    await commitDialog.getByRole('button', { name: 'Cancel', exact: true }).click();

    await expect(commitDialog).not.toBeVisible({ timeout: 5000 });

    const task = await page.evaluate(async ({ pid, tid }) => {
      const res = await fetch(`/api/projects/${pid}/tasks/${tid}`);
      return res.ok ? res.json() : null;
    }, { pid: projectId, tid: taskId });
    expect(task?.status).toBe('review');
  });

  test('should cancel streaming commit message when user starts typing', async ({ page }) => {
    const { taskId, commitBtn } = await taskWithStagedChanges(page, projectId, `commit-cancel-type-${Date.now()}`, 'cancel-type-test.txt');
    await commitBtn.click();

    // The commit textarea is unique to this dialog, so it identifies the dialog.
    const textarea = page.locator('.commit-textarea');
    await expect(textarea).toBeVisible({ timeout: 60000 });

    const streamingIndicator = page.locator('.commit-progress');
    await expect(streamingIndicator).toBeVisible({ timeout: 60000 });

    await textarea.fill('My custom commit message');

    await expect(streamingIndicator).not.toBeVisible({ timeout: 5000 });

    await expect(textarea).toHaveValue('My custom commit message');

    const confirmBtn = page.locator('.modal-footer .btn-primary');
    await expect(confirmBtn).toBeEnabled();

    // A cancelled stream is a cancellation, not an outage: the app must not read the abort as a lost
    // connection, because going offline is what starts queueing every later write into IndexedDB.
    await expect(page.locator('.offline-screen')).toHaveCount(0);
  });
});
