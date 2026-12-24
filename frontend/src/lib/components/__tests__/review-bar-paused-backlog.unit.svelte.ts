import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup, fireEvent } from '@testing-library/svelte';
import ReviewBar from '../Chat/ReviewBar.svelte';
import { t } from '$lib/i18n';

function renderBar(props: Record<string, unknown> = {}) {
    const onMoveTask = vi.fn();
    const onStartTask = vi.fn().mockResolvedValue(undefined);
    const onResumeTask = vi.fn().mockResolvedValue(undefined);
    const utils = render(ReviewBar, {
        props: {
            taskStatus: 'in_progress',
            taskExecutionState: 'paused',
            showResumeButton: false,
            generating: false,
            showRestartButton: false,
            isStarting: false,
            isCommitting: false,
            hasStagedChanges: false,
            commitTarget: { branch: 'main', publish: false },
            queueStatus: null,
            providers: [],
            selectedModel: '',
            selectedUrl: '',
            selectedReasoningEffort: '',
            onMoveTask,
            onStartTask,
            onResumeTask,
            onCommitAndDone: vi.fn().mockResolvedValue(undefined),
            onMoveToDone: vi.fn().mockResolvedValue(undefined),
            onModelSelect: vi.fn().mockResolvedValue(undefined),
            ...props,
        },
    });
    const bars = () => Array.from(utils.container.querySelectorAll('.chat-review-bar'));
    const moveButton = () =>
        utils.container.querySelector('.move-buttons .btn-move') as HTMLButtonElement | null;
    const resumeButton = () => utils.container.querySelector('.btn-commit-done') as HTMLButtonElement | null;
    return { ...utils, bars, moveButton, resumeButton, onMoveTask, onStartTask, onResumeTask };
}

afterEach(cleanup);

describe('ReviewBar paused bar', () => {
    it('offers Backlog beside Resume for a task paused mid-turn', () => {
        const { bars, moveButton, resumeButton } = renderBar();
        expect(bars()).toHaveLength(1);
        expect(moveButton()?.textContent?.trim()).toBe(t('chat.review.moveToBacklog'));
        expect(resumeButton()?.textContent?.trim()).toBe(t('chat.review.resume'));
    });

    it('sits on the left of the bar, where the move buttons always are', () => {
        const { bars, moveButton } = renderBar();
        const bar = bars()[0];
        expect(bar.firstElementChild).toBe(moveButton()?.parentElement);
    });

    it('uses the resume operation rather than the ordinary start action', async () => {
        const { resumeButton, onStartTask, onResumeTask } = renderBar();
        await fireEvent.click(resumeButton()!);
        expect(onResumeTask).toHaveBeenCalledTimes(1);
        expect(onStartTask).not.toHaveBeenCalled();
    });

    it('asks for the backlog column when clicked', async () => {
        const { moveButton, onMoveTask } = renderBar();
        await fireEvent.click(moveButton()!);
        expect(onMoveTask).toHaveBeenCalledWith('backlog');
    });

    it('offers no move when the host cannot move the task', () => {
        const { moveButton, resumeButton } = renderBar({ onMoveTask: undefined });
        expect(moveButton()).toBeNull();
        expect(resumeButton()).toBeTruthy();
    });

    it('says nothing about backlog while the turn is live', () => {
        const { bars } = renderBar({ taskExecutionState: 'running' });
        expect(bars()).toHaveLength(0);
    });

    // A fork stops the run it branches from, so mid-handoff that stop is not a question waiting to start.
    it('says nothing while the click that asked the question is still working', () => {
        expect(renderBar({ startingTurn: true }).bars()).toHaveLength(0);
    });

    // A Stop records the row as paused while the cancelled call is still sending.
    it('says nothing while text from the turn is still arriving', async () => {
        const { bars, rerender } = renderBar({ generating: true });
        expect(bars()).toHaveLength(0);
        // The guard must not stick off once the stream ends.
        await rerender({ generating: false });
        expect(bars()).toHaveLength(1);
    });

    // The panel asks a state question, so it reads the value handed in — which is the task's own
    // `execution_state` by the time it arrives (docs/reconnection.md → The row decides, not the board's
    // copy). A column is not this question: a stopped task stays In Progress and moves only its state.
    it('follows the state it is handed, whatever column the task is filed under', () => {
        expect(renderBar({ taskStatus: 'in_progress', taskExecutionState: 'paused' }).resumeButton()).toBeTruthy();
        expect(renderBar({ taskStatus: 'in_progress', taskExecutionState: 'running' }).resumeButton()).toBeNull();
        // The column answers nothing here: a stopped task stays In Progress and moves only its state, and a
        // bar built from `taskStatus` shows Resume to a running task or hides it from a paused one.
        expect(renderBar({ taskStatus: 'backlog', taskExecutionState: 'paused' }).resumeButton()).toBeTruthy();
    });
});
