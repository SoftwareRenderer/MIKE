<script lang="ts">
    import { untrack } from 'svelte';
    import type { Provider, Task } from '$lib/types';
    import { AGENT_URL_PREFIX, isAgentProvider } from '$lib/types';
    import { createTask, getTask, enqueueAction, getOfflineStatus, generateId, startTask, isTransientError, getLocalBranches, flushQueueNow, getDroppedActions } from '$lib/api';
    import { appStore, uiStore, dialogStore, removeTaskFromBoard, updateTaskInBoard, appendTaskToBoard } from '$lib/stores';
    import { t } from '$lib/i18n';
    import { imageSrc } from '$lib/utils/attachments';
    import { savePendingCreateFiles, setPendingCreateTaskId, clearPendingCreateFiles, type PendingCreateFile } from '$lib/storage';
    import { useImageAttachments } from '$lib/composables/use-image-attachments.svelte';
    import BaseModal from './BaseModal.svelte';
    import ModelSelector from './Chat/ModelSelector.svelte';
    import FileMentionDropdown from './FileMentionDropdown.svelte';
    import ToggleSwitch from './ToggleSwitch.svelte';
    import ModeSelect from './ModeSelect.svelte';
    import { useFileMention } from '$lib/composables/use-file-mention.svelte';
    import { resolveWorker, getModelName } from '$lib/utils/providers';
    import { subtaskStatusFor, subtaskExecutionStateFor } from '$lib/utils/subtask-status';
    import { applyExploreModeRule } from '$lib/utils/explore-mode';
    import { matchesCreateTaskSubmitKey, effectiveCreateTaskSubmitKey, formatShortcut, shortcutHintsHidden } from '$lib/utils/keyboard';
    import { uiInjector, INJECTION_POINTS } from '$lib/services/ui-injector.svelte';
    import { MODE_DESCRIPTIONS } from '$lib/constants/modes';
    import BranchPicker from './BranchPicker.svelte';

    /**
     * The anchor element where a sandboxed UI extension mounts its iframe: the frame is refreshed on
     * attach and its channels torn down when the anchor leaves the DOM. Reading the point version is what
     * re-renders it when an extension changes.
     */
    function mountCreateTaskFrame() {
        void uiInjector.getPointVersion(INJECTION_POINTS.CREATE_TASK);
        return (el: HTMLElement) => {
            uiInjector.refreshSlot(INJECTION_POINTS.CREATE_TASK, { component: 'CreateTaskModal' }, el);
            return () => uiInjector.teardownSlot(INJECTION_POINTS.CREATE_TASK);
        };
    }

    let { projectId, onClose, onTaskCreated, parentId, currentBranch, initialPrompt = '', lineTask = false, onOpenTask = null }: { projectId: string | undefined; onClose: () => void; onTaskCreated?: () => void; parentId?: string; currentBranch?: string; initialPrompt?: string; lineTask?: boolean; onOpenTask?: ((task: Task) => void) | null } = $props();

    // Set once from the prop, as a gutter line-selection prefill arrives that way.
    const initialPromptValue = () => initialPrompt;
    let prompt = $state(initialPromptValue());
    // The initial prefill is captured in a closure above; the $effect compares the live prop against it to
    // detect a new line selection.
    let lastInitialPrompt = $state(initialPromptValue());
    $effect(() => {
        if (initialPrompt && initialPrompt !== lastInitialPrompt) {
            lastInitialPrompt = initialPrompt;
            prompt = initialPrompt;
            promptTextarea?.setSelectionRange(0, 0);
        }
    });
    let autoCommit = $state(false);
    // Captured at mount: the modal is built fresh on every open, like the line-selection prefill above.
    const initialAutoStart = () => (lineTask ? true : uiStore.createTaskAutoStart);
    let autoStart = $state(initialAutoStart());
    // The scheduler starts a subtask, so a subtask create offers no auto start.
    const showAutoStart = $derived(lineTask || !parentId);

    /** rememberAutoStart stores the board's choice so the next create opens on it. */
    function rememberAutoStart() {
        if (lineTask) return;
        uiStore.createTaskAutoStart = autoStart;
        uiStore.persistCreateTaskAutoStart();
    }

    /** flipAutoStart handles the wrapper's own click and key. The switch stops its click, so it reports
     *  through onChange instead. */
    function flipAutoStart() {
        autoStart = !autoStart;
        rememberAutoStart();
    }

    let operatingMode = $state('act'); // "act", "plan", or "explore"
    let modeChangedByUser = $state(false);
    let autoExploreBase = $state<string | null>(null);
    let autoMerge = $state(false);
    let subtasksAutoMerge = $state(true);
    let loading = $state(false);
    let parentTitle = $state('');
    // Fetched with the parent's title; it decides the column of a new subtask until the server's answer
    // replaces it (see utils/subtask-status).
    let parentStatus = $state<string | undefined>(undefined);
    let attachments = $state.raw<Array<{ mimeType: string; data: string }>>([]);
    let pendingFiles = $state.raw<PendingCreateFile[]>([]);
    let fileInput: HTMLInputElement | null = $state(null);

    let branchDraft = $state('');
    let branches = $state.raw<string[]>([]);

    let promptTextarea: HTMLTextAreaElement | null = $state(null);

    // The @ file mention uses the shared state machine (see use-file-mention.svelte.ts).
    const mention = useFileMention({
        getProjectId: () => projectId,
        getValue: () => prompt,
        setValue: (v) => { prompt = v; },
        getTextarea: () => promptTextarea,
    });

    function handlePromptInput() {
        if (!isAgentSelected) {
            const next = applyExploreModeRule(prompt, { mode: operatingMode, modeChangedByUser, autoExploreBase });
            operatingMode = next.mode;
            autoExploreBase = next.autoExploreBase;
        }
    }

    function handlePromptKeydown(e: KeyboardEvent) {
        mention.handleKeydown(e);
    }

    const intake = useImageAttachments({
        getTextarea: () => promptTextarea,
        getValue: () => prompt,
        setValue: (v) => { prompt = v; },
        held: () => attachments.length,
        addImages: (accepted) => { attachments = [...attachments, ...accepted]; },
        deferFile: (file) => {
            pendingFiles = [...pendingFiles, { id: generateId(), name: file.name, file }];
        },
        hasTask: () => false,
    });

    function removeAttachment(index: number) {
        attachments = attachments.filter((_, i) => i !== index);
    }

    function removePendingFile(id: string) {
        pendingFiles = pendingFiles.filter(file => file.id !== id);
    }

    let providers: Provider[] = $state.raw([]);
    let selectedModel = $state('');
    let selectedUrl = $state('');
    let selectedReasoningEffort = $state('');
    let hasProviders = $derived(providers.length > 0);
    let isAgentSelected = $derived.by(() => {
        if (!selectedUrl) return false;
        if (selectedUrl.startsWith(AGENT_URL_PREFIX)) return true;
        const provider = providers.find(p => p.url === selectedUrl);
        return provider ? isAgentProvider(provider) : false;
    });

    // The guard the Create button and the submit shortcut (Settings → Preferences) share.
    const canSubmit = $derived(!loading && prompt.trim() !== '' && (!hasProviders || !!selectedModel));
    // The shortcut label the Create button shows in its tooltip and keycap; empty when disabled.
    const submitHintLabel = $derived.by(() => {
        const key = effectiveCreateTaskSubmitKey(appStore.config);
        return key ? formatShortcut(key) : '';
    });
    const hintsHidden = $derived(shortcutHintsHidden(appStore.config));

    // The submit shortcut works from anywhere in the dialog, the description included.
    // Component-scoped — the submit shortcut is answered wherever focus is inside the dialog.
    $effect(() => {
        const handleKeydown = (e: KeyboardEvent) => {
            if (e.repeat || !canSubmit || dialogStore.confirmationSlot.pending) return;
            if (matchesCreateTaskSubmitKey(appStore.config, e)) {
                e.preventDefault();
                handleSubmit();
            }
        };
        window.addEventListener('keydown', handleKeydown);
        return () => window.removeEventListener('keydown', handleKeydown);
    });

    let cfg = $derived(appStore.config);
    let targetBranch = $derived(currentBranch || appStore.selectedProject?.origin_branch || 'main');
    let configLoaded = $state(false);
    $effect(() => {
        if (cfg?.providers) {
            providers = cfg.providers;
            // The configured Worker provider and model are pre-selected when nothing is selected yet.
            if (providers.length > 0 && !selectedModel) {
                const worker = resolveWorker(cfg);
                if (worker.provider && worker.modelName) {
                    selectedUrl = worker.url;
                    selectedModel = worker.modelName;
                } else if ((providers[0].models?.length ?? 0) > 0) {
                    // With nothing configured, the first model of the first provider answers.
                    selectedUrl = providers[0].url;
                    selectedModel = getModelName(providers[0].models[0]);
                }
            }
        }
        // The config supplies the defaults on the first load only.
        if (cfg && !configLoaded) {
            configLoaded = true;
            autoCommit = cfg.default_auto_commit ?? false;
            autoMerge = cfg.default_auto_merge ?? false;
            operatingMode = cfg.default_operating_mode ?? 'act';
        }
    });

    $effect(() => {
        untrack(async () => {
        // A macrotask, so the textarea wins initial focus over BaseModal's focus-trap microtask
        // whatever order the two mount effects run in.
        setTimeout(() => {
            promptTextarea?.focus();
            if (prompt) promptTextarea?.setSelectionRange(0, 0);
        }, 0);
        // A subtask's parent title and defaults are fetched here.
        if (parentId && projectId) {
            try {
                const parentTask = await getTask(projectId, parentId);
                parentTitle = parentTask.title;
                parentStatus = parentTask.status;
                // Inherit auto_commit and auto_merge from parent
                autoCommit = parentTask.auto_commit ?? autoCommit;
                autoMerge = parentTask.subtasks_auto_merge ?? autoMerge;
            } catch {
                parentTitle = t('app.task.parentFallback');
            }
        }
        // Fetch available branches for root tasks
        if (!parentId && projectId) {
            branchDraft = targetBranch;
            try {
                branches = await getLocalBranches(projectId);
            } catch {
                // A branch list that did not answer leaves the choice to the person.
            }
        }
        });
    });

    function handleModelSelect(_providerName: string, modelName: string, providerUrl: string, reasoningEffort?: string) {
        selectedModel = modelName;
        selectedUrl = providerUrl;
        selectedReasoningEffort = reasoningEffort || '';
        // Agent providers must use explore mode
        if (isAgentSelected) {
            operatingMode = 'explore';
        }
    }

    /** replaceOptimisticTask swaps the optimistic board card for the real server task. */
    function replaceOptimisticTask(id: string, realTask: Task) {
        updateTaskInBoard(appStore, id, realTask);
    }

    /** startTaskIfEnabled starts the task the create returned and does not wait for it. It reports a
     *  failed start by toast. */
    function startTaskIfEnabled(taskProjectId: string, taskId: string, startWhenCreated: boolean) {
        if (!startWhenCreated) return;
        startTask(taskProjectId, taskId).catch(() => {
            dialogStore.showToast(t('app.task.autoStartFailed'), 'error');
        });
    }

    async function handleSubmit() {
        const lineTaskFlow = lineTask;
        // Read once. The toggle stays clickable while the create is in flight, and the Create press
        // decides.
        const startWhenCreated = autoStart;
        if (!projectId || !prompt.trim()) return;
        loading = true;
        const id = generateId();
        const hasPendingFiles = pendingFiles.length > 0;
        const finalizationId = hasPendingFiles ? generateId() : '';
        const originalPrompt = prompt.trim();
        const originalAttachments = attachments.map(att => ({ ...att }));
        if (hasPendingFiles) {
            const saved = await savePendingCreateFiles(id, pendingFiles);
            if (!saved) {
                loading = false;
                dialogStore.showToast(t('attachments.deferFailed', { name: pendingFiles[0]?.name ?? '' }), 'error');
                return;
            }
        }
        const taskData: Record<string, unknown> = {
            prompt: originalPrompt,
            auto_commit: autoMerge, // auto-commit is prerequisite for auto-merge
            operating_mode: operatingMode,
            auto_merge: autoMerge,
            subtasks_auto_merge: subtasksAutoMerge,
        };
        if (!parentId && branchDraft.trim()) {
            taskData.base_ref = branchDraft.trim();
        }
        if (originalAttachments.length > 0) {
            taskData.attachments = JSON.stringify(originalAttachments);
        }
        if (selectedModel) taskData.model_name = selectedModel;
        if (selectedUrl) taskData.llama_server_url = selectedUrl;
        if (selectedReasoningEffort) taskData.reasoning_effort = selectedReasoningEffort;
        if (parentId) taskData.parent_task_id = parentId;
        // Send the column the card is drawn in, so the offline queue and its replay
        // agree with it. The server re-derives it from the parent either way.
        taskData.status = subtaskStatusFor(parentStatus);

        const isOfflineNow = getOfflineStatus();
        // The optimistic id travels in taskData so getQueuedTaskIds() can find it.
        const taskDataWithId = { ...taskData, id, title: originalPrompt.slice(0, 80) || '' };
        // Same column as the reply will use, plus the badge that goes with it.
        const optimisticTask = { ...taskDataWithId, execution_state: subtaskExecutionStateFor(parentStatus), created_at: new Date().toISOString(), queued: true } as any;
        const finalizeParams = {
            projectId,
            taskId: id,
            clientTaskId: id,
            finalizationId,
            prompt: originalPrompt,
            attachments: originalAttachments,
            startWhenCreated,
        };

        // Finalization owns the optional start so a refused upload cannot start the task.
        const queueFollowingCreate = async () => {
            if (hasPendingFiles) {
                await enqueueAction({ type: 'finalizeCreateTask', params: finalizeParams });
            } else if (startWhenCreated) {
                await enqueueAction({ type: 'startTask', params: { projectId, taskId: id } });
            }
        };
        if (isOfflineNow) {
            const queued = await enqueueAction({ type: 'createTask', params: { projectId, taskData: taskDataWithId, clientToken: id } });
            (optimisticTask as any).actionId = queued.id;
            await queueFollowingCreate();
        }
        appendTaskToBoard(appStore, optimisticTask);
        uiStore.showCreateTask = false;
        onTaskCreated?.();
        onClose();
        loading = false;

        if (isOfflineNow) {
            if (lineTaskFlow || startWhenCreated || hasPendingFiles) {
                dialogStore.showToast(t('app.task.queuedOffline'));
            }
            return;
        }

        /** A create that did not land. A network failure is queued for retry; anything
         *  else is the server refusing it, and a refusal would sit in the persisted
         *  queue forever promising a task that never exists - so the card goes with it. */
        const handleCreateFailure = async (err: unknown, announceOffline: boolean) => {
            if (!isTransientError(err)) {
                const reason = err instanceof Error ? err.message : String(err);
                removeTaskFromBoard(appStore, id);
                if (hasPendingFiles) await clearPendingCreateFiles(id);
                dialogStore.showToast(t('app.task.createFailed', { error: reason }), 'error');
                return;
            }
            // Nothing marks the app offline here: the failed request already reported its own reason.
            const queued = await enqueueAction({ type: 'createTask', params: { projectId, taskData: taskDataWithId, clientToken: id } });
            (optimisticTask as any).actionId = queued.id;
            await queueFollowingCreate();
            if (announceOffline) dialogStore.showToast(t('app.task.queuedOffline'));
        };

        const finalizeCreatedTask = async (realTask: Task) => {
            if (!hasPendingFiles) {
                startTaskIfEnabled(projectId, realTask.id, startWhenCreated);
                return;
            }
            await setPendingCreateTaskId(id, realTask.id);
            await enqueueAction({
                type: 'finalizeCreateTask',
                params: { ...finalizeParams, taskId: realTask.id },
            });
            await flushQueueNow();
            const refused = getDroppedActions().find(action =>
                action.type === 'finalizeCreateTask' && action.params.clientTaskId === id);
            if (refused) {
                dialogStore.showToast(t('app.task.finalizeFilesFailed'), 'error', undefined, {
                    label: t('app.task.retryFiles'),
                    run: () => {
                        void enqueueAction({
                            type: 'finalizeCreateTask',
                            params: { ...finalizeParams, taskId: realTask.id },
                        }).then(() => flushQueueNow());
                    },
                });
            } else if (getOfflineStatus()) {
                dialogStore.showToast(t('app.task.filesQueuedOffline'));
            }
        };

        if (lineTaskFlow) {
            // The line-task variant needs the real id to open the floating task.
            let realTask: Task;
            try {
                realTask = await createTask(projectId, taskData, id);
            } catch (err) {
                await handleCreateFailure(err, true);
                return;
            }
            replaceOptimisticTask(id, realTask);
            onOpenTask?.(realTask);
            try {
                await finalizeCreatedTask(realTask);
            } catch {
                dialogStore.showToast(t('app.task.finalizeFilesFailed'), 'error');
            }
            return;
        }

        // The create runs in the background without waiting. Online, the optimistic task is replaced by the
        // real one; offline, createTask() answers with the queued result, which is a no-op because the queue
        // already holds it.
        createTask(projectId, taskData, id).then((realTask) => {
            replaceOptimisticTask(id, realTask);
            if (hasPendingFiles) {
                void finalizeCreatedTask(realTask).catch(() => {
                    dialogStore.showToast(t('app.task.finalizeFilesFailed'), 'error');
                });
            } else {
                startTaskIfEnabled(projectId, realTask.id, startWhenCreated);
            }
        }).catch((err) => handleCreateFailure(err, startWhenCreated || hasPendingFiles));
    }

    /**
     * confirmClose runs before the modal closes (Esc, X, Cancel). It warns that changes are lost when the
     * description is not blank, and answers true when the modal may close.
     */
    async function requestClose(): Promise<boolean> {
        if (prompt.trim() || pendingFiles.length > 0) {
            if (dialogStore.confirmationSlot.pending) return false;
            const confirmed = await dialogStore.showConfirm({
                title: t('app.task.discardTitle'),
                message: t('app.task.discardMessage'),
                confirmText: t('app.discard'),
                cancelText: t('app.keepEditing'),
            });
            if (!confirmed) return false;
        }
        return true;
    }

    function closeModal() {
        pendingFiles = [];
        onClose();
    }

    async function handleCancel() {
        if (await requestClose()) closeModal();
    }
</script>

{#snippet footer()}
    <button type="button" class="btn" onclick={handleCancel}>{t('app.cancel')}</button>
    {#if showAutoStart}
        <span class="auto-start-option" role="button" tabindex="-1" title={t('app.task.autoStartTitle')} onclick={flipAutoStart} onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); flipAutoStart(); } }}>
            <span class="auto-start-label">{t('app.task.autoStart')}</span>
            <ToggleSwitch bind:checked={autoStart} ariaLabel={t('app.task.autoStartAria')} onChange={() => rememberAutoStart()} />
        </span>
    {/if}
    <button type="button" class="btn btn-primary" disabled={!canSubmit} onclick={() => handleSubmit()} title={submitHintLabel ? t('app.task.createTitleWithShortcut', { shortcut: submitHintLabel }) : t('app.task.createTitle')}>
        {loading ? t('app.task.creating') : t('app.task.create')}{#if submitHintLabel && !hintsHidden}<kbd class="key-hint">{submitHintLabel}</kbd>{/if}
    </button>
{/snippet}

<BaseModal title={parentId ? t('app.task.createSubtask') : t('app.task.create')} width="480px" modalClass="create-task-modal" footer={footer} onClose={closeModal} onBeforeClose={requestClose} floating={lineTask}>
    {#if parentId}
        <div class="parent-label">{t('app.task.subtaskOf')} <strong>{parentTitle || t('app.task.parentFallback')}</strong></div>
    {/if}
    <label for="task-description">
        <span class="label-row">
            {t('app.task.description')}
            <button type="button" class="btn-attach" onclick={() => fileInput?.click()} aria-label={t('chat.common.attachFile')} title={t('chat.common.attachFile')}>
                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
                    <path d="M21.44 11.05l-9.19 9.19a6 6 0 01-8.49-8.49l9.19-9.19a4 4 0 015.66 5.66l-9.2 9.19a2 2 0 01-2.83-2.83l8.49-8.48"/>
                </svg>
            </button>
        </span>
        {#if attachments.length > 0}
            <div class="task-attachments">
                {#each attachments as att, i}
                    <div class="task-attachment-chip">
                        <img src={imageSrc(att)} alt={t('chat.common.attachment')} />
                        <button class="remove-attachment" onclick={() => removeAttachment(i)} aria-label={t('app.remove')} title={t('app.remove')}>&times;</button>
                    </div>
                {/each}
            </div>
        {/if}
        {#if pendingFiles.length > 0}
            <div class="task-attachments pending-files">
                {#each pendingFiles as pending (pending.id)}
                    <div class="task-attachment-chip pending-file-chip" title={pending.name}>
                        <span class="pending-file-name">{pending.name}</span>
                        <button class="remove-attachment" onclick={() => removePendingFile(pending.id)} aria-label={t('app.remove')} title={t('app.remove')}>&times;</button>
                    </div>
                {/each}
            </div>
        {/if}
        <textarea bind:this={promptTextarea} id="task-description" class={["image-drop-target", (intake.isOver) && 'is-drop-target']} bind:value={prompt} placeholder={t('app.task.descriptionPlaceholder')} rows="5" required oninput={() => { handlePromptInput(); mention.handleInput(); }} onkeydown={handlePromptKeydown} onpaste={intake.handlePaste} ondragenter={intake.handleDragEnter} ondragover={intake.handleDragOver} ondragleave={intake.handleDragLeave} ondrop={intake.handleDrop}></textarea>
        <!-- Anchor for sandboxed UI extensions (e.g. GitHub issue importer) -->
        <div class="ext-anchor" {@attach mountCreateTaskFrame()}></div>
    </label>
    <input type="file" multiple bind:this={fileInput} onchange={intake.handlePicked} style="display:none" />
    {#if hasProviders}
        <div class="model-select-row">
            <span id="model-label" class="model-label" style="margin:0">{t('app.model')}</span>
            <ModelSelector
                providers={providers}
                currentModel={selectedModel}
                currentUrl={selectedUrl}
                currentReasoningEffort={selectedReasoningEffort}
                onSelect={handleModelSelect}
            />
        </div>
    {/if}
    <div class="options">
        {#if !isAgentSelected}
        <div class="config-row">
            <div class="config-info">
                <div class="config-text">
                    <span class="config-label">{t('app.operatingMode')}</span>
                    <span class="config-desc">{MODE_DESCRIPTIONS[operatingMode] || ''}</span>
                </div>
            </div>
            <ModeSelect value={operatingMode} onChange={(m: string) => { modeChangedByUser = true; operatingMode = m; }} />
        </div>
        {/if}
    </div>
    <div class="options-section">
        <div class="section-label">{t('app.task.repository')}</div>
        {#if !parentId}
        <div class="config-row">
            <div class="config-info">
                <div class="config-text">
                    <span class="config-label">{t('app.task.branch')}</span>
                    <span class="config-desc">{t('app.task.branchDesc')}</span>
                </div>
            </div>
            <BranchPicker bind:value={branchDraft} {branches} placeholder={targetBranch} />
        </div>
        {/if}
        <div class="config-row">
            <div class="config-info">
                <div class="config-text">
                    <span class="config-label">{t('app.task.autoMerge')}</span>
                    <span class="config-desc">
                        {#if parentId}
                        {t('app.task.autoMergeParentDesc')}
                        {:else}
                        <!-- The branch badge's tooltip uses Settings' wording for the same badge. -->
                        {t('app.task.autoMergeInto.before')} <span class="branch-badge" title={t('settings.defaults.branchTitle', { branch: branchDraft || targetBranch })}><svg width="10" height="10" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="6" cy="6" r="2.5"/><circle cx="10" cy="10" r="2.5"/><line x1="7.8" y1="7.8" x2="8.2" y2="8.2"/><line x1="6" y1="3.5" x2="6" y2="2"/><line x1="10" y1="12.5" x2="10" y2="14"/></svg>{branchDraft || targetBranch}</span> {t('app.task.autoMergeInto.after')}
                        {/if}
                    </span>
                </div>
            </div>
            <ToggleSwitch bind:checked={autoMerge} ariaLabel="Auto-merge on completion" />
        </div>
        {#if !parentId}
        <div class="config-row">
            <div class="config-info">
                <div class="config-text">
                    <span class="config-label">{t('app.task.subtasksAutoMerge')}</span>
                    <span class="config-desc">{t('app.task.subtasksAutoMergeDesc')}</span>
                </div>
            </div>
            <ToggleSwitch bind:checked={subtasksAutoMerge} ariaLabel="Allow subtasks to auto-merge" />
        </div>
        {/if}
    </div>
</BaseModal>

<!-- @ file mention dropdown — must be outside BaseModal (floating element) -->
<FileMentionDropdown {...mention.dropdownProps} />

<style>

    :global(.create-task-modal .modal-body) {
        display: flex;
        flex-direction: column;
        gap: 16px;
    }
    .auto-start-option {
        display: inline-flex;
        align-items: center;
        gap: 8px;
        margin-left: auto;
        font-size: var(--text-sm);
        font-weight: 500;
        color: var(--color-text-secondary);
        cursor: pointer;
        user-select: none;
    }
    label {
        display: flex;
        flex-direction: column;
        gap: 6px;
        font-size: var(--text-base);
        font-weight: 500;
        color: var(--color-text-secondary);
    }
    textarea {
        background: var(--color-surface-2);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        padding: 8px 12px;
        color: var(--color-text-primary);
        font-size: var(--text-base);
        resize: vertical;
        min-height: 80px;
        font-family: inherit;
    }
    textarea:focus-visible {
        border-color: var(--color-accent);
        outline: none;
    }
    .ext-anchor {
        display: flex;
        flex-direction: column;
        gap: 4px;
    }
    .task-attachments {
        display: flex;
        flex-wrap: wrap;
        gap: 6px;
        margin-bottom: 8px;
    }
    .task-attachment-chip {
        position: relative;
        width: 48px;
        height: 48px;
        border-radius: var(--radius-sm);
        overflow: hidden;
        border: 1px solid var(--color-border);
    }
    .task-attachment-chip img {
        width: 100%;
        height: 100%;
        object-fit: cover;
    }
    .pending-file-chip {
        width: auto;
        max-width: 220px;
        height: 32px;
        display: flex;
        align-items: center;
        padding: 4px 22px 4px 8px;
    }
    .pending-file-name {
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        font-size: var(--text-sm);
    }
    .task-attachment-chip .remove-attachment {
        position: absolute;
        top: 0;
        right: 0;
        width: 18px;
        height: 18px;
        border-radius: 50%;
        background: rgb(from var(--color-backdrop) r g b / 0.7);
        color: var(--color-btn-text);
        border: none;
        font-size: var(--text-base);
        line-height: 1;
        cursor: pointer;
        display: flex;
        align-items: center;
        justify-content: center;
        padding: 0;
    }
    .label-row {
        display: flex;
        justify-content: space-between;
        align-items: center;
    }
    .btn-attach {
        background: none;
        border: none;
        cursor: pointer;
        padding: 2px;
        color: var(--color-text-tertiary);
        display: flex;
        align-items: center;
    }
    .btn-attach:hover {
        color: var(--color-text-primary);
    }
    .parent-label {
        font-size: var(--text-sm);
        color: var(--color-text-tertiary);
        padding: 6px 10px;
        background: var(--color-surface-2);
        border-radius: var(--radius-sm);
        border: 1px solid var(--color-border);
    }
    .parent-label strong {
        color: var(--color-text-secondary);
    }
    .options {
        display: flex;
        flex-direction: column;
        gap: 8px;
    }
    .options-section {
        display: flex;
        flex-direction: column;
        gap: 8px;
        margin-top: 6px;
        padding-top: 8px;
        border-top: 1px solid var(--color-border);
    }
    .section-label {
        font-size: var(--text-xs);
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.05em;
        color: var(--color-text-tertiary);
    }
    .config-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 12px;
    }
    .config-info {
        display: flex;
        flex: 1;
        min-width: 0;
    }
    .config-text {
        display: flex;
        flex-direction: column;
        gap: 2px;
    }
    .config-label {
        font-size: var(--text-sm);
        font-weight: 500;
        color: var(--color-text-primary);
    }
    .branch-badge {
        display: inline-flex;
        align-items: center;
        gap: 3px;
        padding: 0 5px;
        border-radius: var(--radius-sm);
        background: var(--color-surface-3);
        font-size: var(--text-xs);
        font-weight: 500;
        color: var(--color-text-secondary);
        font-family: var(--font-mono);
        vertical-align: baseline;
        line-height: 1.2;
    }
    .config-desc {
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
    }
    .model-select-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 12px;
        font-size: var(--text-base);
        font-weight: 500;
        color: var(--color-text-secondary);
    }
</style>
