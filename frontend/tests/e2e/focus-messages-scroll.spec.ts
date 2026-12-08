import { test, expect, type Page } from '@playwright/test';
import {
  isolatedProject, clearTasksAfterEach, ownProjectId, csrfFetch, seedChatRows, navigateToTask,
  waitForChatForm, apiPutConfig, waitForConfig, apiGetJson, waitForTaskState, notInFlight,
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
/** `MESSAGE_JUMP_LIMIT` (`frontend/src/lib/api/tasks.ts`): the widest window the messages route answers. */
const WIDEST_PAGE = 25;
/** The probe that chains bash calls with no message between them, then runs one for 20s. */
const FOLDED_RUN_PROMPT = 'folded-run-probe';
/** The same chain, with more answers than the walk to the prompt could ever reach in its bound. */
const FOLDED_RUN_LONG_PROMPT = 'folded-run-long-probe';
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

/**
 * rowsToRead answers with the text of every row the reader could read: laid out, not one hidden behind a line. A
 * hidden row stays in the DOM with no box, so `querySelectorAll` alone cannot tell a transcript from a blank panel.
 */
function rowsToRead(page: Page): Promise<string[]> {
    return page.evaluate(() => {
        const el = document.querySelector('.chat-messages') as HTMLElement;
        return Array.from(el.querySelectorAll<HTMLElement>('.chat-entry[data-entry-id]'))
            .filter(n => n.getBoundingClientRect().height > 0)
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

/**
 * What the band costs the transcript, and what its one row costs. `says` marks a row with something to report,
 * and `controls` counts the buttons the row wears itself — a row with nothing to say holds nothing to click.
 */
function bandMeasure(page: Page) {
    return page.evaluate(() => {
        const scroller = document.querySelector('.chat-messages') as HTMLElement;
        const rows = Array.from(document.querySelectorAll<HTMLElement>('.awaiting-llm')).map(el => {
            // The ring is not measured: it rotates, so its bounding box is not its layout box.
            const text = el.querySelector<HTMLElement>('.wait-label, .turn-working-part');
            const status = Array.from(el.querySelectorAll<HTMLElement>(':scope > .wait-label, :scope > .busy-reveal'));
            return {
                height: Math.round(el.getBoundingClientRect().height),
                // Where the row says its text starts, and where the words it draws land. A control that shifts
                // its own text shows up here as the two disagreeing.
                pad: Math.round(parseFloat(getComputedStyle(el).paddingLeft)),
                text: text ? Math.round(text.getBoundingClientRect().left - el.getBoundingClientRect().left) : null,
                says: status.some(p => (p.textContent || '').trim() !== ''),
                controls: el.querySelectorAll(':scope > button').length,
            };
        });
        return {
            viewport: scroller.clientHeight,
            height: scroller.scrollHeight,
            top: scroller.scrollTop,
            rows,
            rowH: Math.round(parseFloat(getComputedStyle(scroller).getPropertyValue('--chat-status-row-h'))),
            inset: Math.round(parseFloat(getComputedStyle(scroller).getPropertyValue('--chat-float-inset'))),
        };
    });
}

/**
 * What the band paints. The band and its row paint nothing at all; the run's chip is the one surface in the
 * row, because a control read and clicked over someone's conversation cannot be bare text. A selector with
 * nothing laid out under it reports null.
 */
function bandPaint(page: Page) {
    return page.evaluate(() => {
        const paint = (sel: string): string | null => {
            const el = document.querySelector<HTMLElement>(sel);
            if (!el || el.getBoundingClientRect().height === 0) return null;
            const cs = getComputedStyle(el);
            return `${cs.backgroundColor}/${cs.boxShadow}`;
        };
        return {
            band: paint('.status-band'),
            row: paint('.awaiting-llm'),
            chip: paint('.awaiting-llm .busy-reveal'),
        };
    });
}

/**
 * Where each float sits, and what it would cover. A float over the band's row is only ever over the blank end
 * of it: nothing the reader can click may lie under a float, and no float may sit outside the band while the
 * band is up — that gap under the button is what the band's pad is for.
 */
function floatPlacement(page: Page) {
    return page.evaluate(() => {
        const rects = (sel: string) => Array.from(document.querySelectorAll<HTMLElement>(sel)).map(el => {
            const r = el.getBoundingClientRect();
            return { left: r.left, top: r.top, right: r.right, bottom: r.bottom };
        });
        const overlap = (a: Record<string, number>, b: Record<string, number>) =>
            a.left < b.right && b.left < a.right && a.top < b.bottom && b.top < a.bottom;
        const controls = rects('.awaiting-llm .busy-reveal, .awaiting-llm .prioritize');
        // The box, the paint and the motion a float wears, plus how far it sits from the transcript's right
        // edge — so the same control can be compared where it sits at rest.
        const host = document.querySelector('.chat-messages-wrapper')!.getBoundingClientRect();
        const look = (sel: string) => Array.from(document.querySelectorAll<HTMLElement>(sel))
            .filter(el => el.getBoundingClientRect().height > 0)
            .map(el => {
                const cs = getComputedStyle(el);
                const r = el.getBoundingClientRect();
                return `${Math.round(r.height)} ${cs.paddingTop} ${cs.paddingRight}`
                    + ` ${cs.paddingBottom} ${cs.paddingLeft} ${cs.borderTopWidth} ${cs.borderTopLeftRadius}`
                    + ` ${cs.boxShadow} ${cs.animationName} ${cs.animationDuration} ${cs.transitionProperty}`
                    + ` edge:${Math.round(host.right - r.right)}px`
                    + ` bottom:${Math.round(host.bottom - r.bottom)}px`;
            });
        const band = rects('.status-band');
        const floats = rects('.chat-jump-latest, .chat-pending');
        return {
            floats: floats.length,
            overControl: floats.reduce((n, f) => n + controls.filter(c => overlap(f, c)).length, 0),
            inBand: floats.filter(f => band.some(b => overlap(f, b))).length,
            latest: look('.chat-jump-latest'),
            detail: { floats, controls, band },
        };
    });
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

        // The turn is this spec's to leave finished: a turn still running when the file ends is a turn the lane
        // server owes the next spec, and that queue is what makes a neighbouring spec's staging red
        // (`docs/testing.md → Tests that fail only under load`). The probe answers its last call in 20s.
        await waitForTaskState(page, projectId, taskId, notInFlight, 120_000);
    });

    // One turn is routinely longer than the newest window, so the prompt that opened it sits above every row the
    // read brought and the counted line is the whole transcript. The screen walks for that prompt, bounded at
    // `CONTEXT_PAGES_FOR_LINE` pages of the widest page. Only the executor writes a turn this long, so this is the
    // command that fails when the walk can no longer reach a long turn's message; which rows the fold hides is
    // `chat-focus-messages.unit.svelte.ts`.
    test('a turn longer than the walk still brings its message down', async ({ page }) => {
        test.setTimeout(300_000);
        await apiPutConfig(page, { focus_on_messages: true });
        await waitForConfig(page, (c) => c.focus_on_messages === true);

        const label = `folded-long-${Date.now()}`;
        const projectId = ownProjectId();
        const created = await csrfFetch(page, `/api/projects/${projectId}/tasks`, {
            method: 'POST',
            body: { title: label, prompt: `${label} fixture`, status: 'in_progress' },
        });
        expect(created.ok, `create task: ${JSON.stringify(created.data)}`).toBe(true);
        const taskId: string = created.data.id;
        const sent = await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/send`, {
            method: 'POST', body: { content: `${label} ${FOLDED_RUN_LONG_PROMPT}` },
        });
        expect(sent.ok, `send: ${JSON.stringify(sent.data)}`).toBe(true);

        await expect.poll(async () => {
            const rows = await serverRows(page, projectId, taskId);
            return (rows ?? []).some(r => r.role === 'tool_call' && !r.tool_result
                && (r.tool_calls || '').includes(RUNNING_MARKER));
        }, { timeout: 240_000, message: 'the long probe never reached its long-running call' }).toBe(true);

        // The older pages the open reads, so the width the walk asks for is measured rather than assumed.
        const pages: string[] = [];
        page.on('request', r => {
            const url = new URL(r.url());
            if (url.pathname.endsWith('/messages') && url.searchParams.has('before')) pages.push(url.search);
        });

        await navigateToTask(page, taskId, projectId);
        await waitForChatForm(page);

        // The message that opened the turn is on screen while the turn runs, the fold still hides the run behind
        // one count, and the transcript is tall enough to travel through.
        await expect.poll(async () => (await rowsToRead(page)).join(' '), {
            timeout: 30_000,
            message: `no readable row carried the prompt that opened the turn: ${JSON.stringify(await rowsToRead(page))}`,
        }).toContain(label);
        const opened = await scrollerState(page);
        expect(opened.hidden, 'the fold hid no row, so this stages nothing').toBeGreaterThan(0);
        expect(
            opened.height - opened.viewport,
            `the fold left a ${opened.height}px transcript in a ${opened.viewport}px scroller with nothing to scroll`,
        ).toBeGreaterThan(0);

        // It came down by the walk, and the walk asked for the widest page: a narrower page spends the bound
        // before a turn this long reaches its prompt.
        const walked = pages.filter(q => q.includes('from='));
        expect(walked.length, 'the screen never walked to the prompt the window opened past').toBeGreaterThan(0);
        expect(
            walked.filter(q => !q.includes(`limit=${WIDEST_PAGE}`)),
            'the walk to the line\'s prompt asked for pages narrower than the widest window',
        ).toEqual([]);

        await waitForTaskState(page, projectId, taskId, notInFlight, 240_000);
    });
});

// The band under the conversation carries the turn's two states — why it is held, and that it still works. A row
// that mounted and unmounted took height from the transcript above it, which re-pinned a followed reader. The
// rows belong to the transcript's mount and only their contents come and go; only a browser settles that.
test.describe('the band under a folded turn', () => {
    test.afterEach(async ({ page }) => {
        await apiPutConfig(page, { focus_on_messages: false });
        await waitForConfig(page, (c) => c.focus_on_messages !== true);
    });

    test('its states never resize the transcript', async ({ page }) => {
        test.setTimeout(180_000);
        await apiPutConfig(page, { focus_on_messages: true });
        await waitForConfig(page, (c) => c.focus_on_messages === true);

        const label = `folded-band-${Date.now()}`;
        const projectId = ownProjectId();
        const created = await csrfFetch(page, `/api/projects/${projectId}/tasks`, {
            method: 'POST',
            body: { title: label, prompt: `${label} fixture`, status: 'in_progress' },
        });
        expect(created.ok, `create task: ${JSON.stringify(created.data)}`).toBe(true);
        const taskId: string = created.data.id;
        // Rows behind the turn, so the reader has somewhere to go when the floats are measured from up there.
        await seedChatRows(page, projectId, taskId, SEED_ROWS, `${label}-q`);
        const sent = await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/send`, {
            method: 'POST', body: { content: `${label} ${FOLDED_RUN_PROMPT}` },
        });
        expect(sent.ok, `send: ${JSON.stringify(sent.data)}`).toBe(true);

        await navigateToTask(page, taskId, projectId);
        await waitForChatForm(page);
        await expect(page.locator('.chat-messages .chat-entry').first()).toBeVisible({ timeout: 15000 });

        // The band has a run to report before anything is measured, so this measures the turn's shape and not
        // the moment before it. Either half of the row may be up — the wait for the model or the run's own work
        // (`docs/api-contract.md → A folded turn is one line`) — so the claim below covers whichever words the
        // row draws, and these samples count towards it.
        const edges = new Set<number>();
        const record = (sample: Awaited<ReturnType<typeof bandMeasure>>) => {
            for (const row of sample.rows) if (row.text !== null) edges.add(row.text);
        };

        await expect.poll(async () => {
            const sample = await bandMeasure(page);
            record(sample);
            return sample.rows.filter(r => r.says).length;
        }, {
            timeout: 90_000, message: 'the band never reported the folded run',
        }).toBeGreaterThan(0);

        // ── The long call runs: the transcript is static, so any move is the band's doing ────────
        await expect.poll(async () => {
            const rows = await serverRows(page, projectId, taskId);
            return (rows ?? []).some(r => r.role === 'tool_call' && !r.tool_result
                && (r.tool_calls || '').includes(RUNNING_MARKER));
        }, { timeout: 120_000, message: 'the probe never reached its long-running call' }).toBe(true);

        // The band's own states may come and go through this window; none of them may reach the transcript.
        const opened = await bandMeasure(page);
        expect(opened.rows, 'the band laid out no row for the folded turn').toHaveLength(1);
        expect(opened.rowH, 'the band holds a row of no height').toBeGreaterThan(0);
        let measured = 0;
        for (let sample = 0; sample < 20; sample++) {
            const now = await bandMeasure(page);
            record(now);
            expect(now.rows, `the band lost its row at sample ${sample}`).toHaveLength(1);
            now.rows.forEach((row, i) => {
                expect(row.height, `the band's row changed height at sample ${sample}`)
                    .toBe(now.rowH + now.inset);
                expect(row.pad, `the band does not start its row at its own edge: ${JSON.stringify(row)}`).toBe(16);
                if (!row.says) {
                    expect(row.controls, `the band left something to click with nothing to say`).toBe(0);
                }
                if (row.text !== null) measured++;
            });
            expect(now.viewport, `the transcript's viewport changed height at sample ${sample}`).toBe(opened.viewport);
            expect(now.height, `the transcript grew under the band at sample ${sample}`).toBe(opened.height);
            expect(now.top, `the reader was written a new position at sample ${sample}`).toBe(opened.top);
            await page.waitForTimeout(200);
        }
        // One block of status, whichever half of the row is speaking: the words sit one ring-and-gap past the
        // row's edge — 16px padding + the 12px ring + the 8px gap. `provider-task-concurrency.spec.ts` pins the
        // same edge for the wait sentence, which stays on screen there for seconds.
        expect(measured, 'the band never drew its words during the call, so nothing was measured').toBeGreaterThan(0);
        expect([...edges], 'the band does not put its words one ring-and-gap past the row edge').toEqual([36]);

        // The reader goes up, which is when the floats are up too. They belong to the band's row, not over it:
        // the wait line's controls and the run's chip both stay clickable.
        await wheelUp(page);
        const floats = await floatPlacement(page);
        expect(floats.floats, 'no float came up, so nothing was measured').toBeGreaterThan(0);
        expect(floats.overControl,
            `a float covers something the reader can click in the band: ${JSON.stringify(floats.detail)}`).toBe(0);
        expect(floats.inBand,
            `a float hangs below the band instead of joining its row: ${JSON.stringify(floats.detail)}`)
            .toBe(floats.floats);
        expect(floats.latest.length, 'the Latest pill never came up to be measured').toBe(1);

        // The band is no panel: the turn's status is words over the conversation, and the chip is the only
        // thing in the row with a surface. It is polled because the chip is up for part of the call only.
        const bare = 'rgba(0, 0, 0, 0)/none';
        await expect.poll(async () => {
            const p = await bandPaint(page);
            if (p.band !== bare || p.row !== bare) return `the band paints ${JSON.stringify(p)}`;
            if (p.chip === null) return 'the chip is not up yet';
            return p.chip === bare ? 'the chip is bare text' : 'ok';
        }, { timeout: 60_000, message: 'the band paints a panel, or its chip paints nothing' }).toBe('ok');

        // Released the same way as the fold test's turn above, and at rest the band is gone: the room it held
        // while the turn ran is the reader's again.
        await waitForTaskState(page, projectId, taskId, notInFlight, 120_000);
        await expect.poll(async () => (await bandMeasure(page)).rows.length, {
            timeout: 10_000, message: 'the band kept its room after the turn ended',
        }).toBe(0);

        // At rest the same pill owns the corner instead of the row. One control in two places is one box, so the
        // band never resizes it.
        await wheelUp(page);
        const atRest = await floatPlacement(page);
        expect(atRest.latest.length, 'the Latest pill never came up at rest to compare against').toBe(1);
        expect(atRest.latest, `the Latest pill is not the control it is at the corner — band: ${JSON.stringify(floats.latest)}, corner: ${JSON.stringify(atRest.latest)}`)
            .toEqual(floats.latest);
    });
});
