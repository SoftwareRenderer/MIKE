import { test, expect, type Page } from '@playwright/test';
import { atTopOfList } from '../../src/lib/utils/chat-window';
import {
  isolatedProject, gotoProject, getProjectId, csrfFetch, navigateToTask, waitForChatFormReady,
  seedChatRows,
} from './helpers';

// A task opens on the newest window and older rows arrive a page at a time. Scrolling is the only
// affordance for that — nothing is rendered asking the reader to click. Whether a page pushed the reader
// down the screen is a layout question, so it is measured here; the reducer behind it is unit-tested in
// `src/lib/utils/__tests__/chat-window.unit.ts`.
isolatedProject();

const SEED_ROWS = 200;

/** Where the reader is: the first entry with pixels below the top edge of the scroll viewport. */
function viewportAnchor(page: Page): Promise<{ id: string; top: number } | null> {
  return page.evaluate(() => {
    const list = document.querySelector('.chat-messages') as HTMLElement;
    const top = list.getBoundingClientRect().top;
    for (const node of Array.from(list.querySelectorAll<HTMLElement>('.chat-entry[data-entry-id]'))) {
      const box = node.getBoundingClientRect();
      if (box.bottom > top) return { id: node.dataset.entryId as string, top: box.top - top };
    }
    return null;
  });
}

/** A named entry's top, in offsets from the top edge of the scroll viewport; null once it is unrendered. */
function entryTop(page: Page, id: string): Promise<number | null> {
  return page.evaluate((entryId) => {
    const list = document.querySelector('.chat-messages') as HTMLElement;
    const node = list.querySelector<HTMLElement>(`.chat-entry[data-entry-id="${entryId}"]`);
    return node ? node.getBoundingClientRect().top - list.getBoundingClientRect().top : null;
  }, id);
}

/** The ids rendered, oldest first — a repeat is one row held by two pages. */
function renderedIds(page: Page): Promise<string[]> {
  // `.chat-entry` is the row; a user row nests a `.sticky-user-message` carrying the same
  // data-entry-id, which is the pinned label, not a second copy of the row.
  return page.evaluate(() =>
    Array.from(document.querySelectorAll<HTMLElement>('.chat-messages .chat-entry[data-entry-id]')).map(n => n.dataset.entryId as string));
}

/**
 * One wheel notch. A reader never gets away from the distance older rows are fetched from: every page that
 * arrives above them holds their row in place, so a notch is spent on rows the fetch only just brought, and
 * a short one never gets past that distance. Measured: 150px notches walk 60 of themselves and stop 556px
 * short of the edge; 1500px notches reach it.
 */
const WHEEL_NOTCH = 1500;

/** Park the pointer on the list, since a wheel goes where the pointer is. */
async function parkOnList(page: Page): Promise<void> {
  const box = await page.locator('.chat-messages').boundingBox();
  expect(box, 'no chat list to scroll').not.toBeNull();
  await page.mouse.move(box!.x + box!.width / 2, box!.y + box!.height / 2);
}

/** Where the reader is in the list and how tall their view of it is, as the app's own edge rule needs. */
function listPosition(page: Page): Promise<{ scrollTop: number; viewportHeight: number }> {
  return page.evaluate(() => {
    const el = document.querySelector('.chat-messages') as HTMLElement;
    return { scrollTop: el.scrollTop, viewportHeight: el.clientHeight };
  });
}

/**
 * The edge older rows are fetched from, however many notches the realized heights take. Scrolling is the way
 * a reader does it: writing `scrollTop` is not a gesture, and the follow tracker reads an unexplained move as
 * the document shifting under the reader and pins it back to the bottom, so the reader never reaches the edge.
 */
async function wheelToTopEdge(page: Page): Promise<void> {
  await parkOnList(page);
  let at = await listPosition(page);
  for (let i = 0; i < 60 && !atTopOfList(at.scrollTop, at.viewportHeight); i++) {
    await page.mouse.wheel(0, -WHEEL_NOTCH);
    await page.waitForTimeout(40);
    at = await listPosition(page);
  }
  expect(atTopOfList(at.scrollTop, at.viewportHeight),
    `the wheel never reached the edge older rows are fetched from (scrollTop ${at.scrollTop} of a `
    + `${at.viewportHeight}-pixel view)`).toBe(true);
}

/** The reader has stopped travelling: three reads a beat apart see the same row under the same offset.
 *  The anchoring loop holds a row in place only while nobody is still driving (`readerScrolledUp`,
 *  `src/lib/utils/chat-window.ts`), so a page released while the last notch is still coasting is answered
 *  with the reader left at the edge — the app's own rule, not a slide this spec is about. */
async function settledAnchor(page: Page): Promise<{ id: string; top: number } | null> {
  let previous = await viewportAnchor(page);
  let repeats = 0;
  await expect.poll(async () => {
    const now = await viewportAnchor(page);
    const still = !!now && !!previous && now.id === previous.id && now.top === previous.top;
    repeats = still ? repeats + 1 : 0;
    previous = now;
    return repeats;
  }, { timeout: 10000, intervals: [250] }).toBeGreaterThanOrEqual(2);
  return previous;
}

/**
 * Hold the first older window in flight until the test releases it, and every page after it for the rest of
 * the test. The reader's position has to be read while the first page is still out — a timed stall is a
 * guess at how long the round trip takes — and a second page landing mid-measurement is a whole page of
 * slide that has nothing to do with the one this reads.
 */
function olderWindowGate(): { arm: (page: Page) => Promise<void>; release: () => void } {
  let asked = false;
  let releaseFirst = () => {};
  return {
    arm: async (page: Page) => {
      await page.route(url => url.searchParams.has('before'), async route => {
        if (asked) return new Promise<void>(() => { /* held for the rest of the test */ });
        asked = true;
        await new Promise<void>(resolve => { releaseFirst = resolve; });
        await route.continue();
      });
    },
    release: () => releaseFirst(),
  };
}

/** The reader's row has stopped moving: three reads a beat apart see the same offset. Entries realize their
 *  heights over several frames, and an offset sampled in the middle of that is not where the reader is. */
async function settledEntryTop(page: Page, id: string): Promise<number | null> {
  let previous = await entryTop(page, id);
  let repeats = 0;
  await expect.poll(async () => {
    const now = await entryTop(page, id);
    repeats = now === previous ? repeats + 1 : 0;
    previous = now;
    return repeats;
  }, { timeout: 10000, intervals: [250] }).toBeGreaterThanOrEqual(2);
  return previous;
}

async function openConversation(page: Page, rows = SEED_ROWS): Promise<{ projectId: string; taskId: string }> {
  await gotoProject(page);
  await page.waitForSelector('.project-item', { timeout: 10000 });
  const projectId = await getProjectId(page);
  const created = await csrfFetch(page, `/api/projects/${projectId}/tasks`, {
    method: 'POST',
    body: { title: `windowed-${Date.now()}`, prompt: 'windowed history fixture', status: 'in_progress' },
  });
  expect(created.ok, `create task: ${JSON.stringify(created.data)}`).toBe(true);
  const taskId: string = created.data.id;
  await seedChatRows(page, projectId, taskId, rows, 'windowed');
  await navigateToTask(page, taskId, projectId);
  await waitForChatFormReady(page);
  await expect(page.locator('.chat-messages [data-entry-id]').first()).toBeVisible({ timeout: 15000 });
  return { projectId, taskId };
}

test.describe('Chat history window', () => {
  test('opens on the newest rows, and scrolling up is the only way to the older ones', async ({ page }) => {
    test.setTimeout(120000);
    await openConversation(page);

    const loaded = await renderedIds(page);
    expect(loaded.length, 'the first paint holds a window, not the thread').toBeLessThan(SEED_ROWS);
    expect(new Set(loaded).size, 'one row rendered twice').toBe(loaded.length);
    await expect(page.getByText('Load earlier messages')).toHaveCount(0);
  });

  test('scrolling to the top of the list brings the older rows, unasked', async ({ page }) => {
    test.setTimeout(120000);
    await openConversation(page);
    const beforeIds = await renderedIds(page);

    await wheelToTopEdge(page);
    await expect(async () => {
      expect((await renderedIds(page)).length).toBeGreaterThan(beforeIds.length);
    }).toPass({ timeout: 15000 });

    const afterIds = await renderedIds(page);
    expect(new Set(afterIds).size, 'a row on two pages is rendered twice').toBe(afterIds.length);
    expect(afterIds.slice(-beforeIds.length), 'the rows held before the page are no longer in the list')
        .toEqual(beforeIds);
  });

  test('older rows arriving leave the reader on the row they were reading', async ({ page }) => {
    test.setTimeout(120000);
    await openConversation(page);
    const gate = olderWindowGate();
    await gate.arm(page);

    await wheelToTopEdge(page);
    // Come back down inside the rows the reader has reached. The edge is where the fetch is asked for, not
    // where a reader reads: parked at `scrollTop` 0 the anchor competes with the browser clamping the
    // viewport there, and the state this measures — a reader on a row of their own — is the one below it.
    await parkOnList(page);
    await page.mouse.wheel(0, 400);
    // The first page is in the gate's hands: this is the row the reader will still want when it lands, read
    // only once the reader has come to rest.
    const before = await settledAnchor(page);
    expect(before, 'no entry in the viewport to anchor on').not.toBeNull();
    const beforeIds = await renderedIds(page);
    gate.release();

    await expect(async () => {
      expect((await renderedIds(page)).length).toBeGreaterThan(beforeIds.length);
    }).toPass({ timeout: 15000 });

    const after = await settledEntryTop(page, before!.id);
    expect(after, 'the row the reader was reading is no longer rendered').not.toBeNull();
    expect(Math.abs(after! - before!.top), 'older rows slid the reader off their row').toBeLessThan(60);

    const afterIds = await renderedIds(page);
    expect(new Set(afterIds).size, 'a row on two pages is rendered twice').toBe(afterIds.length);
  });

  /** One notch, deliberately not a row's height or a divisor of one: sampled positions then land inside a
   *  row rather than always on its edge, which is what separates the reader's travel from a slide. */
  const FLING_NOTCH = 137;
  const FLING_NOTCHES = 26;

  /** Instruments the list for one fling: how often the app wrote `scrollTop`, how many older pages arrived,
   *  where the row under the top edge sat on every frame, and when each wheel went. */
  async function armFling(page: Page): Promise<void> {
    await page.evaluate(() => {
      const list = document.querySelector('.chat-messages') as HTMLElement;
      const w = window as unknown as { __fling: FlingState };
      const state: FlingState = { writes: 0, pages: 0, wheels: [], frames: [], releasedAt: 0 };
      w.__fling = state;

      const scrollTop = Object.getOwnPropertyDescriptor(Element.prototype, 'scrollTop')!;
      Object.defineProperty(list, 'scrollTop', {
        configurable: true,
        get() { return scrollTop.get!.call(this); },
        set(value: number) { state.writes++; scrollTop.set!.call(this, value); },
      });
      list.addEventListener('wheel', (e) => { state.wheels.push({ at: performance.now(), deltaY: e.deltaY }); }, { passive: true });
      const fetch = window.fetch.bind(window);
      window.fetch = (input: RequestInfo | URL, init?: RequestInit) => {
        const url = typeof input === 'string' ? input : input instanceof URL ? input.href : input.url;
        if (url.includes('/messages') && url.includes('before=')) state.pages++;
        return fetch(input, init);
      };

      const sample = () => {
        const top = list.getBoundingClientRect().top;
        for (const node of Array.from(list.querySelectorAll<HTMLElement>('.chat-entry[data-entry-id]'))) {
          const box = node.getBoundingClientRect();
          if (box.bottom > top) {
            state.frames.push({ at: performance.now(), id: node.dataset.entryId!, top: box.top - top });
            break;
          }
        }
        requestAnimationFrame(sample);
      };
      requestAnimationFrame(sample);
    });
  }

  interface FlingState {
    writes: number;
    pages: number;
    wheels: { at: number; deltaY: number }[];
    frames: { at: number; id: string; top: number }[];
    releasedAt: number;
  }

  /** markReleased says when the held page was let go, so the report reads only the travel into it. */
  async function markReleased(page: Page): Promise<void> {
    await page.evaluate(() => { (window as unknown as { __fling: FlingState }).__fling.releasedAt = performance.now(); });
  }

  /** What the fling measured. A frame is a slide when the row under the top edge moved with no wheel in it:
   *  the reader asked for nothing. A frame with a wheel in it is not evidence — an insertion landing in the
   *  same frame can absorb the wheel, which is the browser composing the two, not the app. */
  async function flingReport(page: Page): Promise<{ writes: number; pages: number; slidePx: number; measured: number; slid: string[] }> {
    const state = await page.evaluate(() => (window as unknown as { __fling: FlingState }).__fling);
    let slidePx = 0;
    let measured = 0;
    const slid: string[] = [];
    for (let i = 1; i < state.frames.length; i++) {
      const a = state.frames[i - 1];
      const b = state.frames[i];
      if (a.id !== b.id) continue;
      const wheelled = state.wheels.filter(x => x.at > a.at && x.at <= b.at).reduce((s, x) => s - x.deltaY, 0);
      measured++;
      if (wheelled !== 0) continue;
      if (state.releasedAt && a.at < state.releasedAt) continue;   // only the travel into the page counts
      const moved = Math.round(b.top - a.top);
      if (Math.abs(moved) > 2) {
        slidePx += Math.abs(moved);
        slid.push(`${a.id.slice(-4)} ${Math.round(a.top)}→${Math.round(b.top)} with no input`);
      }
    }
    return { writes: state.writes, pages: state.pages, slidePx, measured, slid: slid.slice(0, 6) };
  }

  test('a page landing while the reader flings upward leaves them exactly where they flung', async ({ page }) => {
    test.setTimeout(120000);
    // 120 rather than the file's 200: this test holds the older-page read open while a neighbour on the same
    // lane server measures pixels. Enough rows for the window and the pages below it to differ.
    await openConversation(page, 120);

    // A transcript tall enough to travel. The walk to the fetch edge is not allowed to come to rest: the jank
    // belongs to a reader still travelling while a page is on its way in.
    await wheelToTopEdge(page);
    await parkOnList(page);
    await page.mouse.wheel(0, 600);

    // Older pages are held in a queue and released a page at a time during the fling, so the transcript grows
    // over the reader as fast as they travel into it. Those rows are placeholders until the reader nears them,
    // and each one that finds its real height above the reader moves the transcript under them.
    const queued: (() => void)[] = [];
    let released = 0;
    await page.route(url => url.searchParams.has('before'), async route => {
      await new Promise<void>(resolve => { queued.push(resolve); });
      released++;
      if (released === 1) await markReleased(page);
      await route.continue();
    });

    const start = await viewportAnchor(page);
    expect(start, 'no row under the top edge to start from').not.toBeNull();
    const idsAtStart = await renderedIds(page);
    const startFromEnd = idsAtStart.length - 1 - idsAtStart.indexOf(start!.id);
    const rowsAtStart = idsAtStart.length;

    await armFling(page);
    // No pauses: a fling is one gesture, and the pages must be free to land in the middle of it. The first
    // page is held while the reader travels past the edge and dropped mid-travel, where the anchoring loop
    // wants to return them to the row they left.
    for (let notch = 0; notch < FLING_NOTCHES; notch++) {
      await page.mouse.wheel(0, -FLING_NOTCH);
      if (queued.length && ((notch >= 16 && released === 0) || (released > 0 && notch % 3 === 2))) queued.shift()?.();
    }
    for (let drain = 0; drain < 8; drain++) {
      queued.shift()?.();
      await page.waitForTimeout(40);
    }

    const report = await flingReport(page);
    // The staging, or the claims below pass on an empty list and on a reader who never moved.
    expect(report.pages, 'no older page arrived during the fling, so this staged nothing').toBeGreaterThan(0);
    expect((await renderedIds(page)).length, 'the pages that were released brought no rows').toBeGreaterThan(rowsAtStart);
    expect(report.measured, 'the fling left too few frames in the middle of the content to read').toBeGreaterThanOrEqual(10);
    // The follow tracker and the anchoring loop are the only writers; both answer to a reader who is driving.
    expect(report.writes, `the app wrote scrollTop ${report.writes} times while the reader was flinging`).toBe(0);
    expect(report.slidePx, `the transcript moved ${report.slidePx}px under a reader who asked for nothing: ${report.slid.join(' | ')}`).toBe(0);

    // And the fling went somewhere: the reader ended on a row older than the one they started on.
    const ids = await renderedIds(page);
    const end = await viewportAnchor(page);
    expect(end, 'the list ended with nothing under the top edge').not.toBeNull();
    const endFromEnd = ids.length - 1 - ids.indexOf(end!.id);
    expect(endFromEnd, `the reader flung ${FLING_NOTCHES} notches and ended on the row they started on (${end!.id})`)
      .toBeGreaterThan(startFromEnd);
  });

  /** The control's whole job — the conversation's first message, on screen and readable — answered before a
   * single older page has arrived. */
  test('the first message is landed while the rows under it are still being read', async ({ page }) => {
    test.setTimeout(120000);
    // 80 rather than the file's 200: the claim needs an opening page and a window that differ, and the
    // anchoring test beside it measures a 60 px slide on one shared server.
    await openConversation(page, 80);

    let holdFirst = true;
    let release = () => { };
    const headReads: string[] = [];
    page.on('request', req => { if (req.url().includes('head=1')) headReads.push(req.url()); });
    await page.route(url => url.searchParams.has('before'), async route => {
        if (!holdFirst) { await route.continue(); return; }
        holdFirst = false;
        await new Promise<void>(resolve => { release = resolve; });
        await route.continue();
    });

    const oldestHeld = (await renderedIds(page))[0];
    expect(oldestHeld, 'the chat opened with nothing rendered').toBeTruthy();

    await page.locator('.chat-sticky-first').click();

    /** Where the oldest prompt sits, or null while the list has not drawn one. */
    const measureLanding = () => page.evaluate(() => {
        const list = document.querySelector('.chat-messages') as HTMLElement;
        const row = list.querySelector<HTMLElement>('.sticky-user-message');
        const header = document.querySelector('.chat-sticky-header') as HTMLElement;
        if (!row || !header) return null;
        return {
            top: row.getBoundingClientRect().top - list.getBoundingClientRect().top,
            line: header.getBoundingClientRect().bottom - list.getBoundingClientRect().top,
        };
    });

    // Something older than the window arrived and came to rest where it can be read, with the fill still
    // held. Polling the position rather than the rows waits for the landing instead of racing it.
    await expect
        .poll(async () => {
            const landed = await measureLanding();
            // At the line, or at the content top when nothing exists above it to scroll past.
            return !!landed && landed.top >= -1 && landed.top <= landed.line + 4;
        }, { timeout: 15000, message: 'the first message never landed readable' })
        .toBe(true);
    const landedIds = await renderedIds(page);
    expect(landedIds[0], 'what landed was not older than the window').not.toBe(oldestHeld);

    // The reader is told the transcript is not whole, rather than handed rows that look like neighbours.
    await expect(page.locator('.chat-messages .history-notice')).toBeVisible();

    release();

    await expect(page.locator('.chat-messages .history-notice'), 'the gap outlived the fill')
        .toHaveCount(0, { timeout: 15000 });
    const afterIds = await renderedIds(page);
    expect(headReads.length, 'the control reached the start some other way').toBeGreaterThan(0);
    expect(new Set(afterIds).size, 'the opening page and the fill drew one row twice').toBe(afterIds.length);
    expect(afterIds.length, 'the fill never came').toBeGreaterThan(landedIds.length);
    expect(afterIds[0], 'the fill took the reader off the first message').toBe(landedIds[0]);
  });

});
