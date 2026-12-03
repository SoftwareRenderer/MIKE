import { test, expect } from '@playwright/test';
import {
  getProjectId, createTaskViaApi, navigateToTask, isolatedProject, gotoProject,
} from './helpers';
// Each test file gets its own project, because it starts a turn: see isolatedProject() in helpers.ts.
isolatedProject();


// Create Task modal — Escape behaviour. Escape closes only the dialog, not the Task View behind
// it, and warns that changes will be lost when the description is not blank.

test.describe.serial('Create Task modal Escape behavior', () => {
  test.beforeEach(async ({ page }) => {
    await gotoProject(page);
    await page.waitForSelector('.project-item', { timeout: 10000 });
  });

  test('Esc with a non-blank description warns before closing and keeps the Task View open', async ({ page }) => {
    const projectId = await getProjectId(page);
    const taskId = await createTaskViaApi(page, projectId, `esc-warn-${Date.now()}`);
    await navigateToTask(page, taskId);
    await expect(page.locator('.task-detail-page')).toBeVisible({ timeout: 10000 });

    await page.locator('.task-item-add').first().click();
    await expect(page.locator('#task-description')).toBeVisible({ timeout: 5000 });

    await page.fill('#task-description', 'unsaved description');
    await page.keyboard.press('Escape');

    await expect(page.locator('.confirm-message')).toBeVisible({ timeout: 5000 });
    await expect(page.locator('.confirm-message')).toContainText('changes will be lost');

    await expect(page.locator('#task-description')).toBeVisible();
    await expect(page.locator('.task-detail-page')).toBeVisible();

    await page.locator('.btn-cancel').click();
    await expect(page.locator('.confirm-message')).not.toBeVisible();
    await expect(page.locator('#task-description')).toBeVisible();

    // Escape again, then confirm the discard: the modal closes and the Task View stays open.
    await page.keyboard.press('Escape');
    await expect(page.locator('.confirm-message')).toBeVisible({ timeout: 5000 });
    await page.locator('.btn-confirm').click();
    await expect(page.locator('#task-description')).not.toBeVisible({ timeout: 5000 });
    await expect(page.locator('.task-detail-page')).toBeVisible();
  });

  test('Esc with a blank description closes the modal immediately without warning', async ({ page }) => {
    const projectId = await getProjectId(page);
    const taskId = await createTaskViaApi(page, projectId, `esc-blank-${Date.now()}`);
    await navigateToTask(page, taskId);
    await expect(page.locator('.task-detail-page')).toBeVisible({ timeout: 10000 });

    await page.locator('.task-item-add').first().click();
    await expect(page.locator('#task-description')).toBeVisible({ timeout: 5000 });

    await page.keyboard.press('Escape');
    await expect(page.locator('#task-description')).not.toBeVisible({ timeout: 5000 });
    await expect(page.locator('.confirm-message')).not.toBeVisible();

    await expect(page.locator('.task-detail-page')).toBeVisible();
  });
});
