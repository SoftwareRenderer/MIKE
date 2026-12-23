import { afterEach, describe, expect, it } from 'vitest';
import { cleanup, fireEvent, render, waitFor } from '@testing-library/svelte';

import ModelList from '$lib/components/ConfigModal/ModelList.svelte';
import { emptySampling, samplingPayload, type ModelEntry } from '$lib/components/ConfigModal/drafts';

afterEach(cleanup);

function model(): ModelEntry {
    return {
        name: 'model-a',
        readonly: false,
        reasoning_effort: 'default',
        context_window: null,
        input_price: null,
        output_price: null,
        cache_read_price: null,
        cache_write_price: null,
        power_consumption_w: null,
        sampling: emptySampling(),
    };
}

async function type(input: HTMLInputElement, text: string) {
    for (const character of text) {
        const value = input.value + character;
        await fireEvent.input(input, { target: { value } });
    }
}

describe('Settings model sampling inputs', () => {
    it('accepts a leading-decimal min_p value typed one character at a time', async () => {
        const models = [model()];
        const { container } = render(ModelList, {
            props: {
                models,
                onAdd: () => {},
                onRemove: () => {},
                index: 0,
            },
        });

        await fireEvent.click(container.querySelector('.btn-expand-model')!);
        await waitFor(() => expect(container.querySelector('#model-sampler-min_p-0-0')).toBeTruthy());
        const input = container.querySelector('#model-sampler-min_p-0-0') as HTMLInputElement;

        await type(input, '.005');
        await fireEvent.change(input);

        expect(models[0].sampling.min_p).toBe(0.005);
        expect(samplingPayload(models[0].sampling)).toEqual({ min_p: 0.005 });
    });
});
