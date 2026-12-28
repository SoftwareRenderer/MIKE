import { test, expect, type Locator } from '@playwright/test';
import {
  apiGetJson,
  clearTasksAfterEach,
  gotoProject,
  isolatedProject,
  navigateToTask,
  ownProjectId,
} from './helpers';

isolatedProject();
clearTasksAfterEach();

const MOUNTS = [
  {
    host_path: '/tmp/kanban-mount/go',
    container_path: '/root/.cache/go-build',
    mode: 'rw',
  },
  {
    host_path: '/tmp/kanban-mount/node_modules',
    container_path: '/home/sandbox/MIKE/frontend/node_modules',
    mode: 'ro',
  },
];

async function expectModeUpperRight(row: Locator): Promise<void> {
  const card = await row.boundingBox();
  const paths = await row.locator('.sandbox-mount-paths').boundingBox();
  const mode = await row.locator('.sandbox-mode').boundingBox();
  if (!card || !paths || !mode) throw new Error('the mount row or its measured children are missing');

  // The badge must sit beside the path stack, not below it.
  expect(mode.y).toBeLessThan(paths.y + paths.height / 2);
  expect(mode.x).toBeGreaterThan(paths.x + paths.width / 2);
  expect(Math.abs(card.x + card.width - (mode.x + mode.width))).toBeLessThan(12);
}

test('keeps the read-only mount mode at the upper right on a narrow screen', async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await gotoProject(page);
  const projectId = ownProjectId();
  const board = await apiGetJson<{ tasks?: { id: string }[] }>(page, `/api/projects/${projectId}/board`);
  const taskId = board.tasks?.[0]?.id;
  if (!taskId) throw new Error('the isolated project has no task to open');

  // Stub only the project response; the real task and modal remain in the browser.
  const withMounts = (project: Record<string, unknown>) => project.id === projectId
    ? { ...project, sandbox_enabled: true, sandbox_mounts: MOUNTS }
    : project;
  await page.route('**/api/projects', async (route) => {
    const response = await route.fetch();
    const projects = await response.json();
    await route.fulfill({ response, json: projects.map(withMounts) });
  });
  await page.route(`**/api/projects/${projectId}`, async (route) => {
    const response = await route.fetch();
    const project = await response.json();
    await route.fulfill({ response, json: withMounts(project) });
  });

  await navigateToTask(page, taskId, projectId);
  await page.locator('.sandbox-btn').click();
  const row = page.locator('.sandbox-item-mount').first();
  await expect(row).toBeVisible();
  await expectModeUpperRight(row);
});
