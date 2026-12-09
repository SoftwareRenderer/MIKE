import { describe, it, expect, vi } from 'vitest';
import {
    reduceHover,
    HOVER_IDLE,
    sameToken,
    hoverDocsHTML,
    isJumpModifier,
    resolveHoverTimings,
    armWaitSentence,
    failureSentence,
    remember,
    statusSentence,
    DEFAULT_HOVER_TIME,
    DEFAULT_HOVER_GRACE,
    DEFAULT_HOVER_WAITING,
    HoverCard,
    type HoverEffect,
    type HoverInput,
    type HoverMachineState,
    type HoverZone,
    type ReportedWait,
} from '../lsp-hover-actions';
import type { DefinitionTarget } from '../lsp-definition';
import type { LSPPlugin } from '@codemirror/lsp-client';
import { t } from '$lib/i18n';

/**
 * These transitions are why the hover card is not a plain `hoverTooltip`: CodeMirror's hover plugin
 * dismisses the moment the pointer leaves the hovered character, which is the motion a press on the
 * card's "Go to Definition" button needs. `reduceHover` is the decision the plugin runs, so the
 * click-stability contract is testable without a browser.
 */

const TOKEN_A = { from: 10, to: 14 };
const TOKEN_B = { from: 20, to: 26 };

/** run applies a sequence of inputs and returns the final state and every effect the decision emitted. */
function run(inputs: HoverInput[], start: HoverMachineState = HOVER_IDLE) {
    let state = start;
    const effects: HoverEffect[] = [];
    for (const input of inputs) {
        const decision = reduceHover(state, input);
        state = decision.state;
        effects.push(...decision.effects);
    }
    return { state, effects };
}

const openOnA = (): HoverMachineState =>
    run([{ type: 'pointermove', zone: 'token', token: TOKEN_A }, { type: 'hover-elapsed' }]).state;

describe('reduceHover — opening', () => {
    it('arms a timer when the pointer settles on an identifier', () => {
        const { state, effects } = run([{ type: 'pointermove', zone: 'token', token: TOKEN_A }]);
        expect(state.phase).toBe('arming');
        expect(state.token).toEqual(TOKEN_A);
        expect(effects).toContain('arm');
    });

    it('opens the card when the hover delay elapses', () => {
        const { state, effects } = run([{ type: 'pointermove', zone: 'token', token: TOKEN_A }, { type: 'hover-elapsed' }]);
        expect(state.phase).toBe('open');
        expect(effects).toContain('open');
    });

    it('ignores a timer that fired while idle', () => {
        const { state, effects } = run([{ type: 'hover-elapsed' }]);
        expect(state).toBe(HOVER_IDLE);
        expect(effects).toEqual([]);
    });

    it('does not arm when the pointer is not on an identifier', () => {
        expect(run([{ type: 'pointermove', zone: 'outside', token: null }]).state).toBe(HOVER_IDLE);
    });
});

describe('reduceHover — dismissing', () => {
    it('cancels the hover when the pointer leaves before the card opens', () => {
        const { state, effects } = run([
            { type: 'pointermove', zone: 'token', token: TOKEN_A },
            { type: 'pointermove', zone: 'outside', token: null },
            { type: 'hover-elapsed' },
        ]);
        expect(state).toBe(HOVER_IDLE);
        expect(effects).toContain('cancel-arm');
        expect(effects).not.toContain('open');
    });

    it('stays open while the pointer is inside the card', () => {
        const { state, effects } = run(
            [{ type: 'pointermove', zone: 'tooltip', token: null }],
            openOnA(),
        );
        expect(state.phase).toBe('open');
        expect(effects).toEqual([]);
    });

    it('gives the pointer a grace period after it leaves both', () => {
        const { state, effects } = run(
            [{ type: 'pointermove', zone: 'outside', token: null }],
            openOnA(),
        );
        expect(state.phase).toBe('open');
        expect(state.gracePending).toBe(true);
        expect(effects).toEqual(['grace']);
    });

    it('closes only once the grace period has elapsed', () => {
        const { state, effects } = run(
            [{ type: 'pointermove', zone: 'outside', token: null }, { type: 'grace-elapsed' }],
            openOnA(),
        );
        expect(state).toBe(HOVER_IDLE);
        expect(effects).toEqual(['grace', 'close']);
    });

    it('cancels the close when the pointer comes back to the card in time', () => {
        const { state } = run(
            [
                { type: 'pointermove', zone: 'outside', token: null },
                { type: 'pointermove', zone: 'tooltip', token: null },
                { type: 'grace-elapsed' },
            ],
            openOnA(),
        );
        expect(state.phase).toBe('open');
    });

    it('re-dwells when the pointer comes back to the identifier instead', () => {
        // The grace covers the trip to the card, not the trip back to the identifier: on the symbol
        // again the pointer has to rest for the whole dwell before the card opens.
        const { state, effects } = run(
            [
                { type: 'pointermove', zone: 'outside', token: null },
                { type: 'pointermove', zone: 'token', token: TOKEN_A },
            ],
            openOnA(),
        );
        expect(effects).toContain('close');
        expect(effects).toContain('cancel-grace');
        expect(effects.filter(e => e === 'arm')).toHaveLength(1);
        expect(state).toEqual({ phase: 'arming', token: TOKEN_A, gracePending: false });
    });

    it('does not stack grace timers', () => {
        const { effects } = run(
            [
                { type: 'pointermove', zone: 'outside', token: null },
                { type: 'pointermove', zone: 'outside', token: null },
            ],
            openOnA(),
        );
        expect(effects.filter(e => e === 'grace')).toHaveLength(1);
    });

    it('closes on a document change', () => {
        const { state, effects } = run([{ type: 'doc-change' }], openOnA());
        expect(state).toBe(HOVER_IDLE);
        expect(effects).toContain('close');
    });

    it('closes when the card has nothing to show', () => {
        const { state, effects } = run([{ type: 'dismiss' }], openOnA());
        expect(state).toBe(HOVER_IDLE);
        expect(effects).toContain('close');
    });
});

describe('reduceHover — moving between identifiers', () => {
    it('closes the card at once when the pointer reaches another identifier', () => {
        const { state, effects } = run(
            [{ type: 'pointermove', zone: 'other-token', token: TOKEN_B }],
            openOnA(),
        );
        expect(state.phase).toBe('arming');
        expect(state.token).toEqual(TOKEN_B);
        expect(effects).toContain('close');
        expect(effects).toContain('arm');
        expect(effects).not.toContain('open');
    });

    it('shows the next identifier only after a dwell of its own', () => {
        const { effects } = run(
            [{ type: 'pointermove', zone: 'other-token', token: TOKEN_B }, { type: 'hover-elapsed' }],
            openOnA(),
        );
        expect(effects.filter(e => e === 'open')).toHaveLength(1);
        expect(effects.filter(e => e === 'close')).toHaveLength(1);
    });

    it('re-arms for every identifier crossed and opens once, at the last', () => {
        const TOKEN_C = { from: 30, to: 34 };
        const { state, effects } = run(
            [
                { type: 'pointermove', zone: 'other-token', token: TOKEN_B },
                { type: 'pointermove', zone: 'other-token', token: TOKEN_C },
                { type: 'hover-elapsed' },
            ],
            openOnA(),
        );
        // A slow sweep across a dense line shows nothing until the pointer stops: one close, one arm
        // per identifier it rested on, one open.
        expect(effects.filter(e => e === 'close')).toHaveLength(1);
        expect(effects.filter(e => e === 'arm')).toHaveLength(2);
        expect(state.phase).toBe('open');
        expect(state.token).toEqual(TOKEN_C);
    });

    it('does not restart the dwell for a wiggle inside the identifier', () => {
        // mousemove fires for a single pixel; treating that as a new hover would make the dwell
        // unreachable.
        const { state, effects } = run(
            [
                { type: 'pointermove', zone: 'token', token: TOKEN_A },
                { type: 'pointermove', zone: 'token', token: TOKEN_A },
                { type: 'pointermove', zone: 'token', token: TOKEN_A },
            ],
            openOnA(),
        );
        expect(effects).toEqual([]);
        expect(state.phase).toBe('open');
        expect(state.token).toEqual(TOKEN_A);
    });

    it('drops the pending close as soon as it closes the card itself', () => {
        const { effects } = run(
            [
                { type: 'pointermove', zone: 'outside', token: null },
                { type: 'pointermove', zone: 'other-token', token: TOKEN_B },
                { type: 'grace-elapsed' },
            ],
            openOnA(),
        );
        // A grace timer must not run later and close a card that has not opened.
        expect(effects).toContain('cancel-grace');
        expect(effects.filter(e => e === 'close')).toHaveLength(1);
    });

    it('re-arms for the identifier actually under the pointer while arming', () => {
        const { state, effects } = run([
            { type: 'pointermove', zone: 'token', token: TOKEN_A },
            { type: 'pointermove', zone: 'other-token', token: TOKEN_B },
            { type: 'hover-elapsed' },
        ]);
        expect(state.phase).toBe('open');
        expect(state.token).toEqual(TOKEN_B);
        expect(effects.filter(e => e === 'arm')).toHaveLength(2);
    });

    it('carries the close-grace only on an open state', () => {
        // Only an open state can have a grace timer running, which is why `rearm()` emits no
        // `cancel-grace` when nothing is open. The walk enumerates every reachable state.
        const zones: HoverZone[] = ['token', 'tooltip', 'other-token', 'outside'];
        const tokens = [null, TOKEN_A, TOKEN_B];
        const seen = new Set<string>();
        const queue: HoverMachineState[] = [HOVER_IDLE];
        while (queue.length) {
            const state = queue.pop()!;
            const inputs: HoverInput[] = [
                { type: 'hover-elapsed' },
                { type: 'grace-elapsed' },
                { type: 'scroll', zone: 'outside' },
                { type: 'scroll', zone: 'tooltip' },
                { type: 'doc-change' },
                { type: 'dismiss' },
                ...zones.flatMap((zone) => tokens.map((token) => ({ type: 'pointermove' as const, zone, token }))),
            ];
            for (const input of inputs) {
                const next = reduceHover(state, input).state;
                expect(
                    next.phase === 'open' || !next.gracePending,
                    `${state.phase} --${input.type}--> ${next.phase} with gracePending`,
                ).toBe(true);
                const key = `${next.phase}|${next.token?.from ?? 'null'}|${next.gracePending}`;
                if (!seen.has(key)) {
                    seen.add(key);
                    queue.push(next);
                }
            }
        }
        expect([...seen].filter((k) => k.endsWith('|true')).sort()).toEqual(['open|10|true', 'open|20|true']);
    });

    it('knows two ranges are the same token', () => {
        expect(sameToken({ from: 1, to: 3 }, { from: 1, to: 3 })).toBe(true);
        expect(sameToken({ from: 1, to: 3 }, { from: 1, to: 4 })).toBe(false);
        expect(sameToken(null, { from: 1, to: 3 })).toBe(false);
    });
});

describe('reduceHover — scrolling', () => {
    it('closes on a scroll the pointer is not inside', () => {
        const { state, effects } = run([{ type: 'scroll', zone: 'outside' }], openOnA());
        expect(state).toBe(HOVER_IDLE);
        expect(effects).toContain('close');
    });

    it('survives a scroll that starts inside the card', () => {
        const { state, effects } = run([{ type: 'scroll', zone: 'tooltip' }], openOnA());
        expect(state.phase).toBe('open');
        expect(effects).toEqual([]);
    });

    it('closes on scroll while arming, so a stale timer cannot open a card', () => {
        const { state, effects } = run([
            { type: 'pointermove', zone: 'token', token: TOKEN_A },
            { type: 'scroll', zone: 'outside' },
            { type: 'hover-elapsed' },
        ]);
        expect(state).toBe(HOVER_IDLE);
        expect(effects).not.toContain('open');
    });
});

describe('hoverDocsHTML', () => {
    // The stub stands in for the language-server renderer: it escapes plaintext and passes markdown
    // through, which is what marked does in the real implementation.
    const plugin = {
        docToHTML: (value: unknown, kind?: string) => {
            const text = typeof value === 'string' ? value : String((value as { value?: string })?.value ?? '');
            const effective = typeof value === 'object' && value && 'kind' in value ? (value as { kind: string }).kind : kind;
            return effective === 'plaintext' ? text.replace(/</g, '&lt;') : text;
        },
    } as unknown as LSPPlugin;

    it('wraps a MarkedString in a fenced code block', () => {
        const html = hoverDocsHTML(plugin, { contents: { language: 'go', value: 'func main()' } });
        expect(html).toContain('```go\nfunc main()\n```');
    });

    it('joins an array of marked strings', () => {
        const html = hoverDocsHTML(plugin, { contents: ['one', { language: 'go', value: 'two' }] });
        expect(html).toContain('one');
        expect(html).toContain('<br>');
    });

    it('sanitizes the markup a language server embedded in markdown', () => {
        // The only proof that this path routes through the sanitizer. The refusal rules themselves,
        // and DOMPurify's defaults beside them, are in `sanitize.unit.ts`.
        const html = hoverDocsHTML(plugin, {
            contents: { kind: 'markdown', value: 'docs <img src=x onerror=alert(1)><script>steal()</script>' },
        });
        expect(html).not.toContain('<script');
        expect(html).not.toContain('onerror');
    });

    it('drops the rules a server puts between sections, keeping the sections', () => {
        // A real server emits these as markdown `---`, which its renderer turns into <hr>. The stub
        // above does no markdown, so the value asks for the tag.
        const html = hoverDocsHTML(plugin, {
            contents: { kind: 'markdown', value: 'func Documented() int<hr>Does something useful.' },
        });
        expect(html).not.toContain('<hr');
        expect(html).toContain('func Documented() int');
        expect(html).toContain('Does something useful.');
    });

    it('returns nothing when the server sent no contents', () => {
        expect(hoverDocsHTML(plugin, null)).toBe('');
        expect(hoverDocsHTML(plugin, {})).toBe('');
    });
});

describe('isJumpModifier', () => {
    const click = (over: Partial<{ ctrlKey: boolean; metaKey: boolean; shiftKey: boolean; altKey: boolean }>) => ({
        ctrlKey: false,
        metaKey: false,
        shiftKey: false,
        altKey: false,
        ...over,
    });

    it('jumps on Ctrl or Cmd', () => {
        expect(isJumpModifier(click({ ctrlKey: true }))).toBe(true);
        expect(isJumpModifier(click({ metaKey: true }))).toBe(true);
    });

    it('is a plain click otherwise', () => {
        expect(isJumpModifier(click({}))).toBe(false);
    });

    it('leaves Shift and Alt to selection and multi-cursor', () => {
        expect(isJumpModifier(click({ ctrlKey: true, shiftKey: true }))).toBe(false);
        expect(isJumpModifier(click({ metaKey: true, altKey: true }))).toBe(false);
    });
});

describe('resolveHoverTimings', () => {
    it('waits half a second over the symbol before anything appears', () => {
        // A card that appears the moment the mouse crosses a symbol interrupts a read of the code.
        expect(DEFAULT_HOVER_TIME).toBe(500);
        expect(resolveHoverTimings({})).toEqual({
            hoverTime: DEFAULT_HOVER_TIME,
            graceMs: DEFAULT_HOVER_GRACE,
            waitingMs: DEFAULT_HOVER_WAITING,
        });
    });

    it('honours an explicit timing, including a zero delay', () => {
        expect(resolveHoverTimings({ hoverTime: 0, graceMs: 120 })).toEqual({
            hoverTime: 0,
            graceMs: 120,
            waitingMs: DEFAULT_HOVER_WAITING,
        });
    });

    it('runs no deadline of its own, so the request timer is the only one', () => {
        // A timing this file invents ends a wait the language server is still winning: gopls loads a cold
        // package in 13s and answers the hover right after.
        expect(Object.keys(resolveHoverTimings({}))).toEqual(['hoverTime', 'graceMs', 'waitingMs']);
        expect(DEFAULT_HOVER_WAITING).toBeLessThan(30000);
    });
});

describe('armWaitSentence — the card never stands on a bare placeholder', () => {
    /** fakeCard is the card as the wait sees it: one sentence, no DOM. */
    function fakeCard() {
        const said: string[] = [];
        return {
            said,
            showWaiting: (text: string) => said.push(`waiting:${text}`),
        };
    }

    it('names the server once the placeholder has been up long enough to look like a stall', () => {
        vi.useFakeTimers();
        try {
            const card = fakeCard();
            armWaitSentence(card, 700, () => 'waiting', () => true);
            vi.advanceTimersByTime(699);
            expect(card.said).toEqual([]);
            vi.advanceTimersByTime(1);
            expect(card.said).toEqual(['waiting:waiting']);
        } finally {
            vi.useRealTimers();
        }
    });

    it('keeps waiting past any round trip a cold index needs', () => {
        // Nothing the card decides ends a wait: only the request settling does, and gopls takes 13s to
        // load a cold package before it answers at all.
        vi.useFakeTimers();
        try {
            const card = fakeCard();
            armWaitSentence(card, 700, () => 'waiting', () => true);
            vi.advanceTimersByTime(60_000);
            expect(card.said).toEqual(['waiting:waiting']);
        } finally {
            vi.useRealTimers();
        }
    });

    it('says nothing to a card the pointer has left', () => {
        vi.useFakeTimers();
        try {
            const card = fakeCard();
            const live = false;
            armWaitSentence(card, 700, () => 'waiting', () => live);
            vi.advanceTimersByTime(60_000);
            expect(card.said).toEqual([]);
        } finally {
            vi.useRealTimers();
        }
    });

    it('stops the clock when the returned function is called', () => {
        vi.useFakeTimers();
        try {
            const card = fakeCard();
            const stop = armWaitSentence(card, 700, () => 'waiting', () => true);
            vi.advanceTimersByTime(699);
            stop();
            vi.advanceTimersByTime(60_000);
            expect(card.said).toEqual([]);
        } finally {
            vi.useRealTimers();
        }
    });

    it('reads the sentence when the clock fires, not when it is armed', () => {
        // A server that introduces itself after the pointer arrives is named by the name it gave.
        vi.useFakeTimers();
        try {
            let name = 'the language server';
            const card = fakeCard();
            armWaitSentence(card, 700, () => name, () => true);
            name = 'gopls';
            vi.advanceTimersByTime(700);
            expect(card.said).toEqual(['waiting:gopls']);
        } finally {
            vi.useRealTimers();
        }
    });
});

describe('failureSentence — a refusal is said in the refuser\'s words', () => {
    it('reads the message off a JSON-RPC error frame', () => {
        // The library rejects with the frame's error object; String() of it would print [object Object].
        expect(failureSentence({ code: -32000, message: 'the language server stopped' })).toBe(
            'the language server stopped',
        );
    });

    it('reads the message off a thrown Error', () => {
        expect(failureSentence(new Error('Client not connected'))).toBe('Client not connected');
    });

    it('says nothing when the refusal said nothing', () => {
        // An empty sentence means the card has no cause to show, so it closes instead. A blank message is
        // blank: the card would otherwise paint the spaces and look like an answer arrived.
        expect(failureSentence({ code: 1 })).toBe('');
        expect(failureSentence({ code: 1, message: '   ' })).toBe('');
        expect(failureSentence(null)).toBe('');
    });
});

describe('remember — one token\'s request is retryable after it fails', () => {
    it('keeps an answer, so the second hover over the same symbol costs nothing', async () => {
        const cache = new Map<string, Promise<string>>();
        const made: number[] = [];
        const make = () => {
            made.push(1);
            return Promise.resolve('docs');
        };
        expect(await remember(cache, 'k', make)).toBe('docs');
        expect(await remember(cache, 'k', make)).toBe('docs');
        expect(made).toHaveLength(1);
    });

    it('forgets a request that failed, so the next hover asks again', async () => {
        // A cache holding a rejected promise answers every later hover with that failure.
        const cache = new Map<string, Promise<string>>();
        const failure = remember(cache, 'k', () => Promise.reject(new Error('no answer')));
        await expect(failure).rejects.toThrow('no answer');
        // The drop is a `.catch` of its own, so let it run before reading the cache back.
        await Promise.resolve();
        expect(cache.has('k')).toBe(false);
        expect(await remember(cache, 'k', () => Promise.resolve('docs'))).toBe('docs');
    });
});

describe('statusSentence — the one line a waiting card owes', () => {
    const idle: ReportedWait = { refusal: '', busy: '', waited: false };

    it('is the bare placeholder until the wait has earned a sentence', () => {
        expect(statusSentence(idle, 'gopls')).toBe('…');
    });

    it('quotes what the server said it was doing, in its words', () => {
        // gopls says "Loading packages..." over `$/progress` while a cold project loads; the card repeats it.
        expect(statusSentence({ ...idle, busy: 'Loading packages...', waited: true }, 'gopls')).toBe(
            t('lsp.hoverBusy', { server: 'gopls', doing: 'Loading packages...' }),
        );
    });

    it('returns to the plain wait once the server stops reporting', () => {
        expect(statusSentence({ ...idle, busy: '', waited: true }, 'gopls')).toBe(
            t('lsp.hoverWaiting', { server: 'gopls' }),
        );
    });

    it('prefers why nothing came over what the server is doing', () => {
        expect(
            statusSentence({ refusal: 'the language server stopped', busy: 'Loading packages...', waited: true }, 'gopls'),
        ).toBe('the language server stopped');
    });
});

describe('HoverCard — the status line', () => {
    const status = (card: HoverCard) => card.dom.querySelector('.cm-lsp-action-status') as HTMLElement;

    it('begins on the placeholder and ends on a sentence naming the wait', () => {
        const card = new HoverCard(() => {});
        expect(status(card).textContent).toBe('…');
        expect(status(card).hidden).toBe(false);

        card.showWaiting('Waiting for gopls…');
        expect(status(card).textContent).toBe(t('lsp.hoverWaiting', { server: 'gopls' }));
        expect(status(card).hidden).toBe(false);
    });

    // Which sentence the line earns is `statusSentence`'s and `failureSentence`'s test above; the card only
    // writes what it is handed.

    it('collapses the status line once documentation arrives', () => {
        const card = new HoverCard(() => {});
        card.showWaiting('Waiting for gopls…');
        card.showDocs('<p>docs</p>');
        expect(status(card).hidden).toBe(true);
        expect((card.dom.querySelector('.cm-lsp-action-docs') as HTMLElement).hidden).toBe(false);
    });

    it('ignores a late write to a card that has been closed', () => {
        const card = new HoverCard(() => {});
        card.destroy();
        card.showWaiting('Waiting for gopls…');
        card.showDocs('<p>docs</p>');
        expect(status(card).textContent).toBe('…');
        expect((card.dom.querySelector('.cm-lsp-action-docs') as HTMLElement).hidden).toBe(true);
    });
});

describe('HoverCard — where the button lives', () => {
    const TARGET: DefinitionTarget = { path: '/repo/target.go', line: 3 };

    it('keeps the action row out of the scrolling documentation body', () => {
        const card = new HoverCard(() => {});
        const body = card.dom.querySelector('.cm-lsp-action-card-body') as HTMLElement;
        const row = card.dom.querySelector('.cm-lsp-action-row') as HTMLElement;
        // The card caps itself and the body scrolls, so a row rendered inside the body would slide
        // out of view with the documentation. As a sibling of a flex-shrink: 0 body it stays on the
        // bottom edge.
        expect(row.parentElement).toBe(card.dom);
        expect(body.contains(row)).toBe(false);
    });

    it('shows the button only for a target, and jumps with it', () => {
        const jumps: DefinitionTarget[] = [];
        const card = new HoverCard(target => jumps.push(target));
        const row = card.dom.querySelector('.cm-lsp-action-row') as HTMLElement;
        const button = card.dom.querySelector('.cm-lsp-action-button') as HTMLButtonElement;

        expect(row.hidden).toBe(true);
        card.showAction(TARGET);
        expect(row.hidden).toBe(false);

        button.click();
        expect(jumps).toEqual([TARGET]);
    });

    it('fills documentation without disturbing the action row', () => {
        const card = new HoverCard(() => {});
        card.showDocs('<p>docs</p>');
        card.showAction(TARGET);
        const docs = card.dom.querySelector('.cm-lsp-action-docs') as HTMLElement;
        expect(docs.hidden).toBe(false);
        expect(docs.innerHTML).toContain('docs');
        expect(card.dom.querySelector('.cm-lsp-action-status')!.hasAttribute('hidden')).toBe(true);
        // Documentation grows inside the body, above the row, never next to it.
        expect(card.dom.lastElementChild!.className).toContain('cm-lsp-action-row');
    });
});
