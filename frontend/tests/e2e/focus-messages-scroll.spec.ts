import { test, expect, type Page } from '@playwright/test';
import {
  isolatedProject, clearTasksAfterEach, ownProjectId, csrfFetch, seedChatRows, navigateToTask,
  waitForChatForm, apiPutConfig, waitForConfig, apiGetJson,
} from './helpers';

// "Focus on messages" decides what the reader sees of a turn; it must not decide what they can reach. The
// top edge of a scrolled transcript is the only thing that asks for the older pages, so a fold that hides
// enough rows leaves a reader with nothing on screen and no way to ask. Only a browser settles it: the
// hiding, the scroller's height and the wheel are layout, and the tool-heavy turn that hides the rows is the
// executor's, not a fixture's.
//
// Which rows the fold hides is `chat-focus-messages.unit.svelte.ts`; the decision to ask when there is nothing
// to scroll is `chat-entries-folded-fill.unit.svelte.ts`; the pages themselves are `chat-window-scroll.spec.ts`.
//
// This file writes /api/config, so it runs on the isolated lane, and it runs a turn, so it owns its project.
isolatedProject();
clearTasksAfterEach();
test.describe.configure({ mode: 'serial' });

/** The rows a task holds behind the window, so the older pages the reader must reach are real ones. */
const SEED_ROWS = 40;
/** `SCROLL_BOTTOM_THRESHOLD`: how far above the bottom still counts as at it. */
const BOTTOM_BAND = 32;
/** The probe that chains bash calls with no message between them, then runs one for 20s. */
const FOLDED_RUN_PROMPT = 'folded-run-probe';
/** The marker the last, still-running call's command carries. */
const RUNNING_MARKER = 'FOLDED-RUN-PROBE-LAST';

/** The rows the server holds for this task, as the messages route answers them. */
async function serverRows(page: Page, projectId: string, taskId: string) {
    return await apiGetJson<Array<{ role: string; tool_calls?: string; tool_result?: string }>>(
        page, `/api/projects/${projectId}/tasks/${taskId}/messages?limit=25`);
}

/** Where the reader sits, and how much transcript there is to sit in. */
function scrollerState(page: Page) {
    return page.evaluate(() => {
        const el = document.querySelector('.chat-messages') as HTMLElement;
        return {
            fromBottom: Math.round(el.scrollHeight - el.scrollTop - el.clientHeight),
            viewport: el.clientHeight,
            height: el.scrollHeight,
            hidden: document.querySelectorAll('.chat-messages .chat-entry.behind-line').length,
        };
    });
}

/** The text of every row inside the scroll viewport right now. */
function rowsOnScreen(page: Page): Promise<string[]> {
    return page.evaluate(() => {
        const el = document.querySelector('.chat-messages') as HTMLElement;
        const box = el.getBoundingClientRect();
        return Array.from(el.querySelectorAll<HTMLElement>('.chat-entry[data-entry-id]'))
            .filter(n => {
                const r = n.getBoundingClientRect();
                return r.bottom > box.top && r.top < box.bottom;
            })
            .map(n => (n.textContent || '').replace(/\s+/g, ' ').trim());
    });
}

/** Park the pointer on the transcript and travel up, the way a reader does it. */
async function wheelUp(page: Page): Promise<void> {
    const box = await page.locator('.chat-messages').boundingBox();
    expect(box, 'the chat has no transcript to scroll').not.toBeNull();
    await page.mouse.move(box!.x + box!.width / 2, box!.y + box!.height / 2);
    for (let notch = 0; notch < 6; notch++) {
        await page.mouse.wheel(0, -400);
        await page.waitForTimeout(60);
    }
}

test.describe('a chat opened onto a tool call that is still running', () => {
    test.afterEach(async ({ page }) => {
        // Each test states the answer it needs; this only cleans up after one that failed halfway.
        await apiPutConfig(page, { focus_on_messages: false });
        await waitForConfig(page, (c) => c.focus_on_messages !== true);
    });

    test('the fold leaves the reader a transcript they can travel up through', async ({ page }) => {
        test.setTimeout(180_000);
        await apiPutConfig(page, { focus_on_messages: true });
        await waitForConfig(page, (c) => c.focus_on_messages === true);

        const label = `folded-scroll-${Date.now()}`;
        const projectId = ownProjectId();
        const created = await csrfFetch(page, `/api/projects/${projectId}/tasks`, {
            method: 'POST',
            body: { title: label, prompt: `${label} fixture`, status: 'in_progress' },
        });
        expect(created.ok, `create task: ${JSON.stringify(created.data)}`).toBe(true);
        const taskId: string = created.data.id;
        const seedLabel = `${label}-q`;
        await seedChatRows(page, projectId, taskId, SEED_ROWS, seedLabel);

        // The turn is sent, not started with the task: the rows behind it are the ones the reader is owed.
        const sent = await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/send`, {
            method: 'POST', body: { content: `${label} ${FOLDED_RUN_PROMPT}` },
        });
        expect(sent.ok, `send: ${JSON.stringify(sent.data)}`).toBe(true);

        // Wait for the call that runs 20s, so the reader opens the chat onto a turn whose newest row has no
        // answer. The calls before it wrote no message, which is what the fold hides.
        await expect.poll(async () => {
            const rows = await serverRows(page, projectId, taskId);
            return (rows ?? []).some(r => r.role === 'tool_call' && !r.tool_result
                && (r.tool_calls || '').includes(RUNNING_MARKER));
        }, { timeout: 120_000, message: 'the probe never reached its long-running call' }).toBe(true);

        await navigateToTask(page, taskId, projectId);
        await waitForChatForm(page);
        await expect(page.locator('.chat-messages .chat-entry').first()).toBeVisible({ timeout: 15000 });
        await page.waitForTimeout(1500);

        const opened = await scrollerState(page);
        // The fold really did hide the turn: whole runs of rows sit behind one counted line.
        expect(opened.hidden, 'the fold hid no row, so this stages nothing').toBeGreaterThan(0);
        // The transcript is still something to travel through: the rows the window left out came onto the
        // screen on their own, because a transcript with no message on it has no top edge to ask from.
        expect(
            opened.height - opened.viewport,
            `the fold left a ${opened.height}px transcript in a ${opened.viewport}px scroller with nothing to scroll`,
        ).toBeGreaterThan(0);

        await wheelUp(page);
        const up = await scrollerState(page);
        expect(up.fromBottom, `the reader never left the bottom of a ${up.height}px transcript`).toBeGreaterThan(BOTTOM_BAND);

        // A previous message — one the window had left out — is what they ended up reading.
        await expect.poll(async () => (await rowsOnScreen(page)).some(text => text.includes(seedLabel)), {
            timeout: 10_000,
            message: `no message the window left out reached the screen: ${JSON.stringify(await rowsOnScreen(page))}`,
        }).toBe(true);

        // And they stay there while the tool call keeps running.
        await page.waitForTimeout(3000);
        const stayed = await scrollerState(page);
        expect(
            stayed.fromBottom,
            `the reader was pulled back to ${stayed.fromBottom}px above the bottom while the tool call ran`,
        ).toBeGreaterThan(BOTTOM_BAND);
    });
});
