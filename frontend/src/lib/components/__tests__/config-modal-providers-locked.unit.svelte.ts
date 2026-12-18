import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, fireEvent, cleanup, waitFor } from '@testing-library/svelte';
import ConfigModal from '$lib/components/ConfigModal.svelte';
import type { Config, Provider } from '$lib/types';
import { updateConfig } from '$lib/api';
import { t } from '$lib/i18n';

vi.mock('$lib/api', async (importOriginal) => {
    const actual = await importOriginal<typeof import('$lib/api')>();
    return { ...actual, updateConfig: vi.fn(), fetchModels: vi.fn() };
});

const ADD = 'button[title="Add a new LLM provider"]';
const SAVE = 'button[title="Save settings"]';

/**
 * The operator's provider file in force: the Providers tab lists the file's providers and offers no way to
 * change one. "+ Add Provider" is replaced by the sentence that says why, and the save sends no provider
 * list at all — the server refuses a write that would change it, and the UI never claims one it did not send.
 */

beforeEach(() => {
    Object.defineProperty(Element.prototype, 'scrollIntoView', { configurable: true, value: () => {} });
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false, media: query, onchange: null,
        addEventListener: () => {}, removeEventListener: () => {},
        addListener: () => {}, removeListener: () => {}, dispatchEvent: () => false,
    }));
    vi.mocked(updateConfig).mockReset();
});

afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
});

function savedProvider(id: number): Provider {
    return {
        id, name: '', kind: 'llm', url: 'https://first.example.com/v1', api_key: '••••••••••',
        models: [{ name: 'gpt-test' }], concurrency: 1, max_requests_per_second: 0, stream_idle_seconds: 0,
    };
}

function makeConfig(restricted: boolean): Config {
    return {
        workspace_dir: '/tmp/wt', database_path: '/tmp/db', version: '1.0.0',
        providers: [savedProvider(7)],
        worker_provider: '7', worker_model: 'gpt-test', utility_provider: '7', utility_model: 'gpt-test',
        providers_restricted: restricted,
    };
}

const settle = () => new Promise(r => setTimeout(r, 30));

async function save(container: HTMLElement, config: Config) {
    vi.mocked(updateConfig).mockResolvedValue(config);
    fireEvent.click(container.querySelector(SAVE)!);
    await waitFor(() => expect(updateConfig).toHaveBeenCalledTimes(1), { timeout: 2000 });
    return vi.mocked(updateConfig).mock.calls[0][0] as unknown as Record<string, unknown>;
}

describe('Settings → Providers under the operator provider file', () => {
    it('replaces "+ Add Provider" with the sentence naming the administrator', async () => {
        const { container } = render(ConfigModal, {
            props: { config: makeConfig(true), onClose: vi.fn(), onSaved: vi.fn() },
        });
        await settle();

        expect(container.querySelector(ADD)).toBeNull();
        const notice = container.querySelector('[data-testid="providers-locked"]');
        expect(notice?.textContent?.trim()).toBe(t('settings.providers.adminConfigured'));
        // The provider itself is still listed: the lock freezes the list, it does not hide it.
        expect(container.querySelectorAll('.provider-card').length).toBe(1);
    });

    it('sends no provider list, and still sends the rest', async () => {
        const config = makeConfig(true);
        const { container } = render(ConfigModal, {
            props: { config, onClose: vi.fn(), onSaved: vi.fn() },
        });
        await settle();

        const body = await save(container, config);
        expect('providers' in body).toBe(false);
        expect(body.workspace_dir).toBe('/tmp/wt');
    });

    // The baseline that makes the two assertions above mean the file rather than a broken tab.
    it('offers the button and sends the list when no file is in force', async () => {
        const config = makeConfig(false);
        const { container } = render(ConfigModal, {
            props: { config, onClose: vi.fn(), onSaved: vi.fn() },
        });
        await settle();

        expect(container.querySelector(ADD)).toBeTruthy();
        const body = await save(container, config);
        expect(Array.isArray(body.providers)).toBe(true);
        expect((body.providers as Provider[])[0].url).toBe('https://first.example.com/v1');
    });
});
