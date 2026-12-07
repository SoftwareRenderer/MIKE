import { test, expect, type Page } from '@playwright/test';
import { writeFileSync, rmSync, mkdirSync } from 'node:fs';
import { execSync } from 'node:child_process';
import { join } from 'path';
import { csrfFetch, createTaskViaApi, enText, navigateToTask, selectProject, signedInPage } from './helpers';

// Gutter line selection in the Explorer code editor. A click on a line number opens the Create Task modal
// as an interactive floating window: no dim, the app behind stays usable, and the selected lines are
// prefilled below two leading newlines, so the caret starts above the reference and the description is
// typed first. A multi-line range comes from the editor's own text selection: clicking a line number
// inside a multi-line highlighted range selects the whole range. Hovering a line number inside such a
// selection previews the range before any click - the inner lines show a centered vertical connector
// instead of their numbers, and the hovered line shows the chat bubble that a click confirms.
//
// One Create button (plus the auto-start toggle, on by default) creates the task and opens a floating task
// view with Chat only. It does not navigate: the explorer stays behind. "Open task" then navigates to the
// full task view, and browser back restores the explorer with the last-viewed file and its scroll position.
//
// Isolation: this file's repo is per worker (/tmp/kanban-test-repo-line-task-<worker>), never the shared
// kanban-test-repo. A fixed name lets one worker delete a repo another worker is editing.

const WORKER = process.env.TEST_PARALLEL_INDEX || '0';
const LT_REPO = `/tmp/kanban-test-repo-line-task-${WORKER}`;
const LINES_FILE = 'lines.txt';
// Tall file for the scroll-restoration test (must be scrollable).
const LONG_FILE = 'long.txt';
const LONG_LINES = Array.from({ length: 400 }, (_, i) => `long line ${i + 1}`);

const LINES = [
  'alpha one',
  'bravo two',
  'charlie three',
  'delta four',
  'echo five',
  'foxtrot six',
  'golf seven',
  'hotel eight',
];

/** refFor builds the prefilled prompt for a gutter selection: two newlines first, then the reference
 *  block, so the caret starts at the top, above the reference. */
function refFor(start: number, end = start): string {
  let s = `lines.txt:${start === end ? start : `${start}-${end}`}`;
  for (let i = start; i <= end; i++) s += `\n${i}: ${LINES[i - 1]}`;
  return '\n\n' + s;
}

/** findTaskByPrompt finds a task by a unique substring of its prompt, which is the server's answer. */
async function findTaskByPrompt(
  page: Page,
  projectId: string,
  needle: string,
): Promise<{ id: string; status: string; parent_task_id?: string } | null> {
  return await page.evaluate(async ({ pid, n }) => {
    const res = await fetch(`/api/projects/${pid}/board`);
    const board = await res.json();
    const t = (board.tasks || []).find((task: any) => (task.prompt || '').includes(n));
    return t ? { id: t.id, status: t.status, parent_task_id: t.parent_task_id ?? null } : null;
  }, { pid: projectId, n: needle });
}

test.describe('Editor gutter line selection → Create Task', () => {
  test.describe.configure({ mode: 'serial' });
  let projectId = '';

  test.beforeAll(async ({ browser }) => {
    rmSync(LT_REPO, { recursive: true, force: true });
    mkdirSync(LT_REPO, { recursive: true });
    writeFileSync(join(LT_REPO, LINES_FILE), LINES.join('\n') + '\n');
    writeFileSync(join(LT_REPO, LONG_FILE), LONG_LINES.join('\n') + '\n');
    execSync('git init', { cwd: LT_REPO, stdio: 'ignore' });
    execSync(`git add ${LINES_FILE} ${LONG_FILE}`, { cwd: LT_REPO, stdio: 'ignore' });
    execSync('git -c user.email="test@kanban.local" -c user.name="Test" commit -m "Initial commit"', {
      cwd: LT_REPO,
      stdio: 'ignore',
    });

    const { context, page } = await signedInPage(browser, { landing: null });
    try {
      const res = await csrfFetch(page, '/api/projects', {
        method: 'POST',
        body: { path: LT_REPO },
      });
      if (!res.ok) throw new Error(`create line-task project: ${JSON.stringify(res.data)}`);
      projectId = res.data.id;
    } finally {
      await context.close();
    }
  });

  test.afterAll(async ({ browser }) => {
    const { context, page } = await signedInPage(browser, { landing: null });
    try {
      if (projectId) {
        await csrfFetch(page, `/api/projects/${projectId}`, { method: 'DELETE' });
      }
    } finally {
      await context.close();
    }
    rmSync(LT_REPO, { recursive: true, force: true });
  });

  async function openProjectExplorer(page: Page) {
    await page.goto('/');
    await page.waitForSelector('.project-item', { timeout: 10000 });
    await selectProject(page, projectId);
    await page.waitForSelector('.top-bar', { timeout: 10000 });
    await page.locator('.explorer-btn').click();
    await expect(page.locator('.explorer-view')).toBeVisible({ timeout: 10000 });
  }

  /** waitEditorStable waits until the editor's box stops moving (the split-pane ResizeObserver settles).
   *  Gutter clicks are pixel-precise, so a shifting layout would mis-target lines. */
  async function waitEditorStable(page: Page) {
    const get = async () => {
      const b = await page.locator('.cm-editor').boundingBox();
      return b ? `${Math.round(b.x)}:${Math.round(b.y)}:${Math.round(b.width)}:${Math.round(b.height)}` : '';
    };
    let prev = await get();
    for (let i = 0; i < 20 && prev !== ''; i++) {
      await page.waitForTimeout(100);
      const cur = await get();
      if (cur === prev) return;
      prev = cur;
    }
  }

  async function openLinesFile(page: Page) {
    await page.locator('.file-browser-item', { hasText: LINES_FILE }).click();
    await expect(page.locator('.cm-editor')).toBeVisible({ timeout: 10000 });
    await expect(page.locator('.cm-content')).toContainText(LINES[0], { timeout: 10000 });
    await expect(gutterLine(page, 1)).toBeVisible();
    await waitEditorStable(page);
  }

  /** createButton is the line-task modal's single Create button, scoped to the modal dialog by its
   *  accessible name: ExplorerView is also a role=dialog, and its toolbar has "Create new file/folder"
   *  buttons. */
  function createButton(page: Page) {
    return page
      .getByRole('dialog', { name: /Create (Task|Subtask)/ })
      .getByRole('button', { name: /^Create Task/ });
  }

  function gutterLine(page: Page, n: number) {
    // .cm-gutterElement inside the git gutter; nth(n-1) = document line n
    return page.locator('.cm-gutter.cm-gitGutter .cm-gutterElement').nth(n - 1);
  }

  async function clickGutterLine(page: Page, n: number) {
    const box = await gutterLine(page, n).boundingBox();
    expect(box).toBeTruthy();
    await page.mouse.click(box.x + box.width / 2, box.y + box.height / 2);
  }

  /** dragEditorText selects the editor text spanning lines `from`..`to` — a normal multi-line editor
   *  selection, which is what a gutter multi-line selection reads. */
  async function dragEditorText(page: Page, from: number, to: number) {
    const line = (n: number) => page.locator('.cm-content .cm-line').nth(n - 1);
    const a = await line(from).boundingBox();
    const b = await line(to).boundingBox();
    expect(a && b).toBeTruthy();
    // Drag from the start of line `from` to the start of line `to`.
    await page.mouse.move(a!.x + 4, a!.y + a!.height / 2);
    await page.mouse.down();
    // Step through so mousemove events extend the selection progressively.
    const steps = 6;
    for (let i = 1; i <= steps; i++) {
      await page.mouse.move(b!.x + 4, a!.y + ((b!.y - a!.y) * i) / steps);
    }
    await page.mouse.up();
  }

  /** expectGutterHoverBubble asserts the gutter hover affordance on line n: the number is hidden, the
   *  bubble is shown, and the native "create task" tooltip is present. */
  async function expectGutterHoverBubble(page: Page, n: number) {
    const cell = gutterLine(page, n);
    await cell.hover();
    const hover = await cell.evaluate((el) => ({
      numHidden: (() => {
        const num = el.querySelector('[data-line] > span:last-child');
        return num ? getComputedStyle(num).visibility === 'hidden' : false;
      })(),
      bubble: getComputedStyle(el, '::after').backgroundImage.includes('svg'),
      title: el.querySelector('[data-line]')?.getAttribute('title') ?? null,
    }));
    expect(hover).toEqual({ numHidden: true, bubble: true, title: enText('editor.createTaskFromLines') });
  }

  /** gutterStates reports the gutter row state of each line: number hidden, connector shown, bubble. */
  async function gutterStates(page: Page, lines: number[]) {
    return page.evaluate((ns) => {
      const rows = [...document.querySelectorAll('.cm-gutter.cm-gitGutter .cm-gutterElement')];
      return ns.map((n) => {
        const el = rows[n - 1];
        const num = el.querySelector('[data-line] > span:last-child');
        return {
          numHidden: num ? getComputedStyle(num).visibility === 'hidden' : null,
          connector: getComputedStyle(el, '::before').content !== 'none',
          bubble: getComputedStyle(el, '::after').backgroundImage.includes('svg'),
        };
      });
    }, lines);
  }

  async function expectLineTaskModal(page: Page, prompt: string) {
    await expect(page.locator('#modal-title')).toBeVisible({ timeout: 10000 });
    const textarea = page.locator('#task-description');
    await expect(textarea).toBeVisible();
    await expect(textarea).toHaveValue(prompt, { timeout: 5000 });
  }

  /** expectFloatingModalOverlay asserts the line-task modal is a floating window: a transparent
   *  click-through overlay. */
  async function expectFloatingModalOverlay(page: Page) {
    const overlay = page.locator('.overlay.overlay-floating');
    await expect(overlay).toBeVisible();
    const style = await overlay.evaluate((el) => {
      const cs = getComputedStyle(el);
      return { bg: cs.backgroundColor, pe: cs.pointerEvents };
    });
    expect(['transparent', 'rgba(0, 0, 0, 0)']).toContain(style.bg);
    expect(style.pe).toBe('none');
  }

  async function dismissTaskModal(page: Page) {
    // The floating modal owns Escape only while focus is inside it; a click in the background moves focus,
    // so the modal is focused again first.
    await page.locator('#task-description').click();
    // Escape opens the "Discard task?" confirmation, because the prefilled prompt is not empty
    await page.keyboard.press('Escape');
    await page.getByRole('button', { name: 'Discard' }).click();
    await expect(page.locator('#modal-title')).toBeHidden({ timeout: 5000 });
  }

  test('clicking a line number opens the modal prefilled with that line', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await expect(gutterLine(page, 1)).toHaveCSS('cursor', 'pointer');
    await expectGutterHoverBubble(page, 1);
    await clickGutterLine(page, 1);
    await expectLineTaskModal(page, refFor(1));
    await expect(page.locator('#modal-title')).toHaveText('Create Task');
    // Caret starts at the top — the description is typed above the reference
    expect(await page.locator('#task-description').evaluate((el) => el.selectionStart)).toBe(0);
    await expectFloatingModalOverlay(page);
    // One Create button in this variant; the key-hint suffix is part of its accessible name.
    await expect(createButton(page)).toBeVisible();
    await expect(page.getByRole('button', { name: /Create in background/ })).toBeHidden();
    await expect(page.getByRole('button', { name: /Create and Open Task/ })).toBeHidden();
    const toggle = page.locator('.toggle-switch[aria-label="Auto start after creating"]');
    await expect(toggle).toBeVisible();
    await expect(toggle).toHaveAttribute('aria-checked', 'true');
    await dismissTaskModal(page);
  });

  test('clicking a line inside the editor text selection prefills the whole range', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await dragEditorText(page, 5, 6);
    // Click a line number INSIDE the highlighted range (line 6, the last one)
    await clickGutterLine(page, 6);
    await expectLineTaskModal(page, refFor(5, 6));
    await dismissTaskModal(page);
  });

  test('hovering a gutter line inside a text selection previews the range with a centered connector', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    // Highlight lines 4–7 in the editor, then hover the middle line number (5) without clicking it.
    await dragEditorText(page, 4, 7);
    const cell = gutterLine(page, 5);
    await cell.hover();
    // The connector renders only in the git gutter: gutterLineClass applies the class in every gutter, so
    // the CSS is scoped to cm-gitGutter, and a duplicate line in the fold gutter is the failure.
    const connectorInOtherGutter = await page.evaluate(() => {
      for (const g of document.querySelectorAll('.cm-gutter')) {
        if (g.classList.contains('cm-gitGutter')) continue;
        for (const el of g.querySelectorAll<HTMLElement>('.cm-gutterElement')) {
          if (getComputedStyle(el, '::before').content !== 'none') return true;
        }
      }
      return false;
    });
    expect(connectorInOtherGutter).toBe(false);
    // numbers; hovered line 5 shows the chat bubble (its connector yields);
    // inner line 6 shows the centered vertical connector.
    expect(await gutterStates(page, [4, 5, 6, 7])).toEqual([
      { numHidden: false, connector: false, bubble: false },
      { numHidden: true, connector: false, bubble: true },
      { numHidden: true, connector: true, bubble: false },
      { numHidden: false, connector: false, bubble: false },
    ]);
    await page.mouse.move(5, 5);
    expect(await gutterStates(page, [4, 5, 6, 7])).toEqual([
      { numHidden: false, connector: false, bubble: false },
      { numHidden: false, connector: false, bubble: false },
      { numHidden: false, connector: false, bubble: false },
      { numHidden: false, connector: false, bubble: false },
    ]);
    // Clicking confirms the range: the modal opens with the full 4–7 reference, and the confirmed selection
    // keeps the connector behind it.
    await clickGutterLine(page, 5);
    await expectLineTaskModal(page, refFor(4, 7));
    await page.mouse.move(5, 5); // park the mouse so no hover state interferes
    expect(await gutterStates(page, [4, 5, 6, 7])).toEqual([
      { numHidden: false, connector: false, bubble: false },
      { numHidden: true, connector: true, bubble: false },
      { numHidden: true, connector: true, bubble: false },
      { numHidden: false, connector: false, bubble: false },
    ]);
    await dismissTaskModal(page);
  });

  test('clicking a line outside the text selection selects only that line', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await dragEditorText(page, 1, 2);
    // Click a gutter line OUTSIDE the highlighted range
    await clickGutterLine(page, 4);
    await expectLineTaskModal(page, refFor(4));
    await dismissTaskModal(page);
  });

  test('the app behind the floating modal stays interactive', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await clickGutterLine(page, 1);
    await expectLineTaskModal(page, refFor(1));
    // Click the editor content still visible to the right of the centered modal: the cursor moves in the
    // background editor while the modal stays open with its prefill untouched.
    const modalBox = await page.locator('.modal').boundingBox();
    const editorBox = await page.locator('.cm-content').boundingBox();
    const lineBox = await gutterLine(page, 4).boundingBox();
    const clickX = modalBox.x + modalBox.width + 40;
    expect(clickX).toBeLessThan(editorBox.x + editorBox.width);
    const activeLine = () =>
      page.evaluate(() =>
        [...document.querySelectorAll('.cm-gutter.cm-gitGutter .cm-gutterElement')].findIndex((el) =>
          el.classList.contains('cm-activeLineGutter'),
        ),
      );
    expect(await activeLine()).toBe(0); // cursor still on line 1
    await page.mouse.click(clickX, lineBox.y + lineBox.height / 2);
    await expect.poll(activeLine, { timeout: 5000 }).toBe(3); // cursor moved to line 4
    await expect(page.locator('#task-description')).toHaveValue(refFor(1));
    await dismissTaskModal(page);
  });

  test('Create with auto-start opens the floating task view and starts the task', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await clickGutterLine(page, 2);
    await expectLineTaskModal(page, refFor(2));
    await createButton(page).click();
    // The modal closed with no navigation: the explorer is still visible and the URL is unchanged.
    await expect(page.locator('#modal-title')).toBeHidden({ timeout: 10000 });
    await expect(page.locator('.explorer-view')).toBeVisible();
    await expect(page).not.toHaveURL(/task=/);
    const floating = page.locator('.task-detail-page.floating');
    await expect(floating).toBeVisible({ timeout: 10000 });
    await expect(floating.locator('.mobile-tab-bar')).toHaveCount(0);
    await expect(floating.locator('.column-chat')).toBeVisible();
    await expect(floating.locator('.column-diff')).toBeHidden();
    // Task left the backlog (auto-started); the mock LLM keeps it running
    await expect.poll(async () => {
      const t = await findTaskByPrompt(page, projectId, 'lines.txt:2');
      return t?.status ?? 'missing';
    }, { timeout: 20000 }).not.toBe('backlog');
  });

  test('the floating chat streams task output in real time', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await clickGutterLine(page, 7);
    await expectLineTaskModal(page, refFor(7));
    await createButton(page).click();
    const floating = page.locator('.task-detail-page.floating');
    await expect(floating).toBeVisible({ timeout: 10000 });
    // The task is newly created, so its chat history is empty — anything in
    // the floating chat can only come from LIVE WS events. The mock routes
    // this prompt to the plan flow (the plan-first skill is in every system prompt), so the first LLM call
    // is a create_task tool call, and that tool-call entry must appear in the floating chat. The floating
    // task is not appStore.selectedTask, so App's onTaskEvent gate must let its events through.
    // first(), not a bare locator: the routed flow can emit several tool calls, and the
    // assertion is about liveness, not about their number.
    await expect(floating.locator('.tool-call-entry').first()).toBeVisible({ timeout: 30000 });
  });

  test('the floating view is chat-only with Close, Delete and Open task buttons', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await clickGutterLine(page, 3);
    await expectLineTaskModal(page, refFor(3));
    await createButton(page).click();
    const floating = page.locator('.task-detail-page.floating');
    await expect(floating).toBeVisible({ timeout: 10000 });
    await expect(floating.locator('.column-context')).toBeHidden();
    // The chat fills the window: its width is a 3-column share, and without the floating stretch rule the
    // right part of the window sits blank.
    const pageBox = await floating.boundingBox();
    const chatBox = await floating.locator('.column-chat').boundingBox();
    expect(pageBox && chatBox, 'floating page/chat boxes').toBeTruthy();
    expect(Math.abs(chatBox!.width - pageBox!.width)).toBeLessThanOrEqual(4);
    const header = floating.locator('.header');
    await expect(header.getByRole('button', { name: 'Close (Esc)' })).toBeVisible();
    await expect(header.getByRole('button', { name: 'Delete task' })).toBeVisible();
    await expect(header.getByRole('button', { name: 'Open task' })).toBeVisible();
    await expect(header.getByRole('button', { name: 'Open terminal' })).toHaveCount(0);
    await expect(header.getByRole('button', { name: 'Open explorer' })).toHaveCount(0);
    // Close (X), and the explorer stays open with the file.
    await floating.locator('.btn-back').click();
    await expect(floating).toBeHidden({ timeout: 5000 });
    await expect(page.locator('.explorer-view')).toBeVisible();
  });

  test('Open task navigates to the full task view', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await clickGutterLine(page, 5);
    await expectLineTaskModal(page, refFor(5));
    // Keep auto-start off — deterministic, no LLM run
    const toggle = page.locator('.toggle-switch[aria-label="Auto start after creating"]');
    await toggle.click();
    await expect(toggle).toHaveAttribute('aria-checked', 'false');
    await createButton(page).click();
    const floating = page.locator('.task-detail-page.floating');
    await expect(floating).toBeVisible({ timeout: 10000 });
    await floating.getByRole('button', { name: 'Open task' }).click();
    // The full task view replaces the floating window; the URL gains task=
    await expect(floating).toBeHidden({ timeout: 5000 });
    await expect(page.locator('.task-detail-page:not(.floating)')).toBeVisible({ timeout: 10000 });
    await expect(page).toHaveURL(/task=/);
    await page.locator('.task-detail-page .btn-back').click();
    await expect(page.locator('.task-detail-page')).toBeHidden({ timeout: 5000 });
  });

  test('browser back restores the explorer with the last file and scroll', async ({ page }) => {
    await openProjectExplorer(page);
    await page.locator('.file-browser-item', { hasText: LONG_FILE }).first().click();
    await page.waitForSelector('.explorer-view .cm-editor', { timeout: 10000 });
    await waitEditorStable(page);
    const savedTop = await page.evaluate(() => {
      const scroller = document.querySelector('.explorer-view .file-editor.active .cm-scroller');
      scroller!.scrollTop = 2000;
      return scroller!.scrollTop;
    });
    // Wait for the throttled scroll pipeline (a 200ms editor step, then a 300ms tab save) to flush
    await page.waitForTimeout(600);
    // Create a task from a line in the middle of the viewport. The gutter is virtualized (the rendered
    // buffer extends past the viewport), so the line at the viewport center comes from the CM6 view;
    // clicking an off-screen buffered line would make Playwright scroll the editor first.
    const lineNo = await page.evaluate(() => {
      // __view is exposed on the .cm-editor root by FileEditor's createEditor
      const v = (document.querySelector('.explorer-view .file-editor.active .cm-editor') as any)?.__view;
      const pos = v.posAtCoords({ x: 10, y: v.scrollDOM.clientHeight / 2 });
      return v.state.doc.lineAt(pos).number;
    });
    await page.locator(`.cm-gutter.cm-gitGutter [data-line="${lineNo}"]`).click();
    await expectLineTaskModal(page, `\n\nlong.txt:${lineNo}\n${lineNo}: long line ${lineNo}`);
    const toggle = page.locator('.toggle-switch[aria-label="Auto start after creating"]');
    await toggle.click();
    await createButton(page).click();
    const floating = page.locator('.task-detail-page.floating');
    await expect(floating).toBeVisible({ timeout: 10000 });
    await floating.getByRole('button', { name: 'Open task' }).click();
    await expect(page.locator('.task-detail-page:not(.floating)')).toBeVisible({ timeout: 10000 });
    // The task explorer shares the project's editor-tab storage key, so mounting it must not wipe the
    // project explorer's persisted scroll state; a tab save without the scroll fields is the failure. Its
    // tab save flushes on mount.
    await page.locator('.task-detail-page:not(.floating) .header')
      .getByRole('button', { name: 'Open explorer' }).click();
    await expect(page.locator('.explorer-view')).toBeVisible({ timeout: 10000 });
    await page.waitForTimeout(500);
    // Browser back → full task view → the previous URL entry
    // (view=explorer&file=long.txt)
    await page.goBack();
    await expect(page.locator('.task-detail-page:not(.floating)')).toBeVisible({ timeout: 10000 });
    await page.goBack();
    await expect(page.locator('.explorer-view')).toBeVisible({ timeout: 10000 });
    await expect(page.locator('.editor-tab.active .editor-tab-name'),
      "the address bar named this file, so this is the tab that has to be open — the editor's text cannot "
      + 'answer which file is open, because CodeMirror renders only the lines in view')
      .toHaveText(LONG_FILE, { timeout: 10000 });
    // For a few frames after a pane opens, CodeMirror rewrites its own scroll offset, so a landing counts
    // only for what the next frame keeps of it.
    await expect.poll(async () => {
      const top = await page.evaluate(() =>
        document.querySelector('.explorer-view .file-editor.active .cm-scroller')?.scrollTop ?? -1);
      return Math.abs(top - savedTop);
    }, {
      timeout: 15000,
      message: 'the restored scroll offset never landed — the pane kept the offset it was created with',
    }).toBeLessThanOrEqual(40);
  });

  test('delete from the floating view removes the task', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await clickGutterLine(page, 6);
    await expectLineTaskModal(page, refFor(6));
    const toggle = page.locator('.toggle-switch[aria-label="Auto start after creating"]');
    await toggle.click();
    await createButton(page).click();
    const floating = page.locator('.task-detail-page.floating');
    await expect(floating).toBeVisible({ timeout: 10000 });
    await floating.getByRole('button', { name: 'Delete task' }).click();
    // Confirm dialog (shared with the full task view's delete)
    await page.locator('.btn-confirm').click();
    await expect(floating).toBeHidden({ timeout: 5000 });
    // Task is gone from the board (server truth)
    await expect.poll(async () => await findTaskByPrompt(page, projectId, 'lines.txt:6'), { timeout: 10000 })
      .toBeNull();
  });

  test('auto-start off leaves the task in the backlog (floating view still opens)', async ({ page }) => {
    await openProjectExplorer(page);
    await openLinesFile(page);
    await clickGutterLine(page, 4);
    await expectLineTaskModal(page, refFor(4));
    const toggle = page.locator('.toggle-switch[aria-label="Auto start after creating"]');
    await toggle.click();
    await expect(toggle).toHaveAttribute('aria-checked', 'false');
    await createButton(page).click();
    await expect(page.locator('#modal-title')).toBeHidden({ timeout: 10000 });
    await expect(page.locator('.task-detail-page.floating')).toBeVisible({ timeout: 10000 });
    // The task exists and stays in the backlog, after giving any auto-start a chance to happen wrongly.
    await expect.poll(async () => {
      const t = await findTaskByPrompt(page, projectId, 'lines.txt:4');
      return t ? t.status : 'missing';
    }, { timeout: 20000 }).toBe('backlog');
    // Close the floating view for the next tests
    await page.locator('.task-detail-page.floating .btn-back').click();
    await expect(page.locator('.task-detail-page.floating')).toBeHidden({ timeout: 5000 });
  });

  test('the default create-task flow offers Auto start off, one Create button, and a dimmed modal', async ({ page }) => {
    await openProjectExplorer(page);
    // Open the modal the usual way (C shortcut is board-scoped; close the explorer first)
    await page.locator('.explorer-view .close-btn').click();
    await expect(page.locator('.board')).toBeVisible({ timeout: 10000 });
    await page.keyboard.press('c');
    await expect(page.locator('#modal-title')).toBeVisible({ timeout: 5000 });
    // One default button; its key-hint suffix is part of the accessible name.
    await expect(
      page.getByRole('dialog', { name: 'Create Task' }).getByRole('button', { name: /^Create Task/ }),
    ).toBeVisible();
    await expect(page.getByRole('button', { name: /Create in background/ })).toBeHidden();
    await expect(page.getByRole('button', { name: /Create and Open Task/ })).toBeHidden();
    // The board offers Auto start and leaves it off; the editor's flow opens with it on.
    const toggle = page.locator('.toggle-switch[aria-label="Auto start after creating"]');
    await expect(toggle).toBeVisible();
    await expect(toggle).toHaveAttribute('aria-checked', 'false');
    // A default modal is not floating: the dimmed overlay stays.
    const overlay = page.locator('.overlay');
    const style = await overlay.evaluate((el) => getComputedStyle(el).backgroundColor);
    expect(['transparent', 'rgba(0, 0, 0, 0)']).not.toContain(style);
    await page.locator('#task-description').fill('');
    await page.keyboard.press('Escape');
    await expect(page.locator('#modal-title')).toBeHidden({ timeout: 5000 });
  });

  test('task explorer line selection opens the modal as a subtask', async ({ page }) => {
    const parentTaskId = await createTaskViaApi(page, projectId, `line-task parent ${Date.now()}`);
    await navigateToTask(page, parentTaskId, projectId);
    await page.locator('[aria-label="Open explorer"]').click();
    await expect(page.locator('.explorer-view')).toBeVisible({ timeout: 10000 });
    // Open the file from the task worktree (initialized on mount)
    await expect(page.locator('.file-entry', { hasText: LINES_FILE })).toBeVisible({ timeout: 20000 });
    await page.locator('.file-entry', { hasText: LINES_FILE }).click();
    await expect(page.locator('.cm-editor')).toBeVisible({ timeout: 10000 });
    await expect(page.locator('.cm-content')).toContainText(LINES[0], { timeout: 10000 });
    await waitEditorStable(page);
    await clickGutterLine(page, 8);
    await expectLineTaskModal(page, refFor(8));
    await expect(page.locator('#modal-title')).toHaveText('Create Subtask');
    await expect(page.locator('.parent-label')).toContainText('Subtask of:');
    // Keep auto-start off so the assertions below are deterministic
    const toggle = page.locator('.toggle-switch[aria-label="Auto start after creating"]');
    await toggle.click();
    await expect(toggle).toHaveAttribute('aria-checked', 'false');
    await createButton(page).click();
    await expect(page.locator('#modal-title')).toBeHidden({ timeout: 10000 });
    await expect(page.locator('.task-detail-page.floating')).toBeVisible({ timeout: 10000 });
    await expect.poll(async () => {
      const t = await findTaskByPrompt(page, projectId, 'lines.txt:8');
      return t ? { parent: t.parent_task_id, status: t.status } : null;
    }, { timeout: 20000 }).toEqual({ parent: parentTaskId, status: 'backlog' });
  });

});