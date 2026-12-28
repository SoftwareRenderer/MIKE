import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, fireEvent, cleanup, waitFor } from '@testing-library/svelte';
import ConfigModal from '$lib/components/ConfigModal.svelte';
import type { Config } from '$lib/types';
import { updateConfig } from '$lib/api';
import { saveAppSetting } from '$lib/storage';
import { appStore, uiStore } from '$lib/stores';

vi.mock('$lib/api', async (importOriginal) => {
    const actual = await importOriginal<typeof import('$lib/api')>();
    return { ...actual, updateConfig: vi.fn() };
});

vi.mock('$lib/storage', async (importOriginal) => {
    const actual = await importOriginal<typeof import('$lib/storage')>();
    return {
        ...actual,
        loadAppSetting: vi.fn(async (_key: string, defaultValue: unknown) => defaultValue),
        saveAppSetting: vi.fn(async () => {}),
    };
});

const SAVE = 'button[title="Save settings"]';
const PWA_INPUT = '#pwa-name';

function makeConfig(overrides: Partial<Config> = {}): Config {
    return {
        workspace_dir: '/tmp/wt',
        database_path: '/tmp/db',
        version: '1.0.0',
        providers: [
            { id: 1, url: 'http://localhost:9999/v1', models: [{ name: 'model-a' }], concurrency: 1, max_requests_per_second: 0, stream_idle_seconds: 0 },
        ],
        worker_provider: '1',
        worker_model: 'model-a',
        utility_provider: '1',
        utility_model: 'model-a',
        ...overrides,
    } as Config;
}

async function openAbout(config: Config) {
    const onSaved = vi.fn();
    const utils = render(ConfigModal, { props: { config, onClose: vi.fn(), onSaved } });
    await waitFor(() => expect(utils.container.querySelector('button.tab-btn')).toBeTruthy(), { timeout: 1000 });
    const about = Array.from(utils.container.querySelectorAll('button.tab-btn'))
        .find((button) => button.textContent?.trim() === 'About')!;
    fireEvent.click(about);
    const input = await waitFor(() => {
        const element = utils.container.querySelector<HTMLInputElement>(PWA_INPUT);
        expect(element).toBeTruthy();
        return element!;
    }, { timeout: 1000 });
    return { ...utils, input, onSaved };
}

async function save(container: HTMLElement, onSaved: ReturnType<typeof vi.fn>): Promise<Config> {
    fireEvent.click(container.querySelector(SAVE)!);
    await waitFor(() => expect(updateConfig).toHaveBeenCalledTimes(1), { timeout: 1000 });
    await waitFor(() => expect(onSaved).toHaveBeenCalledTimes(1), { timeout: 1000 });
    return vi.mocked(updateConfig).mock.calls[0][0] as Config;
}

beforeEach(() => {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: false,
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }));
    appStore.pwaInstallPrompt = null;
    vi.mocked(updateConfig).mockReset();
    vi.mocked(saveAppSetting).mockClear();
});

afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    uiStore.autoMaximizeCodeViewer = true;
});

describe('Settings → About → PWA display name', () => {
    it('shows the server value and saves an edit', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig({ pwa_name: 'Acme Board' }));
        const { container, input, onSaved } = await openAbout(makeConfig({ pwa_name: 'MIKE' }));

        expect(input.value).toBe('MIKE');
        await fireEvent.input(input, { target: { value: 'Acme Board' } });
        const body = await save(container, onSaved);

        expect(body.pwa_name).toBe('Acme Board');
    });

    it('keeps the blank default and does not require an install prompt', async () => {
        vi.mocked(updateConfig).mockResolvedValue(makeConfig());
        const { container, input, onSaved } = await openAbout(makeConfig());

        expect(input.value).toBe('');
        expect(container.querySelector('.btn-pwa-install')).toBeNull();
        const body = await save(container, onSaved);

        expect(body.pwa_name).toBe('');
    });
});
