<script lang="ts">
    import type { Snippet } from 'svelte';
    import { t, type MessageKey } from '$lib/i18n';
    import type { LockWait, ToolCallInfo } from '$lib/types';
    import { prioritizeTask } from '$lib/api';
    import { formatQueueWait } from '$lib/utils/queue-wait';
    import Spinner from '$lib/components/Spinner.svelte';
    import TurnWorking from './TurnWorking.svelte';

    interface Props {
        /** showWait says the conversation has a wait of its own to name. The caller owns that gate because it
         *  needs the task's status and execution state. */
        showWait: boolean;
        /** busy is the run `busyRunForFooter()` selects. `waiting` names the state it reports: an open call of
         *  the run is still running, and the row times that wait from `waitedSince`. */
        busy?: { toolCalls: ToolCallInfo[]; reasoningChars: number; content: string; waiting: boolean; waitedSince: number | null } | null;
        /** onBusyReveal opens the run this row reports. */
        onBusyReveal: () => void;
        /** trailing sits at the end of the row. The caller's floats (Jump to latest, the wait for a window read)
         *  come here rather than over the band: in the row they are content the sentences yield to, and never a
         *  lid on a control this band mounts. */
        trailing?: Snippet;
        queuePosition: number;
        queueEstimatedWait: number;
        /** True while the executor is rewriting this task's context. It comes from the task row's
         *  `summarizing` flag: the call that writes the summary streams nothing, so only this flag can name it. */
        summarizing?: boolean;
        promptProgress: number;
        retryCount: number;
        retryError: string;
        isAgentSelected: () => boolean;
        /** Absent means no wait is known. */
        lockWait?: LockWait | null;
        /** True while the wait is for a provider running-task slot — the one queue a click reorders. */
        canPrioritize?: boolean;
        projectId?: string;
        taskId?: string;
    }

    let {
        showWait,
        busy = null,
        onBusyReveal,
        trailing,
        queuePosition,
        queueEstimatedWait,
        summarizing = false,
        promptProgress,
        retryCount,
        retryError,
        isAgentSelected,
        lockWait = null,
        canPrioritize = false,
        projectId = '',
        taskId = '',
    }: Props = $props();

    // The held lock decides the sentence; an unlisted domain still gets one. A quiet provider is
    // keyed by phase as well: waiting for a first token and going silent mid-answer read differently.
    const LOCK_KEYS: Record<string, MessageKey> = {
        worktree: 'chat.queue.lockWorktree',
        stash: 'chat.queue.lockStash',
        'model:first_token': 'chat.queue.modelPrompt',
        'model:mid_response': 'chat.queue.modelQuiet',
    };

    let label = $derived(() => {
        if (lockWait) {
            const key = LOCK_KEYS[`${lockWait.domain}:${lockWait.phase}`] ?? LOCK_KEYS[lockWait.domain] ?? 'chat.queue.lockOther';
            return t(key, { seconds: lockWait.seconds });
        }
        // This sentence outranks the three below: the summary call reports no queue position, no retry and
        // no prompt progress.
        if (summarizing) return t('chat.queue.compressing');
        const target = isAgentSelected() ? t('chat.queue.targetAgent') : t('chat.queue.targetLlm');
        if (queuePosition > 0) {
            return t('chat.queue.position', { target, position: queuePosition, wait: formatQueueWait(queueEstimatedWait) });
        }
        if (retryCount > 0) {
            const errPart = retryError ? t('chat.queue.errorParen', { error: retryError }) : '';
            return t('chat.queue.connectionIssue', { errPart });
        }
        if (promptProgress > 0) {
            return t('chat.queue.promptProgress', { target, percent: promptProgress });
        }
        return t('chat.queue.awaiting', { target });
    });

    let variant = $derived(() => {
        if (retryCount > 0) return 'retry';
        return 'default';
    });

    let asked = $state(false);
    let sending = $state(false);

    // The confirmation is one wait's, not the run's: the position going away means this wait is over, and
    // the next one has to be able to ask again.
    $effect(() => {
        if (queuePosition === 0) asked = false;
    });

    async function prioritize(): Promise<void> {
        // A second click can land before the button has had its `disabled` drawn.
        if (sending) return;
        sending = true;
        try {
            // Only a queue the server found this task in counts as answered. A refused or failed click
            // leaves the button standing: the position this stream reports every second is the feedback.
            asked = await prioritizeTask(projectId, taskId);
        } catch {
            asked = false;
        } finally {
            sending = false;
        }
    }
</script>

<!-- One row, whatever the turn has to say. The wait for the model and the run's own work are never up in the
     same frame, and the one pair that is — a lock wait beside the run's chip — fits: the sentences clip before
     the caller's floats do. The row keeps one height while the band is mounted, per `--chat-status-row-h`, so
     no state of the turn resizes the transcript. -->
<div class="status-band">
    <div class="awaiting-llm" class:retry={variant() === 'retry'}>
        {#if showWait}
            <Spinner size={12} decorative />
            <span class="wait-label" title={label()}>{label()}</span>
            {#if canPrioritize && projectId && taskId}
                {#if asked}
                    <span class="prioritized" role="status">{t('chat.queue.prioritized')}</span>
                {:else}
                    <button type="button" class="prioritize" onclick={prioritize} disabled={sending}>
                        {t('chat.queue.prioritize')}
                    </button>
                {/if}
            {/if}
        {/if}
        {#if busy}
            <button type="button" class="busy-reveal chip-btn" onclick={onBusyReveal} title={t('chat.fold.show')}>
                <TurnWorking toolCalls={busy.toolCalls} reasoningChars={busy.reasoningChars} content={busy.content} waiting={busy.waiting} waitedSince={busy.waitedSince} />
            </button>
        {/if}
        {@render trailing?.()}
    </div>
</div>

<style>
    /* The band's own box: an overlay over the pad the transcript leaves for it, painted by nothing at all — a
       turn's status is not a panel, and the rows carry no surface of their own. */
    .status-band {
        position: absolute;
        left: 0;
        right: 0;
        bottom: 0;
        z-index: var(--z-sticky);
    }
    .awaiting-llm {
        display: flex;
        align-items: center;
        gap: 8px;
        /* The line is `--chat-status-row-h` and it sits on top of the floats' inset, so the band's box reaches
           to the transcript's bottom edge while the Latest button inside it stays the 12px off that edge it is
           at its corner — and its shadow and entry slide land inside this box rather than on its edge. The
           clip stays because it is the height that must hold still, and what has to yield yields itself: the
           sentence and the chip's words take an ellipsis, the controls never shrink. */
        height: calc(var(--chat-status-row-h) + var(--chat-float-inset));
        padding: 0 16px var(--chat-float-inset);
        overflow: hidden;
        background: transparent;
        color: var(--color-text-secondary);
        font-size: var(--text-sm);
    }
    /* The sentence yields to a narrow column; the spinner and the controls do not. */
    .wait-label {
        min-width: 0;
        overflow: hidden;
        white-space: nowrap;
        text-overflow: ellipsis;
    }
    .awaiting-llm.retry {
        color: var(--color-warning);
    }
    /* The chip is `styles/shared.css`'s control. Two of its values are stated here: the type size, because a
       same-element tie with `.chip-btn` is settled by injection order, and the inset, cancelled by its own
       arithmetic (8px padding + 1px border) so this row's text starts where the wait line's starts. */
    .awaiting-llm .busy-reveal {
        display: flex;
        align-items: center;
        gap: 8px;
        /* The chip is the one thing in the band with a surface of its own: it sits over the transcript, and a
           control a reader must read and click cannot be text laid over their rows. */
        background: var(--color-surface-1);
        /* The chip yields its text to a float at the row's end rather than pushing it out. */
        min-width: 0;
        margin-left: -9px;
        font-size: var(--text-sm);
    }
    .prioritize {
        flex-shrink: 0;
        padding: 2px 8px;
        border: 1px solid var(--color-border);
        border-radius: var(--radius-sm);
        background: var(--color-surface-1);
        color: var(--color-text-secondary);
        font-size: var(--text-xs);
        cursor: pointer;
    }
    .prioritize:hover:not(:disabled) {
        border-color: var(--color-accent);
        color: var(--color-text-primary);
    }
    .prioritize:disabled {
        cursor: default;
        opacity: var(--opacity-disabled);
    }
    .prioritized {
        flex-shrink: 0;
        color: var(--color-text-tertiary);
        font-size: var(--text-xs);
    }
</style>
