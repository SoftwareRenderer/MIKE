import { describe, it, expect, afterEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';

import ProviderCard from '$lib/components/ConfigModal/ProviderCard.svelte';
import type { ProviderDraft } from '$lib/components/ConfigModal/drafts';
import { t } from '$lib/i18n';

afterEach(cleanup);

/**
 * The operator's provider file is in force: the card is read as it stands. The person sees the provider —
 * its address, its models, its numbers — and can open it, while everything that would change it is dead or
 * gone. A dead control carries the reason in its own title and points at the page's one notice, because a
 * `title` alone needs a hover and a disabled control is what the pointer is not meant to reach.
 */

const mq = { matches: false, media: '', addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, removeListener: () => {}, onchange: null, dispatchEvent: () => false };
window.matchMedia = () => mq;

const NOTICE_ID = 'providers-locked';

function draft(overrides: Partial<ProviderDraft> = {}): ProviderDraft {
    return {
        uid: 'uid-1', id: 7, name: '', display_name: undefined, kind: 'llm', interface: 'openai',
        url: 'https://first.example.com/v1', api_key: '••••••••••',
        models: [{ name: 'gpt-test', readonly: false, reasoning_effort: '', context_window: null, input_price: null, output_price: null, cache_read_price: null, cache_write_price: null, power_consumption_w: null, sampling: { temperature: null, top_p: null, top_k: null, min_p: null, frequency_penalty: null, presence_penalty: null, repetition_penalty: null, seed: null } }],
        concurrency: 3, max_requests_per_second: 2, stream_idle_seconds: 90,
        input_price: 1, output_price: 2, cache_read_price: 0, cache_write_price: 0,
        power_consumption_w: 0, electricity_cost_per_kwh: 0,
        fetchingModels: false, fetchError: '', testingConnection: false, testResult: null,
        expanded: true,
        ...overrides,
    };
}

function renderCard(provider: ProviderDraft, locked: boolean) {
    return render(ProviderCard, {
        props: {
            providers: [provider],
            provider,
            index: 0,
            currencySymbol: '$',
            locked,
            lockedNoticeId: NOTICE_ID,
            isDragging: false,
            onDragStart: () => {},
            onRemove: () => {},
            onFetchModels: () => {},
            onTestConnection: () => {},
            onAddModel: () => {},
            onRemoveModel: () => {},
            onDirty: () => {},
        },
    });
}

function input(container: ParentNode, id: string): HTMLInputElement | null {
    try {
        return container.querySelector(id) as HTMLInputElement | null;
    } catch (e) {
        throw new Error(`selector ${id} rejected: ${e}`);
    }
}

const EVERY_INPUT = ['#provider-url-0', '#provider-key-0', '#concurrency-0', '#max-rps-0', '#stream-idle-0', '#input-price-0'];

describe('ProviderCard under the operator provider file', () => {
    it('still shows the provider it froze', async () => {
        const { container } = renderCard(draft(), true);

        expect(container.querySelector('.provider-display-name')?.textContent).toContain('example.com');
        expect(input(container, '#provider-url-0')?.value).toBe('https://first.example.com/v1');
        // A model row opens: its prices and samplers are the provider's own figures, and reading them is
        // what the lock leaves as well.
        fireEvent.click(container.querySelector('.btn-expand-model')!);
        await waitFor(() => expect(input(container, '#model-input-price-0-0')).toBeTruthy());
        // The expand control survives: reading the card is what the lock leaves.
        expect(container.querySelector('.btn-expand')).toBeTruthy();
    });

    it('deadens every field and points each at the one reason', async () => {
        const { container } = renderCard(draft(), true);

        for (const id of EVERY_INPUT) {
            const el = input(container, id);
            expect(el, id).toBeTruthy();
            expect(el!.disabled, id).toBe(true);
            expect(el!.getAttribute('title'), id).toBe(t('settings.provider.lockedHint'));
            expect(el!.getAttribute('aria-describedby'), id).toBe(NOTICE_ID);
        }
        for (const sel of ['.btn-fetch', '.btn-test']) {
            const el = container.querySelector(sel) as HTMLButtonElement | null;
            expect(el, sel).toBeTruthy();
            expect(el!.disabled, sel).toBe(true);
            expect(el!.getAttribute('title'), sel).toBe(t('settings.provider.lockedHint'));
        }
        // The model row's own fields are dead too.
        expect((container.querySelector('input.model-input') as HTMLInputElement).disabled).toBe(true);
        fireEvent.click(container.querySelector('.btn-expand-model')!);
        await waitFor(() => expect(input(container, '#model-input-price-0-0')).toBeTruthy());
        expect((input(container, '#model-input-price-0-0') as HTMLInputElement).disabled).toBe(true);
        expect((input(container, '#model-input-price-0-0') as HTMLInputElement).getAttribute('aria-describedby')).toBe(NOTICE_ID);
    });

    it('offers no add, no remove and no reorder', () => {
        const { container } = renderCard(draft(), true);

        expect(container.querySelector('.btn-remove-provider')).toBeNull();
        expect(container.querySelector('.btn-drag-handle')).toBeNull();
        expect(container.querySelector('.btn-add-model')).toBeNull();
        expect(container.querySelector('.btn-remove-model')).toBeNull();
    });

    // The baseline that makes the four assertions above mean the lock rather than a broken card.
    it('leaves every one of them writable when no file is in force', () => {
        const { container } = renderCard(draft(), false);

        for (const id of EVERY_INPUT) {
            expect(input(container, id)!.disabled, id).toBe(false);
        }
        expect((container.querySelector('.btn-fetch') as HTMLButtonElement).disabled).toBe(false);
        expect((container.querySelector('.btn-test') as HTMLButtonElement).disabled).toBe(false);
        expect((container.querySelector('input.model-input') as HTMLInputElement).disabled).toBe(false);
        expect(container.querySelector('.btn-remove-provider')).toBeTruthy();
        expect(container.querySelector('.btn-drag-handle')).toBeTruthy();
        expect(container.querySelector('.btn-add-model')).toBeTruthy();
        expect(container.querySelector('.btn-remove-model')).toBeTruthy();
    });
});
