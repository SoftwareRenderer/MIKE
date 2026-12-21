import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, cleanup, fireEvent, waitFor } from '@testing-library/svelte';
import QueueIndicator from '$lib/components/Chat/QueueIndicator.svelte';
import { prioritizeTask } from '$lib/api';
import { t } from '$lib/i18n';

vi.mock('$lib/api', async (importOriginal) => ({
    ...(await importOriginal<typeof import('$lib/api')>()),
    prioritizeTask: vi.fn(async () => false),
}));

// Each render lands in document.body, and the queries a render hands back search that whole element.
afterEach(cleanup);

beforeEach(() => {
    vi.mocked(prioritizeTask).mockReset();
    vi.mocked(prioritizeTask).mockResolvedValue(false);
});

// One line, several possible reasons, most specific wins — and {seconds} comes out filled in.

const base = {
    showWait: true,
    queuePosition: 0,
    queueEstimatedWait: 0,
    promptProgress: 0,
    retryCount: 0,
    retryError: '',
    isAgentSelected: () => false,
    onBusyReveal: vi.fn(),
};

function text(props: Record<string, unknown> = {}): string {
    const { container } = render(QueueIndicator, { ...base, ...props });
    return container.textContent ?? '';
}

/** What the band says. A laid-out row with nothing to report is an empty box, not a line. Layout itself is
 *  measured in the e2e lane — jsdom resolves no stylesheet. */
function said(container: HTMLElement): string[] {
    return Array.from(container.querySelectorAll<HTMLElement>('.awaiting-llm'))
        .map(el => (el.textContent ?? '').trim())
        .filter(line => line !== '');
}

describe('QueueIndicator lock wait', () => {
    it('says the task itself is still working, with the elapsed time filled in', () => {
        const shown = text({ lockWait: { domain: 'worktree', seconds: 12 } });
        expect(shown).toContain(t('chat.queue.lockWorktree', { seconds: 12 }));
        expect(shown).not.toContain('{seconds}');
    });

    it('says a git operation holds the project when the stash lock is the one held', () => {
        const shown = text({ lockWait: { domain: 'stash', seconds: 6 } });
        expect(shown).toContain(t('chat.queue.lockStash', { seconds: 6 }));
    });

    it('still names a wait for a domain it has never seen', () => {
        const shown = text({ lockWait: { domain: 'refs', seconds: 4 } });
        expect(shown).toContain(t('chat.queue.lockOther', { seconds: 4 }));
        // The domain's own name never reaches the reader: it is a lock table's key.
        expect(shown).not.toContain('refs');
    });

    it('names which kind of provider quietness it is, because they need different sentences', () => {
        const prefill = text({ lockWait: { domain: 'model', seconds: 41, phase: 'first_token' } });
        expect(prefill).toContain(t('chat.queue.modelPrompt', { seconds: 41 }));

        const midAnswer = text({ lockWait: { domain: 'model', seconds: 76, phase: 'mid_response' } });
        expect(midAnswer).toContain(t('chat.queue.modelQuiet', { seconds: 76 }));
        expect(midAnswer).not.toContain('busy');
    });

    // The control: a provider frame without a phase says the generic thing rather than guessing.
    it('falls back to the generic wait when a model frame carries no phase', () => {
        const shown = text({ lockWait: { domain: 'model', seconds: 9 } });
        expect(shown).toContain(t('chat.queue.lockOther', { seconds: 9 }));
    });

    it('outranks the queue position, which is the vaguer of the two answers', () => {
        const shown = text({ lockWait: { domain: 'worktree', seconds: 12 }, queuePosition: 3, queueEstimatedWait: 40 });
        expect(shown).toContain(t('chat.queue.lockWorktree', { seconds: 12 }));
        expect(shown).not.toMatch(/position/);
    });

    // The control: with no lock wait, no queue wording appears at all.
    it('falls back to the awaiting line when nothing is held against the user', () => {
        const shown = text();
        expect(shown).toContain('Awaiting');
        expect(shown).not.toContain('busy');
    });
});

describe('QueueIndicator compaction line', () => {
    it('names the compaction rather than a bare wait for the provider', () => {
        const { container } = render(QueueIndicator, { ...base, summarizing: true });
        expect(said(container)).toEqual([t('chat.queue.compressing')]);
    });

    it('outranks the queue position, the retry and the prompt progress, which each report a different request', () => {
        const queued = text({ summarizing: true, queuePosition: 3, queueEstimatedWait: 45 });
        expect(queued).toContain(t('chat.queue.compressing'));
        expect(queued).not.toMatch(/position/);

        const retrying = text({ summarizing: true, retryCount: 1, retryError: 'EOF' });
        expect(retrying).toContain(t('chat.queue.compressing'));
        expect(retrying).not.toContain('EOF');

        const processing = text({ summarizing: true, promptProgress: 45 });
        expect(processing).toContain(t('chat.queue.compressing'));
        expect(processing).not.toContain('45');
    });

    it('keeps the lock-wait sentence over the compaction sentence', () => {
        const shown = text({ summarizing: true, lockWait: { domain: 'worktree', seconds: 12 } });
        expect(shown).toContain(t('chat.queue.lockWorktree', { seconds: 12 }));
        expect(shown).not.toContain(t('chat.queue.compressing'));
    });
});

// The button that asks to go first. Whether the wait is the one this offers is decided upstream
// (`$lib/utils/queue-priority.ts`); what lives here is that it shows only when told to, and what its
// answer looks like while the request is out, after a yes, and after a no.
describe('QueueIndicator busy line', () => {
    const busy = { toolCalls: [], reasoningChars: 4000, content: '', waiting: false, waitedSince: null };

    it('says nothing when neither a wait nor a busy run is due', () => {
        const { container } = render(QueueIndicator, { ...base, showWait: false, busy: null });
        expect(said(container)).toEqual([]);
        // The empty row is not a control: nothing to tab into and nothing to announce.
        expect(container.querySelector('.awaiting-llm button, .awaiting-llm .spinner')).toBeNull();
    });

    it('reveals the run when the busy row is pressed', async () => {
        const onBusyReveal = vi.fn();
        const { container } = render(QueueIndicator, { ...base, showWait: false, busy, onBusyReveal });
        const row = container.querySelector('.awaiting-llm button.busy-reveal') as HTMLButtonElement;
        expect(row.textContent).toContain(t('chat.fold.processing'));

        await fireEvent.click(row);
        expect(onBusyReveal).toHaveBeenCalledTimes(1);
    });

    it('puts the wait and the run in the one row when both are due', () => {
        const { container } = render(QueueIndicator, { ...base, lockWait: { domain: 'worktree', seconds: 12 }, busy });
        const lines = said(container);
        expect(lines).toHaveLength(1);
        // The order the reader takes them in: why the turn is held, then that it works.
        const held = t('chat.queue.lockWorktree', { seconds: 12 });
        const working = t('chat.fold.processing');
        expect(lines[0].indexOf(held)).toBeLessThan(lines[0].indexOf(working));
        expect(lines[0]).toContain(held);
        expect(lines[0]).toContain(working);
    });

    // The other state the row reports: the run stopped generating and waits on a tool of its own.
    it('says the run waits for its tool calls, timed from the oldest open one', () => {
        const { container } = render(QueueIndicator, { ...base, showWait: false, busy: { ...busy, waiting: true, waitedSince: Date.now() - 65_000 } });
        const lines = said(container);
        expect(lines).toHaveLength(1);
        expect(lines[0]).toContain(t('chat.fold.waitingForTools'));
        expect(lines[0]).toContain('1m 5s');
        // The rate prices arriving text, and none arrives while a tool runs.
        expect(lines[0]).not.toContain('tok/s');
        expect(container.querySelector('.awaiting-llm .spinner')).toBeTruthy();
    });

    it('keeps the tool sentence off the producing row', () => {
        const { container } = render(QueueIndicator, { ...base, showWait: false, busy });
        expect(container.textContent).toContain(t('chat.fold.processing'));
        expect(container.textContent).not.toContain(t('chat.fold.waitingForTools'));
    });
});

describe('QueueIndicator prioritize button', () => {
    const queued = { queuePosition: 3, queueEstimatedWait: 20, canPrioritize: true, projectId: 'p1', taskId: 't1' };
    const LABEL = 'Prioritize this task';

    it('sits beside the position when the wait is a slot wait', () => {
        const { getByRole } = render(QueueIndicator, { ...base, ...queued });
        expect(getByRole('button', { name: LABEL })).toBeTruthy();
    });

    it('is not there when the wait is not a slot wait', () => {
        const { queryByRole } = render(QueueIndicator, { ...base, ...queued, canPrioritize: false });
        expect(queryByRole('button')).toBeNull();
    });

    it('needs the task it would speak for', () => {
        const noIds = render(QueueIndicator, { ...base, ...queued, projectId: '', taskId: '' });
        expect(noIds.queryByRole('button')).toBeNull();
    });

    it('says what the server answered and keeps saying the position it moved', async () => {
        vi.mocked(prioritizeTask).mockResolvedValueOnce(true);
        const { container, getByRole } = render(QueueIndicator, { ...base, ...queued });

        fireEvent.click(getByRole('button', { name: LABEL }));

        await waitFor(() => expect(container.textContent).toContain(t('chat.queue.prioritized')));
        expect(container.textContent).toContain('position 3');
        expect(container.querySelector('button')).toBeNull();
    });

    it('leaves the button standing when the server says the task is not waiting for a slot', async () => {
        vi.mocked(prioritizeTask).mockResolvedValueOnce(false);
        const { container, getByRole } = render(QueueIndicator, { ...base, ...queued });

        fireEvent.click(getByRole('button', { name: LABEL }));
        await waitFor(() => expect(prioritizeTask).toHaveBeenCalledWith('p1', 't1'));

        expect(container.textContent).not.toContain(t('chat.queue.prioritized'));
        expect(getByRole('button', { name: LABEL })).toBeTruthy();
    });

    it('leaves the button standing when the call itself fails', async () => {
        vi.mocked(prioritizeTask).mockRejectedValueOnce(new Error('offline'));
        const { container, getByRole } = render(QueueIndicator, { ...base, ...queued });

        fireEvent.click(getByRole('button', { name: LABEL }));
        await waitFor(() => expect(prioritizeTask).toHaveBeenCalled());

        expect(container.textContent).not.toContain(t('chat.queue.prioritized'));
        expect(getByRole('button', { name: LABEL })).toBeTruthy();
    });

    it('is offered again for the next wait, because the answer belongs to one wait', async () => {
        vi.mocked(prioritizeTask).mockResolvedValueOnce(true);
        const { container, getByRole, rerender } = render(QueueIndicator, { ...base, ...queued });

        fireEvent.click(getByRole('button', { name: LABEL }));
        await waitFor(() => expect(container.textContent).toContain(t('chat.queue.prioritized')));

        // The slot arrived, then a later turn queued this task again.
        await rerender({ ...base, ...queued, queuePosition: 0 });
        await rerender({ ...base, ...queued, queuePosition: 2 });

        expect(getByRole('button', { name: LABEL })).toBeTruthy();
    });
});
