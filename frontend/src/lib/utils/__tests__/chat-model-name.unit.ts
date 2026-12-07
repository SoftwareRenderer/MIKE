import { describe, it, expect } from 'vitest';
import { modelNamesToDraw } from '$lib/utils/chat-model-name';

/** row is a conversation row; no stats at all is what a tool-call row or a user row carries. */
function row(modelName?: string) {
    return modelName === undefined ? {} : { stats: { model_name: modelName, prompt_tokens: 1, predicted_tokens: 1 } };
}

describe('modelNamesToDraw', () => {
    it('names nothing while every row names the selected model', () => {
        expect(modelNamesToDraw([row('gpt-a'), row('gpt-a'), row()], 'gpt-a', 'openai.com')).toEqual(new Set());
    });

    it('names every row once one row names a model the selector does not', () => {
        const drawn = modelNamesToDraw([row('gpt-a'), row('gpt-b')], 'gpt-a', 'openai.com');
        expect([...drawn].sort()).toEqual(['gpt-a', 'gpt-b']);
    });

    it('names the row a lone off-selection turn produced, so the row says what the selector does not', () => {
        expect(modelNamesToDraw([row('gpt-b')], 'gpt-a', 'openai.com')).toEqual(new Set(['gpt-b']));
    });

    it('names nothing when no row reported a model', () => {
        expect(modelNamesToDraw([row(), row(), {}], 'gpt-a', 'openai.com')).toEqual(new Set());
    });

    it('counts an agent provider name as the selection, so one compaction does not label every row', () => {
        // The compaction row names its provider; the turns name the model the adapter reported, which is
        // what the selector holds for an agent whose model list is dynamic.
        const rows = [row('claude-sonnet'), row('claude-sonnet'), row('anthropic.com')];
        expect(modelNamesToDraw(rows, 'claude-sonnet', 'anthropic.com')).toEqual(new Set());
    });

    it('names every row when the agent ran a model neither name can be called', () => {
        const rows = [row('claude-haiku'), row('anthropic.com')];
        expect([...modelNamesToDraw(rows, 'claude-sonnet', 'anthropic.com')].sort()).toEqual(['anthropic.com', 'claude-haiku']);
    });

    it('holds one name against a partly-empty selection', () => {
        // Nothing is selected, so a row naming anything names something the selector does not.
        expect(modelNamesToDraw([row('gpt-a')], '', '')).toEqual(new Set(['gpt-a']));
    });
});
