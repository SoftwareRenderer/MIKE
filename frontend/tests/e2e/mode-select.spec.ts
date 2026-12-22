import { test, expect, type Page } from '@playwright/test';
import { getProjectId, gotoProject, isolatedProject } from './helpers';

// The file owns its project because the read-back is `getProjectId`, which answers the worker's claimed
// project: an earlier serial lane file claims it, while `/` would open the first-created fixture one.
isolatedProject();

/** Dismiss the Create Task modal. Named by its label: the shared button family carries no class a
 *  restyle has to keep, so a styling class here is a locator that breaks on a rename. */
const dismissTaskModal = (page: Page) =>
  page.locator('.modal').getByRole('button', { name: 'Cancel', exact: true });

// The mode the picker shows is the mode the task is created with. The picker's own choices, the
// auto-switch rule behind the "?" behaviour (`applyExploreModeRule`) and the "user chose it" override
// are `utils/__tests__/explore-mode.unit.ts`; what needs the browser is that the modal wires that rule
// to its button and that the choice reaches the board row — `operating_mode` is what later decides which
// tools the turn is given.

test.describe.serial('Create Task mode select', () => {
  test.beforeEach(async ({ page }) => {
    await gotoProject(page);
    await page.waitForSelector('.card', { timeout: 10000 });
  });

  test('offers Act, Plan and Explore, and the mode chosen from the dropdown is the one shown', async ({ page }) => {
    await page.locator('.add-task-btn').first().click();
    await expect(page.locator('.modal')).toBeVisible({ timeout: 5000 });

    await page.locator('.mode-btn').click();

    const dropdown = page.locator('.mode-dropdown');
    await expect(dropdown).toBeVisible({ timeout: 5000 });

    const options = page.locator('.mode-option');
    await expect(options).toHaveCount(3);

    await expect(options.nth(0)).toContainText('Act');
    await expect(options.nth(1)).toContainText('Plan');
    await expect(options.nth(2)).toContainText('Explore');

    await page.locator('.mode-option.plan').click();

    await expect(page.locator('.mode-btn .mode-label')).toHaveText('Plan');
    await expect(page.locator('.mode-btn .mode-icon.plan')).toBeVisible();
    await expect(page.locator('.mode-dropdown')).not.toBeVisible({ timeout: 5000 });

    await dismissTaskModal(page).click();
    await expect(page.locator('.modal')).not.toBeVisible({ timeout: 5000 });
  });

  test('a ? in the prompt switches the picker to Explore, and the created task carries that mode', async ({ page }) => {
    const projectId = await getProjectId(page);
    const uniquePrompt = `explore-qs-${Date.now()}`;

    await page.locator('.add-task-btn').first().click();
    await expect(page.locator('.modal')).toBeVisible({ timeout: 5000 });

    await expect(page.locator('.mode-btn .mode-label')).toHaveText('Act');

    await page.locator('#task-description').fill(`${uniquePrompt}? What is going on?`);

    await expect(page.locator('.mode-btn .mode-label')).toHaveText('Explore');
    await expect(page.locator('.mode-btn .mode-icon.explore')).toBeVisible();

    await page.locator('.modal .btn-primary').click();
    await expect(page.locator('.modal')).not.toBeVisible({ timeout: 5000 });

    // The stored row is read, not the label on the button.
    const task = await page.evaluate(async ({ pid, prompt }) => {
      const res = await fetch(`/api/projects/${pid}/board`);
      const board = await res.json();
      return board.tasks.find((t: any) => t.prompt?.includes(prompt)) || null;
    }, { pid: projectId, prompt: uniquePrompt });

    expect(task).not.toBeNull();
    expect(task.operating_mode).toBe('explore');
  });
});
