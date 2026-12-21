import { transcriptStream } from './chat-entries-stream';
import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

// This suite reads what ChatEntries itself owns, so its message-bubble sub-components are stubbed.
vi.mock('$lib/components/Chat/ChatMessage.svelte', () => ({ default: () => '<div class="mock-chat-message"></div>' }));
vi.mock('$lib/components/Chat/CheckpointDivider.svelte', () => ({ default: () => '<div class="mock-checkpoint-divider"></div>' }));
// QueueIndicator is not stubbed: its own suite below renders it directly.
vi.mock('$lib/constants', () => ({ SCROLL_BOTTOM_THRESHOLD: 100 }));

// ToolCall's asset/icon imports are stubbed the way tool-call.unit.svelte.ts stubs them.
vi.mock('$lib/components/Icon.svelte', () => ({ default: () => '' }));
vi.mock('$lib/assets/icons/shield-green.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/shield-off.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/zap.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/file-text.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/search.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/edit.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/check-circle.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/question.svg?raw', () => ({ default: '' }));
// No `marked` or `dompurify` mock here: an identity `sanitize` mock is how a sink that stopped
// sanitizing stayed invisible, and neither component imports those modules (markdown goes through
// `$lib/utils/sanitize`). What the sinks render is pinned in `chat-sink-sanitization.unit.svelte.ts`.
vi.mock('$lib/utils/diff-parser', () => ({ buildModifiedSegments: () => ({ oldSegments: [], newSegments: [] }) }));
vi.mock('$lib/api', () => ({ getTaskMessageFull: vi.fn() }));

import MessageStats from '$lib/components/Chat/MessageStats.svelte';
import MessageActions from '$lib/components/Chat/MessageActions.svelte';
import QueueIndicator from '$lib/components/Chat/QueueIndicator.svelte';
import ContextUsage from '$lib/components/Chat/ContextUsage.svelte';
import ChatEntries from '$lib/components/Chat/ChatEntries.svelte';
import ToolCall from '$lib/components/Chat/ToolCall.svelte';
import ModelSelector from '$lib/components/Chat/ModelSelector.svelte';
import ChangeModelModal from '$lib/components/ChangeModelModal.svelte';
import EditForm from '$lib/components/Chat/EditForm.svelte';
import { createChatFollow } from '$lib/composables/use-chat-follow.svelte';
import { formatQueueWait } from '$lib/utils/queue-wait';
import { t } from '$lib/i18n';

/**
 * How the chat's rows compose what the catalog owns — which key feeds which row, which arm a count
 * selects, and which numbers survive the trip through a formatter.
 *
 * No expectation names the English words: `copy-literals.py` fails the build when one does, because
 * such an expectation is a second copy of `en.ts` that every rewording has to be edited in step
 * with. Composing the expectation from `t()` and the same helpers the component uses keeps the claim
 * — *this row is built from these pieces, in this shape* — while letting the words be words. The
 * tool card's own composites (`Preparing: {path}`, `Wrote {bytes} to:`) are held in
 * `tool-call.unit.svelte.ts`.
 */

afterEach(cleanup);

describe('MessageStats — the one name the row prints', () => {
    it('prints the model name alone — no token count, no elapsed time', () => {
        const { container } = render(MessageStats, { props: { name: 'gpt-test' } });
        expect(container.querySelector('.stats-model-name')?.textContent).toBe('gpt-test');
        expect(container.textContent).toBe('gpt-test');
    });
});

describe('MessageActions — the actions each row offers', () => {
    it('gives the user row exactly copy, fork and delete, in that order', () => {
        const { container } = render(MessageActions, {
            props: { variant: 'user', timestampDisplay: '', onCopy: () => {}, onFork: () => {}, onDelete: () => {} },
        });
        const buttons = [...container.querySelectorAll('button')];
        expect(buttons.map(b => b.getAttribute('aria-label'))).toEqual([
            t('chat.actions.copy'), t('chat.actions.forkAria'), t('chat.actions.delete'),
        ]);
        // The fork's tooltip names both things it does, and is deliberately not its aria-label.
        expect(buttons.map(b => b.getAttribute('title'))).toEqual([
            t('chat.actions.copy'), t('chat.actions.forkTitle'), t('chat.actions.delete'),
        ]);
    });

    it('offers the assistant row a regenerate action', () => {
        const { container } = render(MessageActions, {
            props: { variant: 'assistant', hasContent: true, isStreaming: false, isOptimistic: false, onRegenerate: () => {}, onDelete: () => {} },
        });
        const regen = container.querySelector(`button[aria-label="${t('chat.actions.regenerate')}"]`);
        expect(regen?.getAttribute('title')).toBe(t('chat.actions.regenerate'));
    });
});

describe('QueueIndicator — the awaiting line', () => {
    const props = { showWait: true, promptProgress: 0, retryCount: 0, retryError: '', queueEstimatedWait: 0, isAgentSelected: () => false, onBusyReveal: vi.fn() };
    // The line lives in its own span next to the spinner; reading it beats trimming markup
    // whitespace out of the whole container.
    const line = (container: HTMLElement) =>
        container.querySelector('.awaiting-llm > span:not(.spinner)')?.textContent;

    it('composes position, wait and target into one message', () => {
        const { container } = render(QueueIndicator, { props: { ...props, queuePosition: 3, queueEstimatedWait: 45 } });
        expect(line(container)).toBe(t('chat.queue.position', {
            target: t('chat.queue.targetLlm'), position: 3, wait: formatQueueWait(45),
        }));
    });

    it('measures a wait over a minute in minutes', () => {
        const { container } = render(QueueIndicator, { props: { ...props, queuePosition: 4, queueEstimatedWait: 180 } });
        expect(line(container)).toContain(formatQueueWait(180));
        // The minutes arm, not the seconds one: 180 s is a count of 3, never of 180.
        expect(formatQueueWait(180)).toBe(t('chat.queue.waitMinutes', { count: 3 }));
        expect(formatQueueWait(180)).not.toBe(t('chat.queue.waitSeconds', { count: 180 }));
    });

    it('names the agent as the target in the bare awaiting form', () => {
        const { container } = render(QueueIndicator, { props: { ...props, queuePosition: 0, isAgentSelected: () => true } });
        expect(line(container)).toBe(t('chat.queue.awaiting', { target: t('chat.queue.targetAgent') }));
        // A bare wait says nothing about position or wait when it has neither.
        expect(line(container)).not.toContain('3');
    });

    it('names only the prompt while the provider processes it', () => {
        const { container } = render(QueueIndicator, { props: { ...props, queuePosition: 0, promptProgress: 45 } });
        expect(line(container)).toBe(t('chat.queue.promptProgress', { target: t('chat.queue.targetLlm'), percent: 45 }));
    });

    it('keeps the retry line when only an error is known', () => {
        const { container } = render(QueueIndicator, {
            props: { ...props, queuePosition: 0, retryCount: 1, retryError: 'EOF' },
        });
        expect(line(container)).toBe(t('chat.queue.connectionIssue', {
            errPart: t('chat.queue.errorParen', { error: 'EOF' }),
        }));
        // The provider's own words reach the line verbatim; they are not catalog text.
        expect(line(container)).toContain('EOF');
    });
});

describe('ContextUsage — donut tooltip', () => {
    it('reports both token counts, the percentage, and the summarize affordance', () => {
        const { container } = render(ContextUsage, { props: { used: 12000, limit: 32000, sessionCost: 0.0002, onSummarize: () => {} } });
        const btn = container.querySelector('.context-usage');
        // The claim is the arithmetic reaching the label: compacted counts and a rounded percentage.
        expect(btn?.getAttribute('aria-label')).toContain('12.0K');
        expect(btn?.getAttribute('aria-label')).toContain('32.0K');
        expect(btn?.getAttribute('aria-label')).toContain('38%');
        expect(btn?.getAttribute('title')).toBe(
            t('chat.context.usage', { used: '12.0K', limit: '32.0K', percent: 38 }) + t('chat.context.clickToSummarize'));
        expect(container.querySelector('.cost-badge')?.getAttribute('title')).toBe(t('chat.context.sessionCost'));
    });

    it('drops the limit and the hint when there is nothing to summarize', () => {
        const { container } = render(ContextUsage, { props: { used: 900, limit: 0, sessionCost: 0 } });
        expect(container.querySelector('.context-usage')?.getAttribute('aria-label'))
            .toBe(t('chat.context.usedTokens', { used: '900' }));
    });
});

describe('ChatEntries — list chrome', () => {
    const baseProps = {
        entries: [] as never[], entryMetas: [], lastEntryIdx: -1, threads: [],
        stream: transcriptStream(),
        isAgentSelected: () => false, taskStatus: 'backlog', taskExecutionState: '',
        projectId: 'p', taskId: 't', onDismissError: vi.fn(), onThreadSwitch: vi.fn(),
        onMsgDelete: vi.fn(), onMsgFork: vi.fn(), onMsgSend: vi.fn(), onRegenerate: vi.fn(), onNavigateTask: vi.fn(),
    };

    it('labels the build box and falls back to the merge label', () => {
        const entries = [
            { id: 'b1', role: 'system', content: 't', isStreaming: false, buildLog: { title: 'Building the image', lines: [], done: false } },
            { id: 'm1', role: 'merge_resolution', content: 'merged without a label', isStreaming: false },
        ];
        const { container } = render(ChatEntries, { props: { ...baseProps, entries, follow: createChatFollow() } });
        expect(container.querySelector('.build-box-pending')?.textContent).toBe(t('chat.entries.building'));
        expect(container.querySelector('.build-box-log')?.getAttribute('aria-label')).toBe(t('chat.entries.buildOutput'));
        expect(container.querySelector('.merge-resolution-label')?.textContent).toBe(t('chat.merge.conflictsResolved'));
    });

    it('shows the compaction sentence on the wait line from the row\'s summarizing flag', () => {
        const entries = [{ id: 'a1', role: 'assistant', content: 'working', isStreaming: false, createdAt: new Date().toISOString() }];
        const props = {
            ...baseProps,
            entries,
            entryMetas: [{ cpState: null, cpThread: null, isLastUserMessage: false, isFirstUserMessage: false }],
            follow: createChatFollow(),
            taskStatus: 'in_progress',
            taskExecutionState: 'running',
            turnInFlight: true,
            stream: transcriptStream({ awaitingResponse: true }),
        };

        const waiting = render(ChatEntries, { props: { ...props, summarizing: false } });
        expect(waiting.container.querySelector('.awaiting-llm > span:not(.spinner)')?.textContent)
            .toBe(t('chat.queue.awaiting', { target: t('chat.queue.targetLlm') }));
        cleanup();

        const compacting = render(ChatEntries, { props: { ...props, summarizing: true } });
        expect(compacting.container.querySelector('.awaiting-llm > span:not(.spinner)')?.textContent)
            .toBe(t('chat.queue.compressing'));
    });
});

describe('ToolCall — status and result', () => {
    const baseProps = { expandedArgs: new Set<string>(), editDiffOverrides: {}, onToggleArgs: vi.fn(), onToggleEditDiff: vi.fn() };
    const renderTool = (toolCall: Record<string, unknown>) =>
        render(ToolCall, { props: { ...baseProps, toolCall: { toolId: 'x', toolName: 'bash', args: {}, ...toolCall } } });

    it('declines the plural on one backlog task', () => {
        const one = renderTool({ toolName: 'view_tasks', success: true, result: JSON.stringify([{ id: 'a-b-c', title: 'T' }]) });
        const oneHeader = one.container.querySelector('.view-tasks-header')?.textContent;
        cleanup();
        const many = renderTool({ toolName: 'view_tasks', success: true, result: JSON.stringify([{ id: 'a', title: 'T' }, { id: 'b', title: 'U' }, { id: 'c', title: 'V' }]) });
        const manyHeader = many.container.querySelector('.view-tasks-header')?.textContent;

        // The header counts the rows it was handed, and the count selects the arm — the whole reason
        // this is a plural table and not a branch on `length === 1`.
        expect(oneHeader).toBe(t('chat.tool.backlogTasks', { count: 1 }));
        expect(manyHeader).toBe(t('chat.tool.backlogTasks', { count: 3 }));
        expect(oneHeader).not.toBe(manyHeader);
    });
});

describe('ModelSelector — triggers and model count', () => {
    const providers = [
        { name: 'OpenAI', url: 'https://api.openai.com', api_key: '', models: [{ name: 'gpt-a' }, { name: 'gpt-b' }] },
        { name: 'Local', url: 'http://localhost:8080', api_key: '', models: [{ name: 'llama' }] },
    ] as never[];

    it('labels both triggers, and the model trigger says what it opens', () => {
        const { container } = render(ModelSelector, { props: { providers, currentModel: '', currentUrl: '', onSelect: vi.fn() } });
        const provider = container.querySelector(`button[aria-label="${t('settings.selectProvider')}"]`);
        const model = container.querySelector(`button[aria-label="${t('settings.selectModel')}"]`);
        expect(provider).toBeTruthy();
        expect(model?.getAttribute('title')).toBe(t('settings.selectModel'));
    });

    it('counts models with the plural table', async () => {
        const { container } = render(ModelSelector, { props: { providers, currentModel: '', currentUrl: 'https://api.openai.com', onSelect: vi.fn() } });
        await container.querySelector<HTMLButtonElement>(`button[aria-label="${t('settings.selectProvider')}"]`)?.click();
        await Promise.resolve();
        const counts = [...container.querySelectorAll('.model-count')].map(el => el.textContent);
        expect(counts).toEqual([t('chat.model.count', { count: 2 }), t('chat.model.count', { count: 1 })]);
        expect(counts[0]).not.toBe(counts[1]);
    });
});

describe('ChangeModelModal — task count in the title', () => {
    const props = { providers: [] as never[], config: null, onClose: vi.fn() };

    it('singularizes for one task', () => {
        const { container } = render(ChangeModelModal, { props: { ...props, taskCount: 1, taskTitles: ['one'] } });
        expect(container.textContent).toContain(t('chat.changeModel.title', { count: 1 }));
    });

    it('pluralizes for three tasks', () => {
        const { container } = render(ChangeModelModal, { props: { ...props, taskCount: 3, taskTitles: ['a', 'b', 'c'] } });
        expect(container.textContent).toContain(t('chat.changeModel.title', { count: 3 }));
        // The count is what differs; the two titles must not collapse into one sentence.
        expect(t('chat.changeModel.title', { count: 3 })).not.toBe(t('chat.changeModel.title', { count: 1 }));
        expect(container.textContent).toContain(t('chat.changeModel.noProviders'));
    });
});

describe('EditForm — submit action per context', () => {
    it('offers a new thread when editing a message in the middle of the thread', () => {
        const { container } = render(EditForm, { props: { content: 'hi', isFirstUserMessage: false, isLastUserMessage: false, taskStatus: 'in_progress' } });
        const submit = container.querySelector('.btn-edit-submit');
        expect(submit?.textContent?.trim()).toBe(t('chat.common.newThread'));
        expect(submit?.getAttribute('title')).toBe(t('chat.common.newThread'));
        expect(container.querySelector('.btn-edit-cancel')?.textContent).toBe(t('app.cancel'));
    });

    it('offers a send for the last message and a save for a backlog start', () => {
        const last = render(EditForm, { props: { content: 'hi', isFirstUserMessage: false, isLastUserMessage: true, taskStatus: 'in_progress' } });
        expect(last.container.querySelector('.btn-edit-submit')?.textContent?.trim()).toBe(t('chat.common.send'));
        cleanup();
        const backlog = render(EditForm, { props: { content: 'hi', isFirstUserMessage: true, isLastUserMessage: false, taskStatus: 'backlog' } });
        expect(backlog.container.querySelector('.btn-edit-submit')?.textContent?.trim()).toBe(t('app.save'));
    });
});
