// @vitest-environment jsdom
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, cleanup, act, fireEvent } from '@testing-library/svelte';

vi.mock('svelte', async (importOriginal) => {
    const svelte = await importOriginal<typeof import('svelte')>();
    return {
        ...svelte,
        onMount: (cb: () => void | Promise<void>) => { void Promise.resolve().then(cb); },
    };
});

const readFsFile = vi.fn();

vi.mock('$lib/api', async (importOriginal) => {
    const real = await importOriginal<typeof import('$lib/api')>();
    return {
        ...real,
        readFsFile: (params: { path: string }) => readFsFile(params),
        writeFsFile: vi.fn(async () => undefined),
    };
});

vi.mock('$lib/stores', () => ({
    appStore: { config: {} },
    dialogStore: { showToast: vi.fn(), showConfirm: vi.fn(async () => true) },
}));

vi.mock('$lib/storage', () => ({
    getEditorDraft: () => Promise.resolve(null),
    setEditorDraft: () => Promise.resolve(),
    clearEditorDraft: () => Promise.resolve(),
    loadEditorHistory: () => Promise.resolve(null),
    saveEditorHistory: () => Promise.resolve(),
    loadAppSetting: () => Promise.resolve(false),
    saveAppSetting: () => Promise.resolve(),
}));

vi.mock('$lib/utils/lsp-connection-manager', () => ({
    isLSPAvailable: () => false,
    requestLSPChannel: () => ({ release: () => {} }),
}));

import FileEditor from '$lib/components/FileEditor.svelte';
import { t } from '$lib/i18n';

const FILE_PATH = '/workspaces/p1/t1/src/a-very-long-file-name.go';
const DISPLAY_PATH = 'src/a-very-long-file-name.go';

async function open(props: Record<string, unknown> = {}): Promise<HTMLElement> {
    readFsFile.mockResolvedValue({ content: 'alpha', gutter_markers: {} });
    const { container } = render(FileEditor, {
        props: {
            projectId: 'p1',
            taskId: 't1',
            filePath: FILE_PATH,
            targetLine: 0,
            mode: 'diff',
            workspaceDir: '/workspaces',
            projectPath: '/repo',
            displayPath: DISPLAY_PATH,
            isMobile: true,
            onClose: () => {},
            ...props,
        },
    });
    await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
    return container;
}

/** A browser tap = a bubbling pointerdown followed by a click. */
async function tap(el: Element) {
    el.dispatchEvent(new MouseEvent('pointerdown', { bubbles: true }));
    await fireEvent.click(el);
}

beforeEach(() => {
    vi.useFakeTimers();
    readFsFile.mockReset();
});

afterEach(() => {
    cleanup();
    vi.useRealTimers();
    delete (navigator as { clipboard?: unknown }).clipboard;
});

describe('the diff editor filename tooltip', () => {
    it('shows the full repository-relative path on a mobile tap', async () => {
        const container = await open();
        const label = container.querySelector('.file-path') as HTMLElement;
        expect(container.querySelector('.path-tooltip')).toBeNull();

        await tap(label);

        const tip = container.querySelector('.path-tooltip');
        expect(tip).toBeTruthy();
        expect(tip!.querySelector('.path-tooltip-text')!.textContent).toBe(DISPLAY_PATH);
        expect(label.getAttribute('aria-describedby')).toBe('file-editor-path-tooltip');
    });

    it('toggles off when the filename is tapped again', async () => {
        const container = await open();
        const label = container.querySelector('.file-path') as HTMLElement;
        await tap(label);
        expect(container.querySelector('.path-tooltip')).toBeTruthy();

        await tap(label);

        expect(container.querySelector('.path-tooltip')).toBeNull();
        expect(label.getAttribute('aria-describedby')).toBeNull();
    });

    it('dismisses on an outside pointerdown', async () => {
        const container = await open();
        await tap(container.querySelector('.file-path')!);
        expect(container.querySelector('.path-tooltip')).toBeTruthy();

        document.dispatchEvent(new MouseEvent('pointerdown', { bubbles: true }));

        await vi.waitFor(() => expect(container.querySelector('.path-tooltip')).toBeNull());
    });

    it('auto-hides after 2.5 seconds', async () => {
        const container = await open();
        await tap(container.querySelector('.file-path')!);
        expect(container.querySelector('.path-tooltip')).toBeTruthy();

        await act(async () => { await vi.advanceTimersByTimeAsync(2500); });

        expect(container.querySelector('.path-tooltip')).toBeNull();
    });

    it('copies the full path without dismissing the tooltip', async () => {
        const writeText = vi.fn().mockResolvedValue(undefined);
        Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
        const container = await open();
        await tap(container.querySelector('.file-path')!);
        const copyButton = container.querySelector('.path-tooltip-copy') as HTMLButtonElement;

        await tap(copyButton);

        await vi.waitFor(() => expect(writeText).toHaveBeenCalledWith(DISPLAY_PATH));
        expect(copyButton.textContent).toContain(t('task.header.copied'));
        expect(container.querySelector('.path-tooltip')).toBeTruthy();
    });

    it('does nothing on desktop, where the native title is the affordance', async () => {
        const container = await open({ isMobile: false });
        const label = container.querySelector('.file-path') as HTMLElement;

        await tap(label);

        expect(container.querySelector('.path-tooltip')).toBeNull();
        expect(label.title).toBe(FILE_PATH);
    });
});
