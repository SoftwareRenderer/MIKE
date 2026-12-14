<script lang="ts">
    import { onDestroy } from 'svelte';
    import { dialogStore } from '$lib/stores';
    import BaseModal from '../BaseModal.svelte';
    import Spinner from '$lib/components/Spinner.svelte';
    import Icon from '$lib/components/Icon.svelte';
    import refreshIcon from '$lib/assets/icons/refresh.svg?raw';
    import { t } from '$lib/i18n';
    import { streamCommitPreview } from '$lib/api/tasks';
    import { isAborted } from '$lib/api/helpers';

    let open = $state(false);
    let streaming = $state(false);
    let message = $state('');
    let editedMessage = $state('');
    // A label the caller gave stays raw: only the absence of one is copy, and resolving it in a derived is
    // what lets a locale switch re-label an already-open dialog.
    let confirmOverride = $state<string | null>(null);
    let cancelOverride = $state<string | null>(null);
    let authorName = $state('');
    let authorEmail = $state('');
    let mergeTarget = $state('');
    let publish = $state(false);
    // The click means commit, the hand-off of the branch and Done, and a merge conflict only interrupts it
    // (docs/commit-and-done.md), so this label keeps saying "and move to Done", never "cancel". The verb is
    // the project's answer, and the preview stream replaces it with the server's own.
    let confirmText = $derived(
        confirmOverride
            ?? (publish
                ? t('chat.review.pushBranchAndDone')
                : t('chat.review.mergeIntoAndDone', { branch: mergeTarget })),
    );
    let cancelText = $derived(cancelOverride ?? t('app.cancel'));
    // The task this dialog streams its message for. The regenerate click asks the model from these
    // after the request leaves the slot. A commit with no task has no message to generate.
    let projectId = $state('');
    let taskId = $state('');
    let promptProgress = $state(0);
    let resolveFn: ((value: string | null) => void) | null = $state(null);
    let textareaRef: HTMLTextAreaElement | null = $state(null);
    let abortController: AbortController | null = null;
    // The ref survives effect re-runs and guards against a duplicate stream request.
    const streamState = { count: 0 };

    function dismiss(value: string | null) {
        open = false;
        streaming = false;
        streamState.count = 0;
        if (abortController) {
            abortController.abort();
            abortController = null;
        }
        if (resolveFn) {
            resolveFn(value);
            resolveFn = null;
        }
        dialogStore.commitDialogSlot.clear();
    }

    function handleConfirm() {
        dismiss(editedMessage.trim() || null);
    }

    function handleCancel() {
        dismiss(null);
    }

    function handleKeydown(e: KeyboardEvent) {
        if (!open) return;
        if (e.key === 'Enter' && e.ctrlKey) {
            e.preventDefault();
            handleConfirm();
        }
    }

    let canRegenerate = $derived(!streaming && projectId !== '' && taskId !== '');

    function handleRegenerate() {
        if (!canRegenerate) return;
        // An un-aborted stream keeps writing into the field the new one fills.
        if (abortController) {
            abortController.abort();
            abortController = null;
        }
        startPreview(projectId, taskId);
    }

    function handleMessageChange() {
        editedMessage = message;
        // Typing cancels the running generation.
        if (streaming && abortController) {
            abortController.abort();
            abortController = null;
            streaming = false;
        }
    }

    // startPreview draws the stream. Framing, the request and the frame payloads are the API layer's; this
    // only decides what each event does to the dialog.
    async function startPreview(projectId: string, taskId: string) {
        abortController = new AbortController();
        streaming = true;
        message = '';
        editedMessage = '';
        promptProgress = 0;

        try {
            for await (const frame of streamCommitPreview(projectId, taskId, abortController.signal)) {
                switch (frame.event) {
                    case 'metadata': {
                        authorName = frame.authorName;
                        authorEmail = frame.authorEmail;
                        mergeTarget = frame.mergeTarget;
                        publish = frame.publish;
                        break;
                    }
                    case 'token': {
                        message += frame.content;
                        editedMessage = message;
                        setTimeout(() => {
                            if (textareaRef) {
                                textareaRef.scrollTop = textareaRef.scrollHeight;
                            }
                        }, 0);
                        break;
                    }
                    case 'prompt_progress': {
                        promptProgress = frame.percent;
                        break;
                    }
                    case 'done': {
                        message = frame.content || message;
                        editedMessage = message;
                        streaming = false;
                        break;
                    }
                    case 'error': {
                        console.error('Commit preview error:', frame.error);
                        streaming = false;
                        break;
                    }
                }
            }
        } catch (e) {
            if (isAborted(e)) {
                // The person cancelled, so no error is shown.
                return;
            }
            console.error('Commit preview stream failed:', e);
            streaming = false;
        } finally {
            abortController = null;
        }
    }

    // Component-scoped — the dialog store hands out the pending dialog; the abort belongs to the dialog.
    $effect(() => {
        const value = dialogStore.commitDialogSlot.pending;
        if (value) {
            // Initialization happens on the first run only; a re-run would wipe the streamed tokens.
            if (streamState.count === 0) {
                projectId = value.projectId || '';
                taskId = value.taskId || '';
                message = value.message || '';
                editedMessage = value.message || '';
                confirmOverride = value.confirmText ?? null;
                cancelOverride = value.cancelText ?? null;
                authorName = value.authorName || '';
                authorEmail = value.authorEmail || '';
                mergeTarget = value.mergeTarget || '';
                publish = value.publish ?? false;
                promptProgress = value.promptProgress || 0;
                streaming = value.streaming ?? false;
                resolveFn = value._resolve ?? null;
                open = true;

                if (value.projectId && value.taskId && !value.message) {
                    streamState.count++;
                    startPreview(value.projectId, value.taskId);
                }

                if (!streaming) {
                    setTimeout(() => {
                        textareaRef?.focus();
                    }, 100);
                }
            }

            // The abort belongs to the dialog closing, not to an effect re-run.
            return () => {
                if (dialogStore.commitDialogSlot.pending === null && abortController) {
                    abortController.abort();
                    abortController = null;
                }
            };
        }
    });

    // Component-scoped — Escape is answered wherever focus is.
    $effect(() => {
        window.addEventListener('keydown', handleKeydown);
        return () => window.removeEventListener('keydown', handleKeydown);
    });

    onDestroy(() => {
        if (abortController) {
            abortController.abort();
        }
    });

    let placeholderText = $derived(streaming ? t('chat.commit.generating') : t('chat.commit.placeholder'));

    $effect(() => {
        if (open && !streaming && message) {
            setTimeout(() => {
                textareaRef?.focus();
            }, 100);
        }
    });
</script>

{#if open}
    {#snippet footer()}
        <button type="button" class="btn" onclick={handleCancel}>{cancelText}</button>
        <button
            type="button"
            class="btn btn-primary"
            onclick={handleConfirm}
            disabled={!editedMessage.trim() || streaming}
        >
            {confirmText}
        </button>
    {/snippet}

    <BaseModal title={t('chat.commit.title')} width="560px" modalClass="commit-dialog" overlayClass="commit-dialog-overlay" footer={footer} onClose={handleCancel}>
        <p id="commit-dialog-desc" class="sr-only">
            {t('chat.commit.desc')}
        </p>

        <textarea
            bind:this={textareaRef}
            bind:value={message}
            oninput={handleMessageChange}
            class="commit-textarea"
            rows="7"
            placeholder={placeholderText}
            aria-label={t('chat.commit.messageAria')}
        ></textarea>

        {#if streaming}
            <div class="commit-progress" role="status" aria-busy={streaming}>
                <Spinner size={14} decorative />
                {#if promptProgress > 0 && promptProgress < 100}
                    <span class="progress-text">{t('chat.commit.promptProgress', { percent: promptProgress })}</span>
                {:else}
                    <span class="progress-text">{t('chat.commit.generatingShort')}</span>
                {/if}
            </div>
        {:else if canRegenerate}
            <div class="commit-tools">
                <button
                    type="button"
                    class="regenerate-btn"
                    onclick={handleRegenerate}
                    aria-label={t('chat.commit.regenerate')}
                    title={t('chat.commit.regenerate')}
                >
                    <Icon src={refreshIcon} width={14} height={14} />
                </button>
            </div>
        {/if}

        {#if authorName || authorEmail}
            <div class="commit-meta">
                {t('chat.commit.committingAs')} {authorName}{authorEmail ? ` <${authorEmail}>` : ''}
            </div>
        {/if}
        {#if mergeTarget}
            <div class="commit-meta">
                {publish ? t('chat.commit.pushBranch') : t('chat.commit.mergeInto')} <code>{mergeTarget}</code>
            </div>
        {/if}
    </BaseModal>
{/if}

<style>

    :global(.overlay.commit-dialog-overlay) {
        animation: fade-in var(--dur-base) ease-out;
    }
    :global(.modal.commit-dialog) {
        animation: scale-in var(--dur-base) ease-out;
    }

    .commit-textarea {
        width: 100%;
        padding: 10px 12px;
        border-radius: var(--radius-sm);
        border: 1px solid var(--color-border);
        background: var(--color-surface-0);
        color: var(--color-text-primary);
        font-size: var(--text-sm);
        font-family: inherit;
        line-height: 1.5;
        resize: vertical;
        outline: none;
        transition: border-color var(--dur-base);
        box-sizing: border-box;
    }

    .commit-textarea:focus {
        border-color: var(--color-accent);
        box-shadow: var(--focus-halo);
    }

    .commit-textarea::placeholder {
        color: var(--color-text-tertiary);
    }

    .commit-progress {
        display: flex;
        align-items: center;
        gap: 8px;
        margin-top: 10px;
        color: var(--color-text-secondary);
        font-size: var(--text-xs);
    }

    .progress-text {
        flex: 1;
    }

    .commit-tools {
        display: flex;
        align-items: center;
        gap: 8px;
        margin-top: 10px;
    }

    .regenerate-btn {
        display: flex;
        align-items: center;
        justify-content: center;
        min-width: 28px;
        min-height: 28px;
        padding: 4px 6px;
        border: none;
        border-radius: var(--radius-sm);
        background: none;
        color: var(--color-text-tertiary);
        cursor: pointer;
        transition: background var(--dur-base) ease, color var(--dur-base) ease;
    }

    .regenerate-btn:hover {
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }

    .regenerate-btn:focus-visible {
        outline: none;
        box-shadow: var(--focus-halo);
    }

    /* On a phone the dialog is full-width, and this control is a thumb target. */
    @media (max-width: 768px) {
        .regenerate-btn {
            min-width: 44px;
            min-height: 44px;
        }
    }

    .commit-meta {
        margin-top: 10px;
        font-size: var(--text-xs);
        color: var(--color-text-secondary);
    }

    .commit-meta code {
        background: var(--color-surface-2);
        padding: 1px 5px;
        border-radius: var(--radius-sm);
        font-family: var(--font-mono);
        font-size: var(--text-xs);
    }
</style>
