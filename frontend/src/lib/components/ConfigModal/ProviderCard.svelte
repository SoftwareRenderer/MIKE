<script lang="ts">
    import { slide } from 'svelte/transition';
    import { dialogStore } from '$lib/stores';
    import { getProviderDisplayName } from '$lib/utils/providers';
    import { providerInterfaceOptions } from '$lib/types';
    import { t } from '$lib/i18n';
    import type { ProviderDraft } from './drafts';
    import AgentSection from './AgentSection.svelte';
    import HelpIcon from './HelpIcon.svelte';
    import Spinner from '../Spinner.svelte';
    import ModelList from './ModelList.svelte';
    import PricingSection from './PricingSection.svelte';
    import Icon from '../Icon.svelte';
    import discardIcon from '$lib/assets/icons/discard.svg?raw';
    import { frozenAttrs } from './frozen';

    let { providers, provider, index, currencySymbol, locked = false, lockedNoticeId = '', onDragStart, onRemove, onFetchModels, onTestConnection, onAddModel, onRemoveModel, isDragging, onDirty }: {
        providers: ProviderDraft[];
        provider: ProviderDraft;
        index: number;
        currencySymbol: string;
        /** The operator's provider file is in force: every write this card offers is frozen, and each dead
         *  control points at `lockedNoticeId` for the one reason. */
        locked?: boolean;
        lockedNoticeId?: string;
        onDragStart: (e: PointerEvent) => void;
        onRemove: () => void;
        onFetchModels: () => void;
        onTestConnection: () => void;
        onAddModel: () => void;
        onRemoveModel: (mi: number) => void;
        isDragging: boolean;
        onDirty: () => void;
    } = $props();

    /** Both actions wait on this field, so the reason is said once, beside them, not twice in a tooltip. */
    let needsUrl = $derived(!provider.url.trim());

    /** The two wires are dialled at different addresses, so the example follows the choice above it. */
    const urlPlaceholder = $derived(
        provider.interface === 'anthropic' ? 'https://api.anthropic.com/v1' : 'http://localhost:8080/v1',
    );

    const frozen = $derived(frozenAttrs(locked, lockedNoticeId));

    function handleToggle() {
        provider.expanded = !provider.expanded;
    }

    async function handleRemove(e: MouseEvent) {
        e.stopPropagation();
        const confirmed = await dialogStore.showConfirm({
            title: t('settings.provider.removeTitle'),
            message: t('settings.provider.removeMessage'),
            confirmText: t('app.remove'),
            cancelText: t('app.cancel'),
        });
        if (!confirmed) return;
        onRemove();
    }
</script>

<div class={["provider-card", (isDragging) && 'dragging']} data-index={index}>
    <div class="provider-card-header" onclick={handleToggle} onkeydown={(e) => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); handleToggle(); } }} role="button" aria-expanded={provider.expanded} aria-label={t('settings.provider.toggleAria', { name: provider.name || provider.url ? getProviderDisplayName(provider, providers) : t('settings.provider.newProvider') })} tabindex="0">
        <div class="reorder-buttons">
            {#if !locked}
                <button type="button" class="btn-drag-handle" onpointerdown={onDragStart} title={t('settings.provider.dragHint')} aria-label={t('settings.provider.dragAria')}>
                    <svg width="16" height="16" viewBox="0 0 16 20" fill="currentColor">
                        <circle cx="5" cy="3" r="1.5"/>
                        <circle cx="11" cy="3" r="1.5"/>
                        <circle cx="5" cy="10" r="1.5"/>
                        <circle cx="11" cy="10" r="1.5"/>
                        <circle cx="5" cy="17" r="1.5"/>
                        <circle cx="11" cy="17" r="1.5"/>
                    </svg>
                </button>
            {/if}
        </div>
        <div class="provider-title-section">
            <div class="provider-title-main">
                {#if provider.kind === 'agent'}
                    <span class="agent-icon" title={t('settings.provider.agent')}>
                        <svg width="18" height="18" viewBox="0 0 16 16" fill="none">
                            <rect x="3" y="5" width="10" height="8" rx="1.5" stroke="currentColor" stroke-width="1.2"/>
                            <circle cx="6" cy="9" r="1" fill="currentColor"/>
                            <circle cx="10" cy="9" r="1" fill="currentColor"/>
                            <path d="M8 2v3M5 4h6" stroke="currentColor" stroke-width="1.2" stroke-linecap="round"/>
                        </svg>
                    </span>
                {/if}
                <span class="provider-display-name">{provider.name || provider.url ? getProviderDisplayName(provider, providers) : t('settings.provider.newProvider')}</span>
            </div>
        </div>
        <div class="provider-actions">
            {#if provider.kind !== 'agent' && !locked}
                <!-- An agent provider comes from an enabled agent extension, so it cannot be
                     removed here — disabling/uninstalling the extension removes the provider. -->
                <button type="button" class="btn-remove-provider" onclick={handleRemove} title={t('settings.provider.removeHint')} aria-label={t('settings.provider.removeHint')}>
                    <Icon src={discardIcon} width={16} height={16} />
                </button>
            {/if}
            <button type="button" class="btn-expand" onclick={(e) => { e.stopPropagation(); handleToggle(); }} aria-expanded={provider.expanded} aria-label={provider.expanded ? t('settings.provider.collapseAria') : t('settings.provider.expandAria')} title={provider.expanded ? t('settings.provider.collapse') : t('settings.provider.expand')}>
                <svg width="16" height="16" viewBox="0 0 16 16" fill="none" class={[(provider.expanded) && 'expanded']}>
                    <path d="M4 6l4 4 4-4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                </svg>
            </button>
        </div>
    </div>

    {#if provider.expanded}
        <div class="provider-details" transition:slide={{ duration: 200 }}>
            {#if provider.kind === 'agent'}
                <AgentSection agentName={provider.name} />
            {:else}
                <div class="url-and-key-row">
                    <div class="url-field">
                        <label class="url-label" for={`provider-url-${index}`}>{t('settings.provider.url')}</label>
                        <input id={`provider-url-${index}`} type="text" bind:value={provider.url} placeholder={urlPlaceholder} oninput={() => onDirty?.()} onclick={(e) => e.stopPropagation()} aria-label={t('settings.provider.url')} {...frozen} />
                    </div>
                    <div class="api-key-field">
                        <label class="api-key-label" for={`provider-key-${index}`}>{t('settings.provider.apiKey')} <span class="optional-text">{t('settings.provider.optional')}</span></label>
                        <input
                            id={`provider-key-${index}`}
                            type="password"
                            bind:value={provider.api_key}
                            placeholder={t('settings.provider.apiKeyPlaceholder')}
                            onclick={(e) => e.stopPropagation()}
                            onchange={() => onDirty?.()}
                            {...frozen}
                        />
                    </div>
                </div>

                <div class="details-actions">
                    <button type="button" class="btn-fetch" onclick={onFetchModels} disabled={provider.fetchingModels || needsUrl || locked} title={locked ? t('settings.provider.lockedHint') : t('settings.provider.fetchHint')} aria-describedby={locked ? lockedNoticeId : (needsUrl ? `provider-url-required-${index}` : undefined)}>
                        {#if provider.fetchingModels}
                            <Spinner decorative />
                            {t('settings.provider.fetching')}
                        {:else}
                            <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
                                <path d="M8 2v4M8 10v4M2 8h4M10 8h4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
                            </svg>
                            {t('settings.provider.fetchModels')}
                        {/if}
                    </button>
                    <button type="button" class="btn-test" onclick={onTestConnection} disabled={provider.testingConnection || needsUrl || locked} title={locked ? t('settings.provider.lockedHint') : t('settings.provider.testHint')} aria-describedby={locked ? lockedNoticeId : (needsUrl ? `provider-url-required-${index}` : undefined)}>
                        {#if provider.testingConnection}
                            <Spinner decorative />
                            {t('settings.provider.testing')}
                        {:else}
                            <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
                                <path d="M2 8l4 4L14 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                            </svg>
                            {t('settings.provider.testConnection')}
                        {/if}
                    </button>
                    {#if needsUrl}
                        <span id={`provider-url-required-${index}`} class="actions-hint">{t('settings.provider.urlRequiredHint')}</span>
                    {/if}
                </div>
                {#if provider.fetchError}
                    <div class="fetch-error">
                        <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
                            <circle cx="8" cy="8" r="6" stroke="currentColor" stroke-width="1.5"/>
                            <path d="M8 5v4M8 10v1" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
                        </svg>
                        {provider.fetchError}
                    </div>
                {/if}
                {#if provider.testResult}
                    <div class={["test-result", (provider.testResult.success) && 'test-success', (!provider.testResult.success) && 'test-failure']}>
                        {#if provider.testResult.success}
                            <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
                                <circle cx="8" cy="8" r="6" stroke="currentColor" stroke-width="1.5"/>
                                <path d="M5 8l2 2 4-4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                            </svg>
                        {:else}
                            <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
                                <circle cx="8" cy="8" r="6" stroke="currentColor" stroke-width="1.5"/>
                                <path d="M6 6l4 4M10 6l-4 4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
                            </svg>
                        {/if}
                        {provider.testResult.message}
                    </div>
                {/if}
                <div class="provider-options">
                    <div class="option-row">
                        <div class="option-label-group">
                            <label class="option-label" for={`provider-interface-${index}`}>{t('settings.provider.interface')}</label>
                            <HelpIcon label={t('settings.provider.interface')} text={t('settings.provider.interfaceHelp')} />
                        </div>
                        <select
                            id={`provider-interface-${index}`}
                            class="option-select"
                            bind:value={provider.interface}
                            onchange={() => onDirty?.()}
                            onclick={(e) => e.stopPropagation()}
                            aria-label={t('settings.provider.interface')}
                            {...frozen}
                        >
                            {#each providerInterfaceOptions() as opt (opt.value)}
                                <option value={opt.value}>{opt.label}</option>
                            {/each}
                        </select>
                    </div>
                    <div class="option-row">
                        <div class="option-label-group">
                            <label class="option-label" for={`concurrency-${index}`}>{t('settings.provider.concurrency')}</label>
                            <HelpIcon label={t('settings.provider.concurrency')} text={t('settings.provider.concurrencyHelp')} />
                        </div>
                        <input id={`concurrency-${index}`} type="number" bind:value={provider.concurrency} min="1" max="20" class="option-input" onchange={() => onDirty?.()} {...frozen} />
                    </div>
                    <div class="option-row">
                        <div class="option-label-group">
                            <label class="option-label" for={`max-rps-${index}`}>{t('settings.provider.maxRps')}</label>
                            <HelpIcon label={t('settings.provider.maxRps')} text={t('settings.provider.maxRpsHelp')} />
                        </div>
                        <input id={`max-rps-${index}`} type="number" min="0" step="1" bind:value={provider.max_requests_per_second} class="option-input" onchange={() => onDirty?.()} {...frozen} />
                    </div>
                    <div class="option-row">
                        <div class="option-label-group">
                            <label class="option-label" for={`stream-idle-${index}`}>{t('settings.provider.streamIdle')}</label>
                            <HelpIcon label={t('settings.provider.streamIdle')} text={t('settings.provider.streamIdleHelp')} />
                        </div>
                        <input id={`stream-idle-${index}`} type="number" min="0" step="1" bind:value={provider.stream_idle_seconds} class="option-input" onchange={() => onDirty?.()} {...frozen} />
                    </div>
                </div>

                <ModelList
                    models={provider.models}
                    onAdd={onAddModel}
                    onRemove={onRemoveModel}
                    {currencySymbol}
                    {index}
                    {locked}
                    {lockedNoticeId}
                    onDirty={onDirty}
                />

                <PricingSection {provider} {currencySymbol} {index} {locked} {lockedNoticeId} onDirty={onDirty} />
            {/if}
        </div>
    {/if}
</div>

<style>
    .provider-card {
        background: var(--color-surface-2);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        overflow: hidden;
        transition: border-color var(--dur-base), opacity var(--dur-base);
    }
    .provider-card.dragging {
        opacity: 0.4;
    }
    .provider-card-header {
        display: flex;
        align-items: center;
        gap: 8px;
        padding: 10px 12px;
        cursor: pointer;
        user-select: none;
    }
    .provider-card-header:hover {
        background: var(--color-surface-1);
    }
    .reorder-buttons {
        display: flex;
        align-items: center;
        gap: 2px;
        flex-shrink: 0;
    }
    .btn-drag-handle {
        display: flex;
        align-items: center;
        justify-content: center;
        width: 20px;
        height: 24px;
        color: var(--color-text-secondary);
        opacity: 0.4;
        background: none;
        border: none;
        cursor: grab;
        padding: 0;
    }
    .btn-drag-handle:hover {
        opacity: 0.8;
    }
    .provider-title-section {
        flex: 1;
        min-width: 0;
    }
    .provider-title-main {
        display: flex;
        align-items: center;
        gap: 6px;
    }
    .agent-icon {
        display: flex;
        align-items: center;
        color: var(--color-status-purple);
        flex-shrink: 0;
    }
    .provider-display-name {
        font-size: var(--text-base);
        font-weight: 600;
        white-space: nowrap;
        overflow: hidden;
        text-overflow: ellipsis;
    }
    .provider-actions {
        display: flex;
        align-items: center;
        gap: 6px;
        flex-shrink: 0;
    }
    .btn-remove-provider {
        display: flex;
        align-items: center;
        justify-content: center;
        width: 24px;
        height: 24px;
        color: var(--color-text-secondary);
        background: none;
        border: none;
        border-radius: var(--radius-sm);
        cursor: pointer;
    }
    .btn-remove-provider:hover {
        opacity: 1;
        background: var(--color-status-red-dark);
        color: var(--color-btn-text);
    }
    .btn-expand {
        display: flex;
        align-items: center;
        justify-content: center;
        width: 24px;
        height: 24px;
        color: var(--color-text-secondary);
        background: none;
        border: none;
        border-radius: var(--radius-sm);
        cursor: pointer;
    }
    .btn-expand:hover {
        opacity: 1;
        background: var(--color-surface-1);
    }
    .btn-expand svg.expanded {
        transform: rotate(180deg);
    }
    .provider-details {
        padding: 0 12px 12px;
        border-top: 1px solid var(--color-border);
    }
    .url-and-key-row {
        display: grid;
        grid-template-columns: 1fr 1fr;
        gap: 8px;
        margin-top: 12px;
    }

    @media (max-width: 600px) {
        .url-and-key-row {
            grid-template-columns: 1fr;
        }
    }
    .url-field,
    .api-key-field {
        display: flex;
        flex-direction: column;
        gap: 4px;
    }
    .url-label,
    .api-key-label {
        font-size: var(--text-xs);
        color: var(--color-text-secondary);
    }
    .optional-text {
        font-size: var(--text-2xs);
        opacity: 0.6;
    }
    .url-field input,
    .api-key-field input {
        font-size: var(--text-sm);
        padding: 6px 8px;
        background: var(--color-surface-1);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-sm);
        color: var(--color-text-primary);
    }
    .url-field input:focus,
    .api-key-field input:focus {
        outline: none;
        border-color: var(--color-accent);
    }

    .details-actions {
        display: flex;
        gap: 6px;
        margin-top: 10px;
        flex-wrap: wrap;
        align-items: center;
    }
    /* The reason the two actions are dead, next to them: a tooltip there would need a hover, and a disabled
       control is exactly what the pointer is not meant to reach. */
    .actions-hint {
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
    }
    .btn-fetch,
    .btn-test {
        display: flex;
        align-items: center;
        gap: 4px;
        font-size: var(--text-xs);
        padding: 4px 10px;
        border-radius: var(--radius-sm);
        border: 1px solid var(--color-border);
        background: var(--color-surface-1);
        color: var(--color-text-primary);
    }
    .btn-fetch:hover:not(:disabled),
    .btn-test:hover:not(:disabled) {
        border-color: var(--color-text-secondary);
    }
    .fetch-error {
        display: flex;
        align-items: center;
        gap: 6px;
        margin-top: 8px;
        padding: 6px 8px;
        font-size: var(--text-xs);
        color: var(--color-status-red);
        background: rgb(from var(--color-status-red) r g b / 0.1);
        border-radius: var(--radius-sm);
    }
    .test-result {
        display: flex;
        align-items: center;
        gap: 6px;
        margin-top: 8px;
        padding: 6px 8px;
        font-size: var(--text-xs);
        border-radius: var(--radius-sm);
    }
    .test-result.test-success {
        color: var(--color-status-green);
        background: rgb(from var(--color-status-green) r g b / 0.1);
    }
    .test-result.test-failure {
        color: var(--color-status-red);
        background: rgb(from var(--color-status-red) r g b / 0.1);
    }
    .provider-options {
        margin-top: 10px;
        padding: 8px 10px;
        background: var(--color-surface-1);
        border-radius: var(--radius-sm);
        border: 1px solid var(--color-border);
    }
    .option-row {
        display: flex;
        align-items: center;
        gap: 10px;
    }
    .provider-options .option-row + .option-row {
        margin-top: 8px;
    }
    .option-label-group {
        display: flex;
        align-items: center;
        gap: 4px;
        flex: 1;
    }
    .option-label {
        font-size: var(--text-xs);
        color: var(--color-text-secondary);
    }
    .option-input {
        width: 60px;
        font-size: var(--text-sm);
        padding: 3px 6px;
        background: var(--color-surface-2);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-sm);
        color: var(--color-text-primary);
        text-align: center;
    }
    .option-input:focus {
        outline: none;
        border-color: var(--color-accent);
    }
    .option-select {
        min-width: 140px;
        font-size: var(--text-sm);
        padding: 3px 6px;
        background: var(--color-surface-2);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-sm);
        color: var(--color-text-primary);
    }
    .option-select:focus {
        outline: none;
        border-color: var(--color-accent);
    }
</style>
