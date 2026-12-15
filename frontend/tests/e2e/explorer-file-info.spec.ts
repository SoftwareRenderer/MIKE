import { test, expect, type Page } from '@playwright/test';
import { chmodSync, existsSync, mkdirSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { getProjectId, gotoProject, isolatedProject, ownProjectPath, selectProject } from './helpers';

// The Explorer's context menu reports what a file is
//
// A stat under the jail and a byte count the browser has never seen: only a real file in a real project
// puts those together. The row shapes — a gone path, a folder's floor, the refusal sentence — are held by
// `file-info-modal.unit.svelte.ts` and `handler_fs_stat_test.go`.
//
// Each test writes into the project its worker owns and takes its files out again, so the watcher finds no
// leftovers. It starts no turn and reads no config.

isolatedProject();

function projectDir(): string {
  const dir = ownProjectPath();
  if (!dir) throw new Error('this spec must call isolatedProject() to own a project directory');
  return dir;
}

/** Put one file in the project's own checkout, with the permissions its row will be asked to report. */
function write(rel: string, bytes: Buffer | string): void {
  const target = join(projectDir(), rel);
  mkdirSync(dirname(target), { recursive: true });
  writeFileSync(target, bytes);
  chmodSync(target, 0o644);
}

/** Open this project's Explorer and wait for its listing. */
async function openExplorer(page: Page): Promise<void> {
  await gotoProject(page);
  const projectId = await getProjectId(page);
  await selectProject(page, projectId);
  await expect(page.locator('.top-bar')).toBeVisible({ timeout: 10000 });
  await page.locator('.explorer-btn').click();
  await expect(page.locator('.file-browser-list')).toBeVisible({ timeout: 10000 });
}

async function rightClickAndChoose(page: Page, name: string, item: string): Promise<void> {
  const row = page.locator('.file-browser-item', { hasText: name }).first();
  await expect(row).toBeVisible({ timeout: 10000 });
  await row.click({ button: 'right' });
  const menu = page.locator('.file-context-menu');
  await expect(menu).toBeVisible();
  await menu.locator('[role="menuitem"]', { hasText: item }).click();
}

/**
 * The Info dialog. `role="dialog"` alone is never unique here — the branch view is one too, and it holds
 * the very listing whose row opened this dialog — so the dialog is picked out by the table only it draws.
 */
function infoDialog(page: Page) {
  return page.locator('[role="dialog"][aria-modal="true"]').filter({ has: page.locator('.fi-table') });
}

test.describe('Explorer file info', () => {
  test.describe.configure({ mode: 'serial' });

  const written: string[] = [];
  test.afterAll(() => {
    for (const rel of written.splice(0)) {
      const target = join(projectDir(), rel);
      if (existsSync(target)) rmSync(target, { recursive: true, force: true });
    }
  });

  test('a file reports its size, its permissions and when it changed', async ({ page }) => {
    written.push('info-file.txt');
    write('info-file.txt', 'nine byte');
    await openExplorer(page);
    await rightClickAndChoose(page, 'info-file.txt', 'Info');

    const dialog = infoDialog(page);
    await expect(dialog).toBeVisible();
    // One selection is titled by the thing it is about.
    await expect(dialog.locator('h2')).toHaveText('info-file.txt');
    await expect(dialog.locator('thead th')).toHaveText(['Name', 'Kind', 'Size', 'Modified']);

    const row = dialog.locator('tbody tr');
    await expect(row).toHaveCount(1);
    await expect(row.locator('.fi-name')).toHaveText('info-file.txt');
    await expect(row.locator('td').nth(1)).toHaveText('File');
    // The size is the server's stat, not anything the listing carried.
    await expect(row.locator('.fi-cell-size')).toHaveText('9 B');
    // A dialog about a moment must show one rather than an empty cell.
    await expect(row.locator('.fi-cell-date')).not.toBeEmpty();    await expect(row.locator('.fi-cell-name')).toContainText(join(projectDir(), 'info-file.txt'));
    // With room for it the column answers when, not which day; the phone block below is the other half.
    await expect(row.locator('.fi-cell-date .fi-when-full')).toBeVisible();
    await expect(row.locator('.fi-cell-date .fi-when-day')).toBeHidden();
    await expect(row.locator('.fi-meta')).toContainText('0644');

    await dialog.getByRole('button', { name: 'Close', exact: true }).click();
    await expect(dialog).toHaveCount(0);
  });

  test('a folder reports how many things it holds and how big they are', async ({ page }) => {
    written.push('info-folder');
    write('info-folder/one.txt', '12345678');
    write('info-folder/nested/two.txt', '12345');
    await openExplorer(page);
    await rightClickAndChoose(page, 'info-folder', 'Info');

    const dialog = infoDialog(page);
    await expect(dialog).toBeVisible();
    const row = dialog.locator('tbody tr');
    await expect(row.locator('td').nth(1)).toHaveText('Folder');
    await expect(row.locator('.fi-cell-size')).toContainText('13 B');
    // one.txt, the nested folder, and the file inside it: the count is of entries, not of files.
    await expect(row.locator('.fi-cell-size')).toContainText('3 items');
    // The line above the table counts the selection.
    await expect(dialog.locator('.fi-summary')).toContainText('1 item');
    await expect(dialog.locator('.fi-summary')).toContainText('1 folder');
  });

  test('a selection is answered as rows under one line that counts them', async ({ page }) => {
    written.push('info-a.txt', 'info-b.txt');
    write('info-a.txt', 'aaa');
    write('info-b.txt', 'bbbb');
    await openExplorer(page);

    await page.locator('.file-browser-item', { hasText: 'info-a.txt' }).first().click();
    await page.locator('.file-browser-item', { hasText: 'info-b.txt' }).first().click({ modifiers: ['ControlOrMeta'] });
    await rightClickAndChoose(page, 'info-b.txt', 'Info');

    const dialog = infoDialog(page);
    await expect(dialog.locator('h2')).toHaveText('File info');
    await expect(dialog).toBeVisible();
    await expect(dialog.locator('tbody tr')).toHaveCount(2);
    await expect(dialog.locator('.fi-summary')).toContainText('2 items');
    // Counted by the server, not summed from anything the browser already held.
    await expect(dialog.locator('.fi-summary')).toContainText('7 B');
    // Rows travel in the order the selection was made.
    await expect(dialog.locator('tbody tr', { hasText: 'info-a.txt' }).locator('.fi-cell-size')).toHaveText('3 B');
    await expect(dialog.locator('tbody tr', { hasText: 'info-b.txt' }).locator('.fi-cell-size')).toHaveText('4 B');
  });
});

// A phone's modal body cannot hold four columns and a readable name. Below 600px of pane the table runs past
// it and pans sideways while Size and Modified stay at the right edge, and a name wraps instead of relying
// on a hover tooltip a thumb cannot open. The block above and `file-info-modal.unit.svelte.ts` hold
// everything else about this dialog — which figure lands in which row, the gone path, the folder's floor,
// the refusal sentence; only this geometry needs a real screen.
test.describe('Explorer file info on a phone', () => {
  // Serial, because one afterAll drains the file both tests write.
  test.describe.configure({ mode: 'serial' });
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true, isMobile: true });

  /** Longer than the name column ever gets, so the pan has something to reach. */
  const LONG = 'quarterly-reporting-export-summary_2026-12-15_final.txt';

  const written: string[] = [];
  test.afterAll(() => {
    for (const rel of written.splice(0)) {
      const target = join(projectDir(), rel);
      if (existsSync(target)) rmSync(target, { recursive: true, force: true });
    }
  });

  /** Open the Info dialog over the one long name, by the route a thumb takes. */
  async function openLongInfo(page: Page): Promise<ReturnType<typeof infoDialog>> {
    written.push(LONG);
    write(LONG, 'one long line\n'.repeat(20));
    // The sidebar row `openExplorer` clicks is off-screen on a phone, so this opens the project by its
    // deep link, the route `explorer-archive-listing.spec.ts` takes.
    await gotoProject(page);
    await expect(page.locator('.top-bar')).toBeVisible({ timeout: 10000 });
    await page.locator('.explorer-btn').tap();
    const row = page.locator('.file-browser-item', { hasText: LONG });
    await expect(row).toBeVisible({ timeout: 10000 });
    await row.click({ button: 'right' });
    const menu = page.locator('.file-context-menu');
    await expect(menu).toBeVisible({ timeout: 10000 });
    await menu.locator('[role="menuitem"]', { hasText: 'Info' }).tap();
    const dialog = infoDialog(page);
    await expect(dialog.locator('.fi-table')).toBeVisible({ timeout: 10000 });
    return dialog;
  }

  /**
   * The listing's geometry at its current scroll position, for the one row this file writes. `nameUnder`
   * and `pinnedOnTop` are read together: a sample with nothing under the pinned column says nothing about
   * which is on top.
   */
  const listingGeometry = (page: Page) =>
    page.evaluate(() => {
      const box = (sel: string) => document.querySelector<HTMLElement>(sel)!.getBoundingClientRect();
      const scroller = document.querySelector<HTMLElement>('.fi-scroll')!;
      const pane = scroller.getBoundingClientRect();
      const name = box('.fi-cell-name');
      const size = box('.fi-cell-size');
      const date = box('.fi-cell-date');
      // A name that cannot shorten itself cuts its own text, so the cut shows on the span, not the cell.
      const cut = (sel: string) => {
        const el = document.querySelector<HTMLElement>(sel)!;
        return el.scrollWidth - el.clientWidth;
      };
      // Just inside the pinned size column, where a panned name passes under it.
      const at = { x: size.left + 6, y: size.top + size.height / 2 };
      const hit = document.elementFromPoint(at.x, at.y);
      return {
        pans: scroller.scrollWidth - scroller.clientWidth,
        scrolled: scroller.scrollLeft,
        nameLeft: Math.round(name.left),
        room: name.width,
        // How much name is readable beside the pinned columns at this scroll position.
        nameVisible: size.left - Math.max(name.left, pane.left),
        // How much of the name column still sits under the pinned columns. Positive is what the pan is for.
        nameHidden: name.right - size.left,
        nameCut: cut('.fi-name'),
        pathCut: cut('.fi-path'),
        dateCut: cut('.fi-cell-date'),
        widths: [Math.round(size.width), Math.round(date.width)],
        // A pinned column answers ~0 here, except at the table's own end.
        paneGap: Math.round(pane.right - date.right),
        offscreen: date.right - window.innerWidth,
        nameUnder: at.x >= name.left && at.x <= name.right && at.y >= name.top && at.y <= name.bottom,
        pinnedOnTop: hit !== null && hit.closest('.fi-cell-size') !== null,
      };
    });

  test('pans the name column with size and modified held on screen', async ({ page }) => {
    await openLongInfo(page);

    const before = await listingGeometry(page);
    expect(before.room, 'the name column has no more room than the pane gives it').toBeGreaterThanOrEqual(230);
    expect(before.nameVisible, 'the pinned columns leave too little of the name readable').toBeGreaterThanOrEqual(150);
    expect(before.nameCut, 'a name is shortened with an ellipsis a thumb cannot ask the rest of').toBe(0);
    expect(before.pathCut, 'a path is shortened with an ellipsis').toBe(0);
    expect(before.dateCut, 'the date is shortened with an ellipsis').toBe(0);
    expect(before.pans, 'the listing does not reach past the pane at all').toBeGreaterThan(0);
    expect(before.nameHidden, 'none of the name hides under the pinned columns, so there is nothing to pan to').toBeGreaterThan(0);
    // A pinned column sits at the pane's right edge, and nothing hangs off the screen.
    expect(Math.abs(before.paneGap), 'the modified column is not pinned to the pane\'s right edge').toBeLessThanOrEqual(4);
    expect(before.offscreen, 'a pinned column sits off the screen').toBeLessThanOrEqual(0.5);

    // A quarter of the way along the pan, where a name still reaches under a pinned column.
    await page.locator('.fi-scroll').evaluate(el => {
      el.scrollLeft = Math.round((el.scrollWidth - el.clientWidth) / 4);
    });
    const partway = await listingGeometry(page);
    expect(partway.scrolled, 'the listing took no scroll at all').toBeGreaterThan(0);
    expect(partway.nameLeft, 'the names never slid sideways').toBeLessThan(before.nameLeft);
    expect(partway.nameHidden, 'the pan left nothing under the pinned columns to check').toBeGreaterThan(6);
    expect(partway.nameUnder, 'nothing is panned under the pinned columns here').toBe(true);
    expect(partway.pinnedOnTop, 'a panned name paints over the size column it slid under').toBe(true);

    // The swipe is the browser's own, so this measures the room and the pinned columns, not the gesture.
    await page.locator('.fi-scroll').evaluate(el => { el.scrollLeft = el.scrollWidth; });
    const panned = await listingGeometry(page);
    expect(panned.scrolled, 'the far end of the pan cannot be reached').toBeGreaterThanOrEqual(before.pans - 0.5);
    expect(panned.nameHidden, 'panning to the end still leaves part of the name under the pinned columns').toBeLessThanOrEqual(0.5);

    // A column that slid with the content would now sit a pane-width from the pane's edge. The measure is
    // held to a pixel or two: an auto-layout table re-resolves its columns once the sticky offsets apply.
    for (const [where, g] of [['part-way', partway], ['at the far end', panned]] as const) {
      expect(Math.abs(g.widths[0] - before.widths[0]), `the size column lost its measure ${where}`).toBeLessThanOrEqual(2);
      expect(Math.abs(g.widths[1] - before.widths[1]), `the modified column lost its measure ${where}`).toBeLessThanOrEqual(2);
      expect(Math.abs(g.paneGap), `the modified column left the pane's right edge ${where}`).toBeLessThanOrEqual(4);
    }
  });

  test('shows the day in the Modified column and keeps the whole moment in its tooltip', async ({ page }) => {
    const dialog = await openLongInfo(page);

    const dateCell = dialog.locator('.fi-cell-date').first();
    await expect(dateCell.locator('.fi-when-day')).toBeVisible();
    await expect(dateCell.locator('.fi-when-full')).toBeHidden();

    const shown = (await dateCell.locator('.fi-when-day').innerText()).trim();
    const tooltip = await dateCell.getAttribute('title');
    expect(shown, 'the day column drew nothing').not.toBe('');
    expect(tooltip, 'the day is drawn with no moment behind it').toContain(shown);
    expect((tooltip ?? '').length, 'the tooltip is the day itself, so the time was given up').toBeGreaterThan(shown.length);
  });
});
