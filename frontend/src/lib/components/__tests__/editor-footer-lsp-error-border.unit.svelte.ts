import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

// The footer fetches the sandbox's memory record when the tooltip opens; the border cases need that fetch
// to answer, and nothing else.
const fetchMock = vi.fn();
vi.mock('$lib/api/lsp', () => ({
    fetchLSPSandboxMemory: (...args: unknown[]) => fetchMock(...args),
}));

import EditorFooter from '$lib/components/EditorFooter.svelte';
import { t } from '$lib/i18n';
import type { LSPSandboxMemory } from '$lib/types';

function renderFooter(overrides: Record<string, unknown> = {}) {
    return render(EditorFooter, {
        props: {
            cursorLine: 1,
            cursorCol: 1,
            lineCount: 10,
            charCount: 100,
            onFind: () => {},
            onWrapToggle: () => {},
            lspReady: true,
            lspConnecting: false,
            lspError: '',
            lspLanguage: 'Go',
            lspServerName: 'gopls',
            lspServerVersion: 'v0.15.0',
            lspMessage: '',
            lspWorkspace: '/tmp/workspace',
            lspFile: '/tmp/workspace/main.go',
            ...overrides,
        },
    });
}

// The aria-label is the button's identity, so it is read from the catalog: a rewording cannot break this
// file, and a button that loses its name can.
const lspButton = () =>
    document.querySelector(`button[aria-label="${t('lsp.statusAria')}"]`);
const buttonBordered = () => !!lspButton()?.classList.contains('lsp-error');
const statusValue = () => {
    const row = Array.from(document.querySelectorAll('.lsp-tooltip-row'))
        .find((r) => r.textContent?.includes(t('lsp.status')));
    return row?.querySelector('.lsp-tooltip-value') ?? null;
};

// The recorded shape of GET /api/lsp/memory for a container the kernel killed at its limit.
const killedSandbox = (): LSPSandboxMemory => ({
    running: false,
    memory_current_mb: 0,
    memory_limit_mb: 256,
    memory_peak_mb: 0,
    oom_kills: 1,
    ended: true,
    oom_killed: true,
    extension_name: 'Go Language Server (local copy)',
});

function openTooltip() {
    const button = lspButton();
    if (!button) throw new Error('LSP status button not found');
    button.dispatchEvent(new MouseEvent('click', { bubbles: true }));
}

// The border is the footer's way of saying "this file has no working language server" before it is
// clicked. The rule it reads is `lspFault`, shared with the tooltip's status row.
describe('EditorFooter LSP status button border', () => {
    beforeEach(() => {
        cleanup();
        fetchMock.mockReset();
        fetchMock.mockResolvedValue(null);
    });

    it('wears no border while the server is connected and no fault was reported', async () => {
        renderFooter();
        await vi.waitFor(() => expect(lspButton()).not.toBeNull());
        expect(buttonBordered()).toBe(false);
    });

    it('wears no border while the first connection is still being made', async () => {
        renderFooter({ lspReady: false, lspConnecting: true });
        await vi.waitFor(() => expect(lspButton()).not.toBeNull());
        expect(buttonBordered()).toBe(false);
    });

    it('borders the button when the connection failed, without the tooltip being opened', async () => {
        renderFooter({ lspReady: false, lspError: 'gopls refused to start' });
        await vi.waitFor(() => expect(buttonBordered()).toBe(true));
        expect(fetchMock).not.toHaveBeenCalled();
    });

    it('borders the button when the memory controller took the sandbox, on the same rule the tooltip reads', async () => {
        fetchMock.mockResolvedValue(killedSandbox());
        renderFooter();
        openTooltip();
        await vi.waitFor(() => expect(buttonBordered()).toBe(true));
        // One fault, one verdict: the status row the click opens says the same thing.
        expect(statusValue()?.className).toContain('lsp-error');
    });

    it('leaves the button unbordered when the sandbox stopped for another reason', async () => {
        fetchMock.mockResolvedValue({ ...killedSandbox(), oom_killed: false });
        renderFooter();
        openTooltip();
        await vi.waitFor(() => expect(statusValue()?.textContent).toBe(t('lsp.connected')));
        expect(buttonBordered()).toBe(false);
    });
});
