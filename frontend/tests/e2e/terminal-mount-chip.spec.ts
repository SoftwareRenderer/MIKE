import { test, expect, type Page } from '@playwright/test';
import { rmSync } from 'node:fs';
import {
    isolatedProject, clearTasksAfterEach, clearBoardExcept, gotoProject, ownProjectId, csrfFetch, enText,
} from './helpers';

// How many of a project's writable mount points the terminal header prints is decided by measured width,
// so it is measured in a real browser: jsdom hands every element a width of 0. What this file does not
// re-stage — which rows count as writable, and what a missing mode means — lives in the cheaper lane at
// `src/lib/utils/__tests__/terminal-mounts.unit.ts`, and what a saved row then means to a container is
// `docs/sandbox-runtime.md` and the Go tests beside `backend/sandbox/sandbox.go`. Nothing here starts a
// task: a project-level terminal is the only container this file can reach, and it asserts nothing about
// whether that container starts.

// A path this file's own, named for the worker that made it, and removed in its own afterAll: a container
// created by a host that has gVisor mkdirs each host path it is handed.
const HOST_DIR = `/tmp/kanban-test-terminal-mounts-${process.env.TEST_PARALLEL_INDEX}`;
// Long enough that no phone header can hold all four, so the narrow half of the test really counts.
const CONTAINER_PATHS = [
    '/srv/the-first-writable-mount-point',
    '/var/lib/the-second-writable-mount-point',
    '/opt/the-third-writable-mount-point',
    '/home/sandbox/the-fourth-writable-mount-point',
];
const MOUNTS = CONTAINER_PATHS.map((container_path, i) => ({
    host_path: `${HOST_DIR}/m${i}`,
    container_path,
    mode: 'rw',
}));

isolatedProject();
// The two tasks `isolatedProject()` seeds each auto-start a turn, and a live task of this project is the
// only thing that can refuse the sandbox write below. Releasing them is also what releases their containers.
clearTasksAfterEach();

/**
 * Points this file's own project at the four writable mounts, emptied first for the reason above.
 *
 * The board is reloaded afterwards because the chip reads the project the store holds, and the store was
 * filled before this file wrote the row.
 */
async function prepareMountProject(page: Page): Promise<void> {
    await gotoProject(page);
    const projectId = ownProjectId();
    await clearBoardExcept(page, projectId, []);
    const written = await csrfFetch(page, `/api/projects/${projectId}`, {
        method: 'PUT',
        body: { sandbox_enabled: true, sandbox_mounts: MOUNTS },
    });
    if (!written.ok) {
        throw new Error(
            `mount rows refused on the project this file owns (${written.status} ${JSON.stringify(written.data)}); ` +
            'nothing but this file starts a task here, so a refusal is the behaviour under test, not the lane',
        );
    }
    await page.reload();
    await expect(page.locator('.terminal-btn')).toBeVisible({ timeout: 10000 });
}

/** Returns this file's own project the way it found it: unsandboxed, no mount rows, no tasks. */
async function leaveProjectAsFound(page: Page): Promise<void> {
    const projectId = ownProjectId();
    await clearBoardExcept(page, projectId, []);
    const left = await csrfFetch(page, `/api/projects/${projectId}`, {
        method: 'PUT',
        body: { sandbox_enabled: false, sandbox_mounts: [] },
    });
    if (!left.ok) {
        throw new Error(
            `could not return this file's project to unsandboxed (${left.status} ${JSON.stringify(left.data)}); ` +
            'disabling sandboxing needs the lane to start the server with DANGER_ZONE=1',
        );
    }
}

/**
 * chipProblems answers what the header's mount chip prints, and what is wrong with it.
 *
 * `wide` says the viewport has room for every path, which is the half of the rule no other lane can
 * measure. The other half is that a path is drawn whole or counted: a clipped one is neither.
 */
async function chipProblems(page: Page, wide: boolean): Promise<string> {
    // The count line is the catalog's sentence, so this names its key and lets the app render it.
    const countShape = enText('terminal.hiddenMounts');
    return page.evaluate(({ paths, wide, countShape }) => {
        const chip = document.querySelector('.terminal-header .mount-badge');
        if (!chip) return 'no .mount-badge in the terminal header';
        const total = paths.length;
        const shown = Array.from(chip.querySelectorAll('.mount-path'));
        const more = chip.querySelector('.mount-more');
        const problems: string[] = [];

        if (shown.length > total) problems.push(`${shown.length} paths for ${total} mounts`);
        if (wide && shown.length !== total) problems.push(`a wide header printed ${shown.length} of ${total}`);
        if (!wide && shown.length === total) {
            problems.push(`a ${window.innerWidth}px header printed all ${total}, so the count is never exercised`);
        }

        const hidden = total - shown.length;
        const count = more?.textContent?.trim() ?? '';
        if (hidden > 0 && !more) problems.push(`${hidden} mounts printed no count`);
        if (hidden === 0 && more) problems.push('a count line with nothing hidden');
        if (more && count !== countShape.replace('{count}', String(hidden))) {
            problems.push(`count line "${count}" for ${hidden} hidden`);
        }

        // Whole or counted: the chip never draws half a path.
        for (const el of shown) {
            if (el.scrollWidth > el.clientWidth + 1) problems.push(`path clipped: ${el.textContent}`);
        }

        // The tooltip is the only other copy of a counted path, so it must hold all of them.
        const title = chip.getAttribute('title') ?? '';
        for (const p of paths) if (!title.includes(p)) problems.push(`tooltip omits ${p}`);

        // And the chip never buys its room by pushing the header's own controls away.
        const header = document.querySelector('.terminal-header');
        if (header && header.scrollWidth > header.clientWidth + 1) {
            problems.push(`header overflows its panel: ${header.scrollWidth} > ${header.clientWidth}`);
        }
        const close = document.querySelector('.terminal-panel .close-btn');
        if (close && close.getBoundingClientRect().right > window.innerWidth + 0.5) {
            problems.push('the close button is off screen');
        }
        return problems.join('; ');
    }, { paths: CONTAINER_PATHS, wide, countShape });
}

test.describe('Terminal header mount chip', () => {
    test.beforeEach(async ({ page }) => prepareMountProject(page));
    test.afterEach(async ({ page }) => leaveProjectAsFound(page));
    test.afterAll(() => rmSync(HOST_DIR, { recursive: true, force: true }));

    test('prints every writable mount it has room for and counts only the rest', async ({ page }) => {
        await page.setViewportSize({ width: 1440, height: 900 });
        await page.click('.terminal-btn');
        await expect(page.locator('.terminal-panel')).toBeVisible();
        await expect.poll(() => chipProblems(page, true), {
            message: 'a desktop header has room for all four paths',
        }).toBe('');

        // The same open terminal with a phone's width: what no longer fits becomes a count, and the count
        // says how many, so nothing is silently missing from the chip.
        await page.setViewportSize({ width: 360, height: 740 });
        await expect.poll(() => chipProblems(page, false), {
            message: 'a phone header counts what it cannot print',
        }).toBe('');
    });
});
