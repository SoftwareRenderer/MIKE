// @vitest-environment jsdom
// The Review Changes panel's per-block revert control. It belongs to a run of changed rows in the working
// tree and to nothing else: not a committed half, not an untracked file, not a host that never asked for it.
import { describe, it, expect, afterEach, vi } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';
import DiffViewer from '$lib/components/DiffViewer.svelte';
import type { DiffFile, DiffRow } from '$lib/types/diff';
import { blockKey } from '$lib/utils/diff-parser';
import { t } from '$lib/i18n';

vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));

afterEach(cleanup);

const RUN_A = { oldStart: 2, oldLines: 1, newStart: 2, newLines: 1 };
const RUN_B = { oldStart: 4, oldLines: 0, newStart: 4, newLines: 1 };

function rows(): DiffRow[] {
    return [
        { lineNumber: 1, variant: 'context', text: 'one' },
        { lineNumber: 2, variant: 'removed', text: 'two', block: RUN_A },
        { lineNumber: 2, variant: 'added', text: 'TWO' },
        { lineNumber: 3, variant: 'context', text: 'three' },
        { lineNumber: 4, variant: 'added', text: 'four', block: RUN_B },
    ];
}

function file(path: string, extra: Partial<DiffFile> = {}): DiffFile {
    return { path, rows: rows(), added: 2, removed: 1, ...extra };
}

function revertBtns(container: HTMLElement): HTMLElement[] {
    return [...container.querySelectorAll<HTMLElement>('.diff-revert-block-btn')];
}

function gutterRow(container: HTMLElement, text: string): HTMLElement {
    const row = [...container.querySelectorAll<HTMLElement>('.diff-row')]
        .find(el => el.querySelector('.diff-text')?.textContent === text);
    const index = [...container.querySelectorAll<HTMLElement>('.diff-line-content-wrapper > .diff-row')].indexOf(row!);
    return container.querySelectorAll<HTMLElement>('.diff-gutter > .diff-gutter-row')[index];
}

function open(props: Record<string, unknown> = {}) {
    return render(DiffViewer, {
        props: {
            stagedFiles: [file('staged.ts')],
            unstagedFiles: [file('working.ts')],
            unstagedUntracked: [],
            onRevertBlock: vi.fn(),
            ...props,
        },
    });
}

describe('the block revert control', () => {
    it('sits on the row that opens each run, and on no other row', () => {
        const { container } = open();
        // Two files × two runs.
        expect(revertBtns(container)).toHaveLength(4);
        for (const btn of revertBtns(container)) {
            expect(btn.getAttribute('aria-label')).toBe(t('git.revertBlock'));
        }
    });

    it('draws nothing where the host does not ask for a revert', () => {
        const { container } = open({ onRevertBlock: undefined });
        expect(revertBtns(container)).toHaveLength(0);
    });

    it('draws nothing on a committed half, which no click may rewrite', () => {
        const { container } = render(DiffViewer, {
            props: {
                committedFiles: [file('committed.ts')],
                stagedFiles: [],
                unstagedFiles: [],
                unstagedUntracked: [],
                onRevertBlock: vi.fn(),
            },
        });
        expect(revertBtns(container)).toHaveLength(0);
    });

    it('draws nothing on an untracked file, whose lines HEAD never held', () => {
        const { container } = render(DiffViewer, {
            props: {
                stagedFiles: [],
                unstagedFiles: [],
                unstagedUntracked: [{ path: 'new.ts', file: file('new.ts') }],
                onRevertBlock: vi.fn(),
            },
        });
        expect(revertBtns(container)).toHaveLength(0);
    });

    it('names the run, the file and the half the reader clicked in', () => {
        const onRevertBlock = vi.fn();
        const { container } = open({ onRevertBlock });
        const buttons = revertBtns(container);

        fireEvent.click(buttons[2]);
        expect(onRevertBlock).toHaveBeenCalledWith('working.ts', RUN_A, false);
        onRevertBlock.mockClear();

        fireEvent.click(buttons[0]);
        expect(onRevertBlock).toHaveBeenCalledWith('staged.ts', RUN_A, true);
        onRevertBlock.mockClear();

        fireEvent.click(buttons[3]);
        expect(onRevertBlock).toHaveBeenCalledWith('working.ts', RUN_B, false);
    });

    it('does not open the file underneath the control', () => {
        const onLineClick = vi.fn();
        const onRevertBlock = vi.fn();
        const { container } = open({ onLineClick, onRevertBlock });

        fireEvent.click(revertBtns(container)[0]);
        expect(onRevertBlock).toHaveBeenCalledTimes(1);
        expect(onLineClick).not.toHaveBeenCalled();
    });

    it('is revealed by the pointer being anywhere on the run it opens', async () => {
        const { container } = open();
        const opener = revertBtns(container)[0];
        expect(opener.classList.contains('diff-revert-shown')).toBe(false);

        await fireEvent.mouseEnter(gutterRow(container, 'two'));
        expect(opener.classList.contains('diff-revert-shown')).toBe(true);

        // The added row of the same run is the same change, and the control stays for it.
        await fireEvent.mouseEnter(gutterRow(container, 'TWO'));
        expect(opener.classList.contains('diff-revert-shown')).toBe(true);

        // A context row belongs to no run, so nothing is offered for it.
        await fireEvent.mouseEnter(gutterRow(container, 'one'));
        expect(opener.classList.contains('diff-revert-shown')).toBe(false);
    });

    it('spins the control that was pressed and leaves every other one disabled', () => {
        const { container } = open({ revertingBlock: blockKey('working.ts', RUN_A) });
        const buttons = revertBtns(container);
        const pressed = buttons[2];

        expect(pressed.querySelector('.spinner')).not.toBeNull();
        expect(pressed.getAttribute('aria-busy')).toBe('true');
        expect(pressed.getAttribute('aria-describedby')).toBe('diff-stage-busy');
        for (const btn of buttons) expect(btn.hasAttribute('disabled')).toBe(true);
    });
});
