<script lang="ts">
    /**
     * Host paths a project lends its containers. What the field refuses here is pre-validation only:
     * the same rules run again on `PUT` (a row can predate them) and again at container creation, and
     * a borrowed root is mounted read-only whatever this row offers.
     */
    import { t } from '$lib/i18n';
    import { editInPlace, onActivate, LITERAL_TEXT_FIELD } from '$lib/utils/row-form';
    import CancelEditButton from './CancelEditButton.svelte';
    import ExpandableSection from './ExpandableSection.svelte';
    import Icon from '$lib/components/Icon.svelte';
    import closeIcon from '$lib/assets/icons/close.svg?raw';
    import type { SandboxDraftOwner } from './draft.svelte';
    import AddRowIcon from './AddRowIcon.svelte';

    let { draft, locked, onBrowse }: {
        draft: SandboxDraftOwner;
        locked: boolean;
        /** Open the host-directory picker; the path it answers with lands in this section's field. */
        onBrowse: () => void;
    } = $props();

    let formEl: HTMLDivElement | null = $state(null);

    const rowForm = editInPlace({
        form: () => formEl,
        edit: (i) => draft.editMount(i),
        add: () => draft.addMount(),
    });
</script>

<ExpandableSection contentClass="mounts-content" bind:expanded={draft.mountsExpanded}
                   label={t('sandbox.customMounts')} desc={t('sandbox.mountsDesc')} ariaLabel={t('sandbox.mountsAria')}
                   icon={mountsIcon}>
    {#if draft.mounts.length > 0}
        <div class="mount-list">
            {#each draft.mounts as mount, i}
                <div class={["mount-item", (draft.editingMountIndex === i) && 'editing']} onclick={() => rowForm.start(i)} role="button" tabindex="0" onkeydown={onActivate(() => rowForm.start(i))}>
                    <div class="mount-info">
                        <span class="mount-path" title={mount.host_path}>{mount.host_path}</span>
                        <span class="mount-container" title={mount.container_path}>{mount.container_path}</span>
                    </div>
                    <div class="mount-actions">
                        <span class={["sandbox-mode", (mount.mode === 'rw') && 'sandbox-mode-rw', (mount.mode === 'ro') && 'sandbox-mode-ro']} title={mount.mode === 'rw' ? t('sandbox.mountReadWrite') : t('sandbox.mountReadOnly')}>{mount.mode}</span>
                        <button type="button" class="btn-remove-mount" onclick={(e) => { e.stopPropagation(); draft.removeMount(i); }} disabled={locked} title={t('app.remove')}>
                            <Icon src={closeIcon} width={12} height={12} />
                        </button>
                    </div>
                </div>
            {/each}
        </div>
    {/if}

    <div class="mount-add-row" bind:this={formEl}>
        <!-- Path shapes to type, not copy; the names are the aria-labels, and the visible label once
             a field owns a line. -->
        <span class="field-label">{t('sandbox.hostPath')}</span>
        <input type="text" class="mount-input mount-input-host" bind:value={draft.newMountHostPath} placeholder="/host/path"
               disabled={locked} aria-label={t('sandbox.hostPath')} onkeydown={rowForm.onFieldKeydown}
               {...LITERAL_TEXT_FIELD} />
        <button type="button" class="btn-browse-mount" onclick={onBrowse} disabled={locked} title={t('sandbox.browseHostDirectory')}>
            <svg width="14" height="14" viewBox="0 0 14 14" fill="none" aria-hidden="true">
                <path d="M2 4h4l1.5 1.5H12V12H2V4z" stroke="currentColor" stroke-width="1.2" fill="none"/>
            </svg>
        </button>
        <span class="field-label">{t('sandbox.containerPath')}</span>
        <input type="text" class="mount-input" bind:value={draft.newMountContainerPath} placeholder="/container/path"
               disabled={locked} aria-label={t('sandbox.containerPath')} onkeydown={rowForm.onFieldKeydown}
               {...LITERAL_TEXT_FIELD} />
        <div class="add-row-actions">
            {#if draft.editingMountIndex !== null}
                <CancelEditButton onclick={() => draft.cancelMountEdit()} />
            {/if}
            <div class="radio-group radio-group-small">
                <label class={["radio-label", (draft.newMountMode === 'rw') && 'active']} title={t('sandbox.mountReadWrite')}>
                    <input type="radio" name="mount-mode" value="rw" checked={draft.newMountMode === 'rw'} onchange={() => draft.newMountMode = 'rw'} disabled={locked} />
                    <span class="radio-text">rw</span>
                </label>
                <label class={["radio-label", (draft.newMountMode === 'ro') && 'active']} title={t('sandbox.mountReadOnly')}>
                    <input type="radio" name="mount-mode" value="ro" checked={draft.newMountMode === 'ro'} onchange={() => draft.newMountMode = 'ro'} disabled={locked} />
                    <span class="radio-text">ro</span>
                </label>
            </div>
            <button type="button" class={["btn-add-mount", (draft.hasPendingMount) && 'pending']} onclick={() => draft.addMount()} disabled={locked} title={draft.editingMountIndex !== null ? t('sandbox.saveMount') : t('sandbox.addMount')}>
                <AddRowIcon editing={draft.editingMountIndex !== null} />
            </button>
        </div>
    </div>

    {#if draft.mountError}
        <div class="mount-error">{draft.mountError}</div>
    {/if}
</ExpandableSection>

{#snippet mountsIcon()}
    <svg width="20" height="20" viewBox="0 0 20 20" fill="none" aria-hidden="true">
        <path d="M2 4h5l1.5 1.5H18V16H2V4z" stroke="currentColor" stroke-width="1.3" fill="none"/>
        <path d="M10 8v6M8 10l2-2 2 2" stroke="currentColor" stroke-width="1.3" stroke-linecap="round" stroke-linejoin="round"/>
    </svg>
{/snippet}


<style>
    @import '$lib/styles/sandbox-settings.css';
    @import '$lib/styles/sandbox-config.css';

    .mount-actions {
        display: flex;
        align-items: center;
        gap: 6px;
        flex-shrink: 0;
    }
</style>
