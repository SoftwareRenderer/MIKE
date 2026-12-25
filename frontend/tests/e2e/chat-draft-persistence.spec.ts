import { test, expect, type Page, type Locator } from '@playwright/test';
import {
  getProjectId, createTaskViaApi, navigateToTask, ensureTaskStarted, isolatedProject, gotoProject,
  sendMessage, waitForTurnAnswered, waitForTaskState, notInFlight, waitForSendButton, clearTasksAfterEach,
  readStored, csrfFetch, clickCard,
} from './helpers';

// The drafts store holds what the input box holds, empty included. Both directions are asked here: text the
// person typed comes back (a reload, or a task switched away from and back to), and text the person deleted
// has to leave the store too, or the next read of the draft paints it back into the box.
isolatedProject();
// Every test opens its own task, and a task holds its container against the executor's admission gate until
// it is deleted: see clearTasksAfterEach() in helpers.ts.
clearTasksAfterEach();

test.describe.configure({ mode: 'serial' });

/** shownTask reads the task this page is showing from the address the task view put there. */
function openTaskId(page: Page): string {
  return new URL(page.url()).searchParams.get('task')!;
}

/** draftOf answers what the `drafts` store holds for this task: the text, or null when it holds nothing. */
function storedDraft(page: Page, taskId: string): Promise<string | null> {
  return readStored<string>(page, 'drafts', taskId);
}

/** boxValue answers with the value of the chat input, or `absent` when the task view shows another task. */
function boxValue(page: Page): Promise<string> {
  return page.evaluate(() => document.querySelector<HTMLTextAreaElement>('.chat-form textarea')?.value ?? 'absent');
}

/** Open a task and hand back its chat box. Pinned to `text`: the task's own turn must answer and end. */
async function openTask(page: Page, projectId: string, label: string): Promise<Locator> {
  const taskId = await createTaskViaApi(page, projectId, `${label}-${Date.now()} llm-fixture:text`);
  await navigateToTask(page, taskId, projectId);
  await ensureTaskStarted(page, projectId, taskId);
  const textarea = page.locator('.chat-form textarea');
  await expect(textarea).toBeVisible();
  return textarea;
}

/** readyBox leaves the box ready for text: the task is idle, so no turn rebuilds it under a draft. */
async function idleBox(page: Page, projectId: string, taskId: string): Promise<Locator> {
  await waitForTaskState(page, projectId, taskId, notInFlight, 60000);
  await waitForSendButton(page);
  const textarea = page.locator('.chat-form textarea');
  await expect(textarea).toBeVisible();
  return textarea;
}

async function typeAndLetItSave(page: Page, textarea: Locator, text: string): Promise<void> {
  await textarea.click();
  await textarea.pressSequentially(text);
  await expect(textarea).toHaveValue(text);
  await expect.poll(() => storedDraft(page, openTaskId(page)),
      { message: 'the typed text reaches the drafts store' }).toBe(text);
}

/** deleteAll deletes the way a person does: select all, then backspace. */
async function deleteAll(textarea: Locator): Promise<void> {
  await textarea.click();
  await textarea.press('ControlOrMeta+a');
  await textarea.press('Backspace');
  await expect(textarea).toHaveValue('');
}

/**
 * The box's value, read `times` 200ms apart. Sampled rather than asserted once, because the rebuild that
 * puts a deleted draft back can land between two assertions. Await it after starting it to sample across
 * another wait.
 */
function sampleBox(page: Page, times: number): Promise<string[]> {
  return (async () => {
    const seen: string[] = [];
    for (let i = 0; i < times; i++) {
      seen.push(await boxValue(page));
      await page.waitForTimeout(200);
    }
    return seen;
  })();
}

/** heldReadings are the readings that hold text; `absent` is what the task view shows in the box's place. */
const filledSamples = (samples: string[]) => samples.filter(v => v !== '' && v !== 'absent');

/**
 * Delays every read of the `drafts` store, so a re-read is still in flight when the person deletes the
 * text; without the delay that window is a millisecond wide. `stopDelayingDraftReads` puts the prototype
 * back, so the assertions after the deletion read for real.
 */
async function delayDraftReads(page: Page, ms: number): Promise<void> {
  await page.evaluate((delay) => {
    const w = window as unknown as { __draftReads: number; __origGet?: IDBObjectStore['get'] };
    w.__draftReads = 0;
    const proto = IDBObjectStore.prototype;
    const origGet = proto.get;
    w.__origGet = origGet;
    proto.get = function (this: IDBObjectStore, key: IDBValidKey) {
      if (this.name !== 'drafts') return origGet.call(this, key);
      w.__draftReads++;
      const real = origGet.call(this, key);
      const delayed: { result: unknown; onsuccess: (() => void) | null; onerror: (() => void) | null } =
          { result: undefined, onsuccess: null, onerror: null };
      real.onsuccess = () => {
        delayed.result = real.result;
        setTimeout(() => delayed.onsuccess?.(), delay);
      };
      real.onerror = () => setTimeout(() => delayed.onerror?.(), delay);
      return delayed as unknown as IDBRequest;
    };
  }, ms);
}

async function stopDelayingDraftReads(page: Page): Promise<void> {
  await page.evaluate(() => {
    const w = window as unknown as { __origGet?: IDBObjectStore['get'] };
    if (w.__origGet) IDBObjectStore.prototype.get = w.__origGet;
  });
}

/** draftReadCount answers how many `drafts` reads the app started since `delayDraftReads`. */
function draftReadCount(page: Page): Promise<number> {
  return page.evaluate(() => (window as unknown as { __draftReads: number }).__draftReads);
}

/** A board frame is what makes this screen re-read the draft: it replaces the task row the chat's props come
 * from. A title update is the cheapest one to send. */
async function sendBoardFrame(page: Page, projectId: string, taskId: string): Promise<void> {
  await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}`, {
    method: 'PUT',
    body: { title: `board-frame-${Date.now()}` },
  });
}

/** createIdleTask makes a task with no opening turn, so the send under test is the only turn. */
async function createIdleTask(page: Page, projectId: string, label: string): Promise<string> {
  const created = await csrfFetch(page, `/api/projects/${projectId}/tasks`, {
    method: 'POST',
    body: { title: `${label}-${Date.now()}`, prompt: '', status: 'in_progress' },
  });
  if (!created.ok) throw new Error(`could not create idle task: ${JSON.stringify(created)}`);
  return created.data.id as string;
}

async function openIdleTask(page: Page, projectId: string, label: string): Promise<string> {
  const taskId = await createIdleTask(page, projectId, label);
  await navigateToTask(page, taskId, projectId);
  await waitForSendButton(page);
  return taskId;
}

/** sendSuccessfully sends through the real endpoint and lets the composer's draft debounce run. */
async function sendSuccessfully(page: Page, projectId: string, taskId: string, message: string): Promise<void> {
  const textarea = page.locator('.chat-form textarea');
  const responsePromise = page.waitForResponse(response =>
    response.url().includes(`/api/projects/${projectId}/tasks/${taskId}/send`) && response.request().method() === 'POST');
  await textarea.pressSequentially(message);
  await textarea.press('Enter');
  const response = await responsePromise;
  expect(response.ok()).toBe(true);
  await page.waitForTimeout(150);
  // Let any debounced write settle before the revisit; the assertions below check both surfaces.
  await storedDraft(page, taskId);
}

/** boxMeasure answers the box's own height and the height of the text inside it, as Chromium lays them out. */
function boxMeasure(page: Page): Promise<{ box: number; content: number }> {
  return page.evaluate(() => {
    const el = document.querySelector<HTMLTextAreaElement>('.chat-form textarea')!;
    return { box: el.clientHeight, content: el.scrollHeight };
  });
}

/** LONG_DRAFT is several lines, and short of the ceiling the stylesheet puts on the box. `fill` puts it in,
 * because Enter would send it. */
const LONG_DRAFT = [
  'the first line of a message left unsent,',
  'the second line,',
  'the third line,',
  'and the fourth.',
].join('\n');

test.describe('Chat draft text and the drafts store', () => {
  test.beforeEach(async ({ page }) => {
    await gotoProject(page);
    await page.waitForSelector('.project-item');
  });

  test('text typed into the box survives a reload', async ({ page }) => {
    const projectId = await getProjectId(page);
    const textarea = await openTask(page, projectId, 'draft-reload');
    const taskId = openTaskId(page);
    await idleBox(page, projectId, taskId);

    const text = 'hello world draft test';
    await typeAndLetItSave(page, textarea, text);

    await page.reload();
    await expect(page.locator('.task-detail-page')).toBeVisible();
    await expect(page.locator('.chat-form textarea')).toHaveValue(text);
  });

  test('text the person deleted empties the store and stays deleted across a reload', async ({ page }) => {
    const projectId = await getProjectId(page);
    const textarea = await openTask(page, projectId, 'draft-deleted');
    const taskId = openTaskId(page);
    await idleBox(page, projectId, taskId);

    await typeAndLetItSave(page, textarea, 'text that will be deleted');
    await deleteAll(textarea);

    await expect.poll(() => storedDraft(page, taskId),
        { message: 'the emptied box empties the drafts store' }).toBeNull();

    await page.reload();
    await expect(page.locator('.task-detail-page')).toBeVisible();
    await expect(page.locator('.chat-form textarea'), 'the reload painted back text nobody typed')
        .toHaveValue('');
  });

  test('each task has its own draft, and a deleted one stays deleted across a task switch', async ({ page }) => {
    const projectId = await getProjectId(page);
    const textareaA = await openTask(page, projectId, 'draft-task-a');
    const taskIdA = openTaskId(page);
    await idleBox(page, projectId, taskIdA);
    await typeAndLetItSave(page, textareaA, 'draft for task A');

    // A second task, then the board: the card click is a client-side switch, so no reload rebuilds the
    // box and the two drafts are told apart only by the key each was written under.
    const taskIdB = await createTaskViaApi(page, projectId, `draft-task-b-${Date.now()} llm-fixture:text`);
    // A task still sitting on its Start bar has no chat box to hold a draft, so B is started the way the
    // other tasks of this file are before the box is asked for anything.
    await ensureTaskStarted(page, projectId, taskIdB);
    await gotoProject(page);
    await expect(page.locator(`.card[data-task-id="${taskIdB}"]`)).toHaveCount(1);
    await clickCard(page, taskIdB);

    // B holds no text: not A's, and none of its own yet.
    await expect(page.locator('.chat-form textarea'), "task B opened holding task A's text").toHaveValue('');
    await typeAndLetItSave(page, page.locator('.chat-form textarea'), 'text B will lose');
    await deleteAll(page.locator('.chat-form textarea'));
    await expect.poll(() => storedDraft(page, taskIdB),
        { message: 'the emptied box empties the drafts store' }).toBeNull();

    // Back to A: its draft is where the reader left it, and B stays empty.
    await gotoProject(page);
    await clickCard(page, taskIdA);
    await expect(page.locator('.chat-form textarea'), 'the reopened box lost the text it was left with')
        .toHaveValue('draft for task A');
    await gotoProject(page);
    await clickCard(page, taskIdB);
    await expect(page.locator('.chat-form textarea'), 'the reopened box holds text nobody deleted')
        .toHaveValue('');
  });

  test('a draft that comes back grows the box it comes back into', async ({ page }) => {
    const projectId = await getProjectId(page);
    const textareaA = await openTask(page, projectId, 'draft-grown');
    const taskIdA = openTaskId(page);
    await idleBox(page, projectId, taskIdA);

    await textareaA.click();
    await textareaA.fill(LONG_DRAFT);
    await expect(textareaA).toHaveValue(LONG_DRAFT);
    await expect.poll(() => storedDraft(page, taskIdA),
        { message: 'the long draft reaches the drafts store' }).toBe(LONG_DRAFT);

    // Away to a second task and back, over the board's card click. The reopened box is a new component; only
    // the drafts store still holds the text.
    const taskIdB = await createTaskViaApi(page, projectId, `draft-grown-b-${Date.now()} llm-fixture:text`);
    await ensureTaskStarted(page, projectId, taskIdB);
    await gotoProject(page);
    await clickCard(page, taskIdB);
    await expect(page.locator('.chat-form textarea'), 'task B opened holding task A\'s text').toHaveValue('');
    // The empty box is the one line the report saw, measured on this screen and in this font.
    const oneLine = (await boxMeasure(page)).box;

    await gotoProject(page);
    await clickCard(page, taskIdA);
    const boxA = page.locator('.chat-form textarea');
    await expect(boxA, 'the reopened box lost the text it was left with').toHaveValue(LONG_DRAFT);

    const grown = await boxMeasure(page);
    expect(grown.box, 'the box that holds the draft is no taller than the empty one')
        .toBeGreaterThan(oneLine);
    expect(grown.content, 'the box shows the draft without scrolling inside itself')
        .toBeLessThanOrEqual(grown.box + 1);
  });

  test('deleted text does not come back into the box while the agent answers', async ({ page }) => {
    const projectId = await getProjectId(page);
    const textarea = await openTask(page, projectId, 'draft-during-turn');
    const taskId = openTaskId(page);
    await idleBox(page, projectId, taskId);

    // A message for the agent to answer, so other messages arrive around the deletion.
    await sendMessage(page, `write a note ${Date.now()} llm-fixture:text`);
    await waitForTurnAnswered(page, projectId, taskId);

    await typeAndLetItSave(page, textarea, 'half-written thought');
    await deleteAll(textarea);

    await sendMessage(page, `and another one ${Date.now()} llm-fixture:text`);
    const sampling = sampleBox(page, 40);
    await waitForTurnAnswered(page, projectId, taskId);
    const samples = await sampling;

    expect(filledSamples(samples), 'the agent answered and the box holds text again').toEqual([]);
    await expect(page.locator('.chat-form textarea')).toHaveValue('');
  });

  test('deleted text stays deleted when a re-read was in flight while it was deleted', async ({ page }) => {
    const projectId = await getProjectId(page);
    const textarea = await openTask(page, projectId, 'draft-mid-read');
    const taskId = openTaskId(page);
    await idleBox(page, projectId, taskId);

    await typeAndLetItSave(page, textarea, 'thought deleted mid-read');
    await delayDraftReads(page, 1500);

    // The deletion lands while that re-read is still on its way.
    const readsBefore = await draftReadCount(page);
    await sendBoardFrame(page, projectId, taskId);
    await expect
        .poll(() => draftReadCount(page), { message: 'the board frame re-ran the draft read' })
        .toBeGreaterThan(readsBefore);
    await deleteAll(textarea);
    await stopDelayingDraftReads(page);

    expect(filledSamples(await sampleBox(page, 12)),
        'the read that was in flight painted the deleted text back').toEqual([]);

    await expect.poll(() => storedDraft(page, taskId),
        { message: 'the deletion reaches the drafts store', timeout: 15000 }).toBeNull();
  });

  test('a successful send stays cleared when the task is switched away and back', async ({ page }) => {
    const projectId = await getProjectId(page);
    const taskId = await openIdleTask(page, projectId, 'draft-sent-switch');
    const message = `sent before switch ${Date.now()} llm-fixture:text`;
    await sendSuccessfully(page, projectId, taskId, message);
    const awayId = await createIdleTask(page, projectId, 'draft-sent-away');

    await clickCard(page, awayId);
    await expect(page.locator('.chat-form')).toBeVisible();
    await clickCard(page, taskId);
    await expect(page.locator('.chat-form')).toBeVisible();
    await page.waitForTimeout(300);
    await expect(page.locator('.chat-form textarea'), 'the sent text must not return with the task')
      .toHaveValue('', { timeout: 2000 });
    await expect.poll(() => storedDraft(page, taskId), { timeout: 2000 }).toBeNull();
  });

  test('a successful send stays cleared after a reload', async ({ page }) => {
    const projectId = await getProjectId(page);
    const taskId = await openIdleTask(page, projectId, 'draft-sent-reload');
    const textarea = page.locator('.chat-form textarea');
    const message = `sent before reload ${Date.now()} llm-fixture:text`;
    await sendSuccessfully(page, projectId, taskId, message);
    await page.reload();
    await expect(page.locator('.task-detail-page')).toBeVisible();
    await expect(page.locator('.chat-form')).toBeVisible();
    await page.waitForTimeout(300);
    await expect(textarea, 'the sent text must not return after reload').toHaveValue('', { timeout: 2000 });
    await expect.poll(() => storedDraft(page, taskId), { timeout: 2000 }).toBeNull();
  });

});
