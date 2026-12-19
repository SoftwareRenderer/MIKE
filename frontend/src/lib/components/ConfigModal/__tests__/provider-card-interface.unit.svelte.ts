import { describe, it, expect, afterEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';

import ProviderCard from '$lib/components/ConfigModal/ProviderCard.svelte';
import type { ProviderDraft } from '$lib/components/ConfigModal/drafts';
import { t } from '$lib/i18n';

afterEach(cleanup);

/**
 * The card's Interface choice drives three things: the two named options with the stored one selected, the
 * URL example, and the freeze the operator's provider file puts on it. An agent provider is reached through
 * the bridge, so it is asked neither.
 */

const mq = { matches: false, media: '', addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, removeListener: () => {}, onchange: null, dispatchEvent: () => false };
window.matchMedia = () => mq;

function draft(overrides: Partial<ProviderDraft> = {}): ProviderDraft {
    return {
        uid: 'uid-1', id: 7, name: 'anthropic', display_name: undefined, kind: 'llm', interface: 'openai',
        url: 'https://api.anthropic.com/v1', api_key: '',
        models: [],
        concurrency: 1, max_requests_per_second: 0, stream_idle_seconds: 0,
        input_price: 0, output_price: 0, cache_read_price: 0, cache_write_price: 0,
        power_consumption_w: 0, electricity_cost_per_kwh: 0,
        fetchingModels: false, fetchError: '', testingConnection: false, testResult: null,
        expanded: true,
        ...overrides,
    };
}

function renderCard(provider: ProviderDraft, extra: { locked?: boolean; onDirty?: () => void } = {}) {
    return render(ProviderCard, {
        props: {
            providers: [provider],
            provider,
            index: 0,
            currencySymbol: '$',
            locked: extra.locked ?? false,
            lockedNoticeId: 'providers-locked',
            isDragging: false,
            onDragStart: () => {},
            onRemove: () => {},
            onFetchModels: () => {},
            onTestConnection: () => {},
            onAddModel: () => {},
            onRemoveModel: () => {},
            onDirty: extra.onDirty ?? (() => {}),
        },
    });
}

function select(container: HTMLElement): HTMLSelectElement | null {
    return container.querySelector('select[id$="-interface-0"]');
}

describe('Settings → Provider → Interface', () => {
    it('offers both wires and marks the stored one', () => {
        const { container } = renderCard(draft({ interface: 'anthropic' }));
        const control = select(container);
        expect(control).not.toBeNull();
        expect([...control!.options].map(o => o.value)).toEqual(['openai', 'anthropic']);
        expect([...control!.options].map(o => o.textContent)).toEqual([
            t('settings.provider.interfaceOpenAI'),
            t('settings.provider.interfaceAnthropic'),
        ]);
        expect(control!.value).toBe('anthropic');
    });

    it('a row that names no wire is read as the compatible one', () => {
        const { container } = renderCard(draft({ interface: undefined as unknown as ProviderDraft['interface'] }));
        expect(select(container)!.value).toBe('openai');
    });

    it('the URL example is the address of the chosen wire', () => {
        const openai = renderCard(draft({ url: '', interface: 'openai' }));
        expect((openai.container.querySelector('input[id$="-url-0"]') as HTMLInputElement).placeholder)
            .toContain('localhost:8080');
        cleanup();

        const anthropic = renderCard(draft({ url: '', interface: 'anthropic' }));
        expect((anthropic.container.querySelector('input[id$="-url-0"]') as HTMLInputElement).placeholder)
            .toBe('https://api.anthropic.com/v1');
    });

    it('choosing the other wire changes the draft and marks the form unsaved', async () => {
        let dirty = 0;
        const provider = draft({ interface: 'openai' });
        const { container } = renderCard(provider, { onDirty: () => { dirty++; } });

        await fireEvent.change(select(container)!, { target: { value: 'anthropic' } });
        expect(provider.interface).toBe('anthropic');
        expect(dirty).toBe(1);
    });

    it('is frozen with the rest of the card while the provider file owns the list', () => {
        const { container } = renderCard(draft(), { locked: true });
        const control = select(container)!;
        expect(control.disabled).toBe(true);
        expect(control.getAttribute('title')).toBe(t('settings.provider.lockedHint'));
        expect(control.getAttribute('aria-describedby')).toBe('providers-locked');
    });

    it('is not asked of an agent provider, which is reached through the bridge', () => {
        const { container } = renderCard(draft({ kind: 'agent', name: 'pi', url: 'agent://pi' }));
        expect(select(container)).toBeNull();
    });
});
