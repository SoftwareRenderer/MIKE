<script lang="ts">
    /**
     * Where the task container may connect. This row exists only while Network Isolation is off —
     * an isolated container reaches nothing, so a list beside it would only mislead. The server
     * canonicalizes and re-checks every entry on save; the editor's own check is a courtesy.
     */
    import { t } from '$lib/i18n';
    import { editInPlace, onActivate, LITERAL_TEXT_FIELD } from '$lib/utils/row-form';
    import CancelEditButton from './CancelEditButton.svelte';
    import ExpandableSection from './ExpandableSection.svelte';
    import Icon from '$lib/components/Icon.svelte';
    import ToggleSwitch from '$lib/components/ToggleSwitch.svelte';
    import closeIcon from '$lib/assets/icons/close.svg?raw';
    import type { SandboxDraftOwner } from './draft.svelte';
    import AddRowIcon from './AddRowIcon.svelte';

    let { draft, locked }: { draft: SandboxDraftOwner; locked: boolean } = $props();

    let formEl: HTMLDivElement | null = $state(null);

    const rowForm = editInPlace({
        form: () => formEl,
        edit: (i) => draft.editNetworkRule(i),
        add: () => draft.addNetworkRule(),
    });
</script>

<ExpandableSection contentClass="netallow-content" subsection bind:expanded={draft.allowlistExpanded}
                   label={t('sandbox.networkAllowlist')} desc={t('sandbox.networkAllowlistDesc')}
                   ariaLabel={t('sandbox.networkAllowlistAria')} icon={netAllowIcon}>
    <div class="net-enforce-row">
        <div class="config-text">
            <span class="config-label">{t('sandbox.netEnforce')}</span>
            {#if draft.networkEnforce}<span class="config-desc">{t('sandbox.netEnforceOnDesc')}</span>{/if}
        </div>
        <ToggleSwitch bind:checked={draft.networkEnforce} disabled={locked} ariaLabel={t('sandbox.netEnforceAria')} />
    </div>
    {#if draft.networkEnforce && draft.networkAllowlist.length === 0}
        <div class="port-hint">{t('sandbox.netEnforceEmpty')}</div>
    {/if}
    {#if draft.networkAllowlist.length > 0}
        <div class="port-list">
            {#each draft.networkAllowlist as rule, i}
                <div class="port-item" class:editing={draft.editingRuleIndex === i} onclick={() => rowForm.start(i)} role="button" tabindex="0" onkeydown={onActivate(() => rowForm.start(i))}>
                    <span class="port-mapping net-rule-text">{rule}</span>
                    <button type="button" class="btn-remove-port" onclick={(e) => { e.stopPropagation(); draft.removeNetworkRule(i); }} disabled={locked} title={t('app.remove')}>
                        <Icon src={closeIcon} width={12} height={12} />
                    </button>
                </div>
            {/each}
        </div>
    {/if}

    <div class="port-add-row" bind:this={formEl}>
        <input type="text" class="port-input net-rule-input" bind:value={draft.newNetworkRule}
               placeholder={t('sandbox.netRulePlaceholder')}
               {...LITERAL_TEXT_FIELD} disabled={locked} aria-label={t('sandbox.networkAllowlistAria')} onkeydown={rowForm.onFieldKeydown} />
        <div class="add-row-actions">
            {#if draft.editingRuleIndex !== null}
                <CancelEditButton onclick={() => draft.cancelRuleEdit()} />
            {/if}
            <button type="button" class="btn-add-port" class:pending={draft.hasPendingRule} onclick={() => draft.addNetworkRule()} disabled={locked} title={draft.editingRuleIndex !== null ? t('sandbox.saveRule') : t('sandbox.addRule')}>
                <AddRowIcon editing={draft.editingRuleIndex !== null} />
            </button>
        </div>
    </div>

    {#if draft.networkRuleError}
        <div class="port-error">{draft.networkRuleError}</div>
    {:else}
        <div class="port-hint">{t('sandbox.netRuleHint')}</div>
    {/if}
</ExpandableSection>

{#snippet netAllowIcon()}
    <svg width="20" height="20" viewBox="0 0 20 20" fill="none" aria-hidden="true">
        <circle cx="10" cy="10" r="7" stroke="currentColor" stroke-width="1.5"/>
        <path d="M3 10H17M10 3C7.5 5.3 7.5 14.7 10 17M10 3C12.5 5.3 12.5 14.7 10 17" stroke="currentColor" stroke-width="1.5"/>
    </svg>
{/snippet}


<style>
    @import '$lib/styles/sandbox-config.css';

    .net-rule-text {
        overflow-wrap: anywhere;
    }

    .net-enforce-row {
        display: flex;
        align-items: center;
        justify-content: space-between;
        gap: 12px;
        /* The indent the list and the add row carry, so this row's label lands under the section's label. */
        padding-left: 36px;
        margin-bottom: 10px;
    }

    .net-rule-input {
        flex: 1;
        min-width: 0;
    }

    /* The stacked form has no room for an indent; `sandbox-config.css` zeroes every other row's. */
    @container sandbox-form (max-width: 480px) {
        .net-enforce-row {
            padding-left: 0;
        }
    }
</style>
