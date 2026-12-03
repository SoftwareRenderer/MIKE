import { describe, it, expect, afterEach } from 'vitest';
import { EditorView } from '@codemirror/view';
import { EditorState } from '@codemirror/state';
import {
    buildSectionHeaders,
    findLineElement,
    findStickyStack,
    getViewportTopLine,
    sectionHeadersField,
    stickyScroll,
    updateHeadersEffect,
    type SectionHeader,
} from '../sticky-scroll';

describe('findLineElement', () => {
    it('returns the nearest ancestor with the .cm-line class', () => {
        const content = document.createElement('div');
        content.className = 'cm-content cm-lineWrapping';
        const line = document.createElement('div');
        line.className = 'cm-line';
        const span = document.createElement('span');
        span.className = 'ͼo';
        line.appendChild(span);
        content.appendChild(line);
        document.body.appendChild(content);
        try {
            expect(findLineElement(span)).toBe(line);
            expect(findLineElement(line)).toBe(line);
        } finally {
            content.remove();
        }
    });

    it('does NOT match .cm-lineWrapping (avoids false positives)', () => {
        const content = document.createElement('div');
        content.className = 'cm-content cm-lineWrapping';
        // CodeMirror leaves a gap node over content it has not measured.
        const gap = document.createElement('div');
        gap.className = 'cm-gap';
        gap.style.height = '100px';
        content.appendChild(gap);
        document.body.appendChild(content);
        try {
            expect(findLineElement(gap)).toBeNull();
        } finally {
            content.remove();
        }
    });

    it('returns null when no line element is reachable within the walk depth', () => {
        const orphan = document.createElement('div');
        orphan.className = 'cm-gap';
        document.body.appendChild(orphan);
        try {
            expect(findLineElement(orphan)).toBeNull();
        } finally {
            orphan.remove();
        }
    });
});

describe('findStickyStack', () => {
    // The fake view resolves the top visible line from the document position at the viewport top,
    // so the answer is exact whatever the wrapped line heights are.
    function fakeView(topLineNumber: number) {
        return {
            state: { doc: { lineAt: () => ({ number: topLineNumber }) } },
            viewport: { from: 0, to: 1 },
        } as any;
    }

    it('returns the chain of enclosing scopes outermost → innermost', () => {
        const headers: SectionHeader[] = [
            { line: 1, endLine: 20, depth: 0 }, // class Foo
            { line: 2, endLine: 15, depth: 1 }, // method bar
            { line: 3, endLine: 8, depth: 2 },  // nested declaration
        ];
        expect(findStickyStack(fakeView(4), headers).map((h) => h.line)).toEqual([1, 2, 3]);
    });

    it('keeps the header pinned while the viewport top is inside the body', () => {
        // A full-body range: the declaration sits on line 10 and the body ends on line 40.
        const headers: SectionHeader[] = [{ line: 10, endLine: 40, depth: 0 }];
        // The header line sits above the viewport top, and the header must still pin while the
        // viewport top is inside the body.
        expect(findStickyStack(fakeView(12), headers).map((h) => h.line)).toEqual([10]);
        expect(findStickyStack(fakeView(30), headers).map((h) => h.line)).toEqual([10]);
        // Below the body end, nothing pins.
        expect(findStickyStack(fakeView(41), headers)).toEqual([]);
    });

    it('a degenerate one-line range never pins (why sticky uses LSP full-body ranges only)', () => {
        // The detach margin covers the 3 lines before endLine, so a range whose end is its own
        // line never pins, not even while that line is the viewport top. A symbol source that
        // reports a one-line range therefore shows no bar; only a full-body range does.
        const headers: SectionHeader[] = [{ line: 10, endLine: 10, depth: 0 }];
        expect(findStickyStack(fakeView(10), headers)).toEqual([]);
        expect(findStickyStack(fakeView(12), headers)).toEqual([]);
    });

    it('returns [] when the top line is above any header', () => {
        const headers: SectionHeader[] = [{ line: 5, endLine: 10, depth: 0 }];
        expect(findStickyStack(fakeView(1), headers)).toEqual([]);
    });

    it('returns [] for empty headers or positions beyond the last section', () => {
        const headers: SectionHeader[] = [{ line: 5, endLine: 10, depth: 0 }];
        expect(findStickyStack(fakeView(5), [])).toEqual([]);
        // The top line passes the last section's end, so nothing pins.
        expect(findStickyStack(fakeView(11), headers)).toEqual([]);
    });

    it('detaches a flat section within the margin before the next header', () => {
        const sections: SectionHeader[] = [
            { line: 10, endLine: 24, depth: 0 }, // the 3-line detach margin keeps it pinned below line 21
            { line: 25, endLine: 40, depth: 0 },
        ];
        expect(findStickyStack(fakeView(20), sections).map((h) => h.line)).toEqual([10]); // within margin
        expect(findStickyStack(fakeView(21), sections)).toEqual([]); // in the gap
        expect(findStickyStack(fakeView(24), sections)).toEqual([]);
        expect(findStickyStack(fakeView(25), sections).map((h) => h.line)).toEqual([25]); // next section pins
    });

    it('detaches only the innermost bar near its end, keeping ancestors', () => {
        const headers: SectionHeader[] = [
            { line: 1, endLine: 20, depth: 0 }, // function foo
            { line: 2, endLine: 5, depth: 1 },  // nested declaration (ends line 5)
        ];
        // Line 4 is inside the inner section's detach margin (endLine 5 − 3 = 2), so the inner bar
        // yields and the enclosing function stays.
        expect(findStickyStack(fakeView(4), headers).map((h) => h.line)).toEqual([1]);
    });

    it('caps the stack at MAX_STICKY_DEPTH (outermost dropped)', () => {
        const headers: SectionHeader[] = [
            { line: 1, endLine: 100, depth: 0 }, // class
            { line: 2, endLine: 90, depth: 1 },  // fn
            { line: 3, endLine: 80, depth: 2 },  // nested 1
            { line: 4, endLine: 70, depth: 3 },  // nested 2
            { line: 5, endLine: 60, depth: 4 },  // nested 3
            { line: 6, endLine: 50, depth: 5 },  // nested 4
        ];
        const stack = findStickyStack(fakeView(20), headers);
        expect(stack.length).toBe(4);
        expect(stack[0].line).toBe(3); // the four innermost sections stay; lines 1 and 2 drop
        expect(stack[3].line).toBe(6);
    });

    it('handles the function → loop → nested loop case', () => {
        const headers: SectionHeader[] = [
            { line: 1, endLine: 30, depth: 0 }, // function
            { line: 2, endLine: 20, depth: 1 },  // outer loop
            { line: 3, endLine: 10, depth: 2 },  // inner loop
        ];
        const stack = findStickyStack(fakeView(5), headers);
        expect(stack.map((h) => h.line)).toEqual([1, 2, 3]);
        // Past the inner loop's end, only the outer scopes remain.
        expect(findStickyStack(fakeView(15), headers).map((h) => h.line)).toEqual([1, 2]);
        expect(findStickyStack(fakeView(25), headers).map((h) => h.line)).toEqual([1]);
    });
});

describe('getViewportTopLine', () => {
    // Fake doc where lineAt(position) returns the line containing `position`.
    // Lines are 10 chars each: line N starts at (N-1)*10.
    function fakeDoc() {
        return {
            lineAt: (pos: number) => ({ number: Math.floor(pos / 10) + 1 }),
        } as any;
    }

    it('falls back to the viewport estimate when there is no scrollDOM (jsdom)', () => {
        const view = {
            state: { doc: fakeDoc() },
            viewport: { from: 42, to: 90 },
        } as any;
        expect(getViewportTopLine(view)).toBe(5); // lineAt(42) → floor(42/10)+1 = 5
    });

    it('prefers real DOM geometry over the (stale) viewport estimate', () => {
        const view = {
            state: { doc: fakeDoc() },
            viewport: { from: 0, to: 10 }, // a stale estimate would say line 1
            scrollDOM: {
                getBoundingClientRect: () => ({ left: 100, top: 200, width: 500, height: 400 }),
            },
            // the top edge maps to character 745, which is line 75
            posAtCoords: (coords: { x: number; y: number }) => {
                expect(coords.x).toBeGreaterThanOrEqual(100);
                expect(coords.y).toBeGreaterThanOrEqual(200);
                return 745;
            },
        } as any;
        expect(getViewportTopLine(view)).toBe(75);
    });

    it('falls back when posAtCoords returns null (point maps outside the editor)', () => {
        const view = {
            state: { doc: fakeDoc() },
            viewport: { from: 42, to: 90 },
            scrollDOM: { getBoundingClientRect: () => ({ left: 0, top: 0, width: 500, height: 400 }) },
            posAtCoords: () => null,
        } as any;
        expect(getViewportTopLine(view)).toBe(5);
    });

    it('falls back when the rect is zero-sized (element not laid out)', () => {
        const view = {
            state: { doc: fakeDoc() },
            viewport: { from: 42, to: 90 },
            scrollDOM: { getBoundingClientRect: () => ({ left: 0, top: 0, width: 0, height: 0 }) },
            posAtCoords: () => 999, // must not run
        } as any;
        expect(getViewportTopLine(view)).toBe(5);
    });

    it('falls back when posAtCoords throws', () => {
        const view = {
            state: { doc: fakeDoc() },
            viewport: { from: 42, to: 90 },
            scrollDOM: { getBoundingClientRect: () => ({ left: 0, top: 0, width: 500, height: 400 }) },
            posAtCoords: () => {
                throw new Error('no layout');
            },
        } as any;
        expect(getViewportTopLine(view)).toBe(5);
    });
});

describe('buildSectionHeaders', () => {
    it('annotates declarations with containment depth and full endLine', () => {
        const headers = buildSectionHeaders([
            { line: 1, endLine: 20 }, // function foo (full body)
            { line: 6, endLine: 15 }, // method inside foo
        ]);
        expect(headers).toEqual([
            { line: 1, endLine: 20, depth: 0 }, // foo
            { line: 6, endLine: 15, depth: 1 }, // method inside foo
        ]);
    });
});

describe('stickyScroll (real EditorView in jsdom)', () => {
    // Two function-like sections; section 1 spans lines 1–6, so the detach
    // margin (topLine < endLine − 3) lets the bar stick at the doc top.
    const DOC = [
        'function foo() {',
        '  const a = 1;',
        '  const b = 2;',
        '  const c = 3;',
        '  return a + b + c;',
        '}',
        'function bar() {',
        '  return 42;',
        '',
    ].join('\n');

    let parent: HTMLDivElement | undefined;
    let view: EditorView | undefined;

    /** Mount a minimal editor with the sticky-scroll plugin. */
    function mount() {
        parent = document.createElement('div');
        document.body.appendChild(parent);
        view = new EditorView({
            state: EditorState.create({
                doc: DOC,
                extensions: [sectionHeadersField, stickyScroll()],
            }),
            parent,
        });
    }

    // Async re-renders settle on the next timer. The bar insertion itself is synchronous: the
    // parent is in the document before EditorView is constructed.
    const flush = () => new Promise<void>((resolve) => setTimeout(resolve, 0));

    const bar = () => view!.dom.querySelector('.cm-sticky-scroll') as HTMLElement | null;

    function setHeaders(headers: SectionHeader[]) {
        view!.dispatch({ effects: updateHeadersEffect.of(headers) });
    }

    afterEach(() => {
        view?.destroy();
        view = undefined;
        parent?.remove();
        parent = undefined;
    });

    it('shows the sticky bar with the header line text', async () => {
        mount();
        await flush();
        setHeaders([{ line: 1, endLine: 6, depth: 0 }]);
        await flush();

        const b = bar();
        expect(b).toBeTruthy();
        expect(b!.style.display).not.toBe('none');
        expect(b!.textContent).toContain('function foo');
    });

    it('re-renders when the header line is edited in place (same line number)', async () => {
        mount();
        await flush();
        setHeaders([{ line: 1, endLine: 6, depth: 0 }]);
        await flush();

        const b = bar()!;
        expect(b.textContent).toContain('function foo');

        // The header line's text changes and its line number does not, so the render cache must
        // key on the text as well.
        const line1 = view!.state.doc.line(1);
        const from = line1.from + line1.text.indexOf('foo');
        view!.dispatch({ changes: { from, to: from + 3, insert: 'baz' } });
        await flush();

        expect(b.textContent).toContain('function baz');
        expect(b.textContent).not.toContain('foo');
    });

    it('does not re-render when an unrelated line changes (render cache hit)', async () => {
        mount();
        await flush();
        setHeaders([{ line: 1, endLine: 6, depth: 0 }]);
        await flush();

        const b = bar()!;
        const before = b.innerHTML;

        // Line 8 sits inside the second function, not on the header line.
        const line8 = view!.state.doc.line(8);
        const at = line8.from + line8.text.indexOf('42');
        view!.dispatch({ changes: { from: at, to: at + 2, insert: '7' } });
        await flush();

        expect(b.innerHTML).toBe(before);
    });

    it('ignores headers whose line is outside the document (no RangeError)', async () => {
        mount();
        await flush();
        // doc.line(0) throws RangeError, and line 999 is past the end.
        setHeaders([{ line: 0, endLine: 10, depth: 0 }, { line: 999, endLine: 999, depth: 0 }]);
        await flush();

        const b = bar();
        expect(b === null || (b.style.display === 'none' && b.innerHTML === '')).toBe(true);
    });
});
