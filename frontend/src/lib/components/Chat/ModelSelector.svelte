<script lang="ts">
    import { Z } from '$lib/constants/z-layers';
    import type { Provider } from '$lib/types';
    import { AGENT_URL_PREFIX } from '$lib/types';
    import { getModelName, getProviderDisplayName, providerRef, displayModelName } from '$lib/utils/providers';
    import { t } from '$lib/i18n';
    import { useClickOutside } from '$lib/composables/use-click-outside.svelte';
    import { fetchModels } from '$lib/api';

    interface Props {
        providers: Provider[];
        currentModel: string;
        currentUrl: string;
        currentReasoningEffort?: string;
        onSelect: (providerName: string, modelName: string, providerUrl: string, reasoningEffort?: string) => void;
    }

    let { providers, currentModel, currentUrl, currentReasoningEffort = '', onSelect }: Props = $props();

    let selectedProviderUrl = $state('');
    let providerDropdownOpen = $state(false);
    let modelDropdownOpen = $state(false);

    // Seed-on-change: picking another provider writes this field, so it cannot be derived from the prop.
    $effect(() => {
        selectedProviderUrl = currentUrl || '';
    });

    let providerTriggerEl: HTMLButtonElement | null = $state(null);
    let modelTriggerEl: HTMLButtonElement | null = $state(null);

    let providerRect = $state<{ top: number; left: number } | null>(null);
    let modelRect = $state<{ top: number; left: number } | null>(null);

    let selectedProvider = $derived(
        providers.find(p => p.url === selectedProviderUrl) ||
        providers.find(p => p.url === currentUrl) ||
        providers[0] ||
        null
    );

    /** resolveModelInfo reads a name and an effort from one model entry, which arrives as a string or as an
     * object. */
    function resolveModelInfo(m: string | { name: string; reasoning_effort?: string }): { name: string; effort: string } {
        return {
            name: typeof m === 'string' ? m : m.name,
            effort: (typeof m === 'object' && m.reasoning_effort) ? m.reasoning_effort : 'default',
        };
    }

    let availableModels = $derived(
        (() => {
            if (!selectedProvider?.models.length) return [];
            const pairs = new Map<string, { name: string; effort: string }>();
            for (const m of selectedProvider.models) {
                const info = resolveModelInfo(m);
                if (!info.name.trim()) continue;
                const key = `${info.name}|${info.effort}`;
                if (!pairs.has(key)) {
                    pairs.set(key, info);
                }
            }
            return Array.from(pairs.values())
                .toSorted((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: 'base' }) || a.effort.localeCompare(b.effort));
        })()
    );

    let activeProviders = $derived(
        // An agent from an older server reports no models list, so it reads as empty.
        providers.filter(p => (p.models?.length ?? 0) > 0)
    );

    let hasAgentProvider = $derived(
        providers.some(p => p.kind === 'agent' || p.url.startsWith(AGENT_URL_PREFIX))
    );

    let agentProvider = $derived(
        providers.find(p => p.kind === 'agent' || p.url.startsWith(AGENT_URL_PREFIX)) || null
    );

    let selectableCount = $derived(
        activeProviders.length + (hasAgentProvider ? 1 : 0)
    );

    let isAgentSelected = $derived(
        selectedProviderUrl.startsWith(AGENT_URL_PREFIX)
    );

    let agentModels = $state<Array<{ name: string; context_window?: number }>>([]);
    let agentModelsLoading = $state(false);
    let lastFetchedAgentUrl = $state('');

    async function fetchAgentModels(url: string) {
        if (!url.startsWith(AGENT_URL_PREFIX) || agentModelsLoading || url === lastFetchedAgentUrl) return;
        lastFetchedAgentUrl = url;
        agentModelsLoading = true;
        agentModels = [];
        try {
            const result = await fetchModels(url);
            if (result.models && result.models.length > 0) {
                agentModels = result.models;
            }
        } catch (e) {
            console.error('Failed to fetch agent models:', e);
        } finally {
            agentModelsLoading = false;
        }
    }

    $effect(() => {
        const url = selectedProviderUrl;
        if (url.startsWith(AGENT_URL_PREFIX)) {
            fetchAgentModels(url);
        } else {
            agentModels = [];
            lastFetchedAgentUrl = '';
        }
    });

    $effect(() => {
        if (currentModel && providers.length > 0) {
            // The provider URL is overridden only when the provider behind currentUrl does not have the
            // model, because several providers can carry the same model name.
            const currentProvider = providers.find(p => p.url === currentUrl);
            const hasModel = currentProvider?.models.some(m => (typeof m === 'string' ? m : m.name) === currentModel);
            if (!hasModel) {
                const providerWithModel = providers.find(p => p.models.some(m => (typeof m === 'string' ? m : m.name) === currentModel));
                if (providerWithModel && providerWithModel.url !== selectedProviderUrl) {
                    selectedProviderUrl = providerWithModel.url;
                }
            }
        }
    });

    function getRect(el: HTMLElement | null): { top: number; left: number } | null {
        if (!el) return null;
        const r = el.getBoundingClientRect();
        return { top: r.bottom + 6, left: r.left };
    }

    // The dropdown is measured after it renders, and adjusted when it would overflow.
    function adjustDropdownPosition(portalClass: string, triggerEl: HTMLElement | null, rect: { top: number; left: number } | null, setRect: (r: { top: number; left: number } | null) => void) {
        if (!triggerEl || !rect) return;
        const portal = document.querySelector(portalClass);
        if (!portal) return;
        const triggerTop = triggerEl.getBoundingClientRect().top;
        const dropdownHeight = portal.getBoundingClientRect().height;
        const dropdownWidth = portal.getBoundingClientRect().width;
        const viewportHeight = window.visualViewport?.height || window.innerHeight;
        const viewportWidth = window.visualViewport?.width || window.innerWidth;
        let top = rect.top;
        let left = rect.left;
        // Flip above if not enough space below
        const spaceBelow = viewportHeight - (triggerTop + triggerEl.getBoundingClientRect().height);
        if (spaceBelow < dropdownHeight + 12) {
            top = triggerTop - dropdownHeight - 6;
        }
        // Shift left if overflowing right edge
        if (left + dropdownWidth > viewportWidth - 8) {
            left = viewportWidth - dropdownWidth - 8;
        }
        // The left edge never goes negative.
        if (left < 8) left = 8;
        setRect({ top, left });
    }

    function toggleProviderDropdown() {
        if (!providerDropdownOpen) {
            providerRect = getRect(providerTriggerEl);
            modelDropdownOpen = false;
        }
        providerDropdownOpen = !providerDropdownOpen;
    }

    function toggleModelDropdown() {
        if (!modelDropdownOpen) {
            modelRect = getRect(modelTriggerEl);
            providerDropdownOpen = false;
        }
        modelDropdownOpen = !modelDropdownOpen;
    }

    function selectProvider(provider: Provider) {
        selectedProviderUrl = provider.url;
        providerDropdownOpen = false;
        let modelToSelect: { name: string; effort: string } | null = null;
        if ((provider.models?.length ?? 0) > 0) {
            modelToSelect = resolveModelInfo(provider.models[0]);
        }
        if (modelToSelect) {
            onSelect(providerRef(provider), modelToSelect.name, provider.url, modelToSelect.effort);
        }
    }

    function selectAgent() {
        const agentProvider = providers.find(p => p.kind === 'agent' || p.url.startsWith(AGENT_URL_PREFIX));
        if (!agentProvider) return;
        selectedProviderUrl = agentProvider.url;
        providerDropdownOpen = false;
        modelDropdownOpen = false;
        // An agent with static models gets one at once.
        if ((agentProvider.models?.length ?? 0) > 0) {
            onSelect(providerRef(agentProvider), getModelName(agentProvider.models[0]), agentProvider.url);
        } else {
            // With no static models the placeholder name is sent so the parent updates selectedUrl. The
            // $effect below selects the real model once the dynamic list arrives.
            onSelect(providerRef(agentProvider), getProviderDisplayName(agentProvider, providers), agentProvider.url);
        }
        // The fetch starts here; the $effect below does the auto-select.
        fetchAgentModels(agentProvider.url);
    }

    $effect(() => {
        if (agentModels.length > 0 && isAgentSelected) {
            const agentProvider = providers.find(p => p.url === selectedProviderUrl);
            if (!agentProvider) return;
            // The first fetched model is the fallback, and only when nothing valid is selected.
            if (!currentModel || currentModel === getProviderDisplayName(agentProvider, providers)) {
                onSelect(providerRef(agentProvider), agentModels[0].name, agentProvider.url);
            }
        }
    });

    function selectModel(modelName: string, reasoningEffort?: string) {
        if (!selectedProvider) return;
        onSelect(providerRef(selectedProvider), modelName, selectedProvider.url, reasoningEffort);
        modelDropdownOpen = false;
    }

    function handleProviderKeydown(e: KeyboardEvent) {
        if (e.key === 'Escape') {
            providerDropdownOpen = false;
            providerTriggerEl?.focus();
            return;
        }
        if (!providerDropdownOpen && (e.key === 'ArrowDown' || e.key === 'Enter' || e.key === ' ')) {
            e.preventDefault();
            providerDropdownOpen = true;
            modelDropdownOpen = false;
            return;
        }
        if (providerDropdownOpen && e.key === 'ArrowDown') {
            e.preventDefault();
            const options = document.querySelectorAll('.portal-provider-dropdown [role="option"]');
            const current = document.activeElement as HTMLElement;
            const idx = Array.from(options).indexOf(current as never);
            const next = options[(idx + 1) % options.length] as HTMLElement;
            next?.focus();
        }
        if (providerDropdownOpen && e.key === 'ArrowUp') {
            e.preventDefault();
            const options = document.querySelectorAll('.portal-provider-dropdown [role="option"]');
            const current = document.activeElement as HTMLElement;
            const idx = Array.from(options).indexOf(current as never);
            const prev = options[(idx - 1 + options.length) % options.length] as HTMLElement;
            prev?.focus();
        }
    }

    function handleModelKeydown(e: KeyboardEvent) {
        if (e.key === 'Escape') {
            modelDropdownOpen = false;
            modelTriggerEl?.focus();
            return;
        }
        if (!modelDropdownOpen && (e.key === 'ArrowDown' || e.key === 'Enter' || e.key === ' ')) {
            e.preventDefault();
            modelDropdownOpen = true;
            providerDropdownOpen = false;
            return;
        }
        if (modelDropdownOpen && e.key === 'ArrowDown') {
            e.preventDefault();
            const options = document.querySelectorAll('.portal-model-dropdown [role="option"]');
            const current = document.activeElement as HTMLElement;
            const idx = Array.from(options).indexOf(current as never);
            const next = options[(idx + 1) % options.length] as HTMLElement;
            next?.focus();
        }
        if (modelDropdownOpen && e.key === 'ArrowUp') {
            e.preventDefault();
            const options = document.querySelectorAll('.portal-model-dropdown [role="option"]');
            const current = document.activeElement as HTMLElement;
            const idx = Array.from(options).indexOf(current as never);
            const prev = options[(idx - 1 + options.length) % options.length] as HTMLElement;
            prev?.focus();
        }
    }

    // Each dropdown is portalled out of this component, so its own node is a second inside region.
    useClickOutside(() => providerTriggerEl, () => { providerDropdownOpen = false; }, {
        event: 'mousedown',
        alsoInside: () => [document.querySelector('.portal-provider-dropdown')],
    });
    useClickOutside(() => modelTriggerEl, () => { modelDropdownOpen = false; }, {
        event: 'mousedown',
        alsoInside: () => [document.querySelector('.portal-model-dropdown')],
    });

    // The dropdown is measured after it renders and adjusted when it would overflow, so the frame that
    // measures it rides the dropdown element: a frame that has not run once the dropdown closed has
    // nothing left to place. The rect is read inside the frame, never outside it — the adjustment writes a
    // new rect, and subscribing to that write would place the dropdown again on every frame.
    function placeProviderDropdown() {
        const raf = requestAnimationFrame(() => {
            adjustDropdownPosition('.portal-provider-dropdown', providerTriggerEl, providerRect, (r) => { providerRect = r; });
        });
        return () => cancelAnimationFrame(raf);
    }

    function placeModelDropdown() {
        const raf = requestAnimationFrame(() => {
            adjustDropdownPosition('.portal-model-dropdown', modelTriggerEl, modelRect, (r) => { modelRect = r; });
        });
        return () => cancelAnimationFrame(raf);
    }
</script>

<div class="model-selector">
    {#if selectableCount > 1}
        <button
            type="button"
            class="selector-trigger provider-trigger"
            class:open={providerDropdownOpen}
            bind:this={providerTriggerEl}
            onclick={toggleProviderDropdown}
            onkeydown={handleProviderKeydown}
            aria-label={t('chat.model.selectProvider')}
            aria-haspopup="listbox"
            aria-expanded={providerDropdownOpen}
            title={t('chat.model.selectProvider')}
        >
            <svg width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                <rect x="2" y="2" width="12" height="12" rx="2" stroke="currentColor" stroke-width="1.5"/>
                <path d="M6 8h4M8 6v4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round"/>
            </svg>
            <span class="selector-label">
                {isAgentSelected ? (selectedProvider ? getProviderDisplayName(selectedProvider, providers) : t('settings.provider.agentFallback')) : (selectedProvider ? getProviderDisplayName(selectedProvider, providers) : t('settings.provider.providerFallback'))}
            </span>
            <svg class="chevron" width="10" height="10" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                <path d="M4 6l4 4 4-4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
            </svg>
        </button>
    {/if}

    {#if !isAgentSelected || agentModelsLoading || agentModels.length > 0}
        <button
            type="button"
            class="selector-trigger model-trigger"
            class:open={modelDropdownOpen}
            bind:this={modelTriggerEl}
            onclick={toggleModelDropdown}
            onkeydown={handleModelKeydown}
            aria-label={t('chat.model.selectModel')}
            aria-haspopup="listbox"
            aria-expanded={modelDropdownOpen}
            title={t('chat.model.selectModel')}
        >
            <svg width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                <path d="M2 5l6-3 6 3v6l-6 3-6-3V5z" stroke="currentColor" stroke-width="1.5" stroke-linejoin="round"/>
                <line x1="8" y1="8" x2="8" y2="14" stroke="currentColor" stroke-width="1.5"/>
                <line x1="2" y1="5" x2="8" y2="8" stroke="currentColor" stroke-width="1.5"/>
                <line x1="14" y1="5" x2="8" y2="8" stroke="currentColor" stroke-width="1.5"/>
            </svg>
            <span class="selector-label model-name" class:current={!!currentModel}>
                {isAgentSelected && agentModelsLoading ? t('chat.common.loading') : (currentModel ? displayModelName(currentModel) : t('chat.model.selectModel'))}
            </span>
            <svg class="chevron" width="10" height="10" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                <path d="M4 6l4 4 4-4" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
            </svg>
        </button>
    {/if}
</div>

{#snippet selectedTick()}
    <svg width="12" height="12" viewBox="0 0 16 16" fill="none" aria-hidden="true">
        <path d="M3 8l4 4 6-8" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/>
    </svg>
{/snippet}

<!-- The provider dropdown, in shadow DOM to escape overflow clipping -->
{#if providerDropdownOpen && providerRect}
    <svelte:element this={"div"} {@attach placeProviderDropdown} class="portal-provider-dropdown" role="listbox" aria-label={t('chat.model.selectProvider')} style="position:fixed;top:{providerRect.top}px;left:{providerRect.left}px;z-index:{Z.overlay};min-width:180px;max-height:320px;overflow-y:auto;background:var(--color-surface-1);border:1px solid var(--color-border);border-radius:var(--radius-md);box-shadow:var(--shadow-popover);padding:4px;">
        {#if hasAgentProvider}
            <button type="button" class="provider-option provider-option-agent" class:active={isAgentSelected} onclick={selectAgent} role="option" aria-selected={isAgentSelected}>
                <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
                    <rect x="3" y="5" width="10" height="8" rx="1.5" stroke="currentColor" stroke-width="1.5"/>
                    <circle cx="6" cy="9" r="1" fill="currentColor"/>
                    <circle cx="10" cy="9" r="1" fill="currentColor"/>
                </svg>
                <span class="provider-name">{agentProvider ? getProviderDisplayName(agentProvider, providers) : t('settings.provider.agentFallback')}</span>
                {#if isAgentSelected}
                    {@render selectedTick()}
                {/if}
            </button>
        {/if}
        {#each activeProviders as provider}
            <button type="button" class="provider-option" class:active={provider.url === selectedProviderUrl} onclick={() => selectProvider(provider)} role="option" aria-selected={provider.url === selectedProviderUrl}>
                <span class="provider-name">{getProviderDisplayName(provider, providers)}</span>
                <span class="model-count">{t('chat.model.count', { count: provider.models.length })}</span>
                {#if provider.url === selectedProviderUrl}
                    {@render selectedTick()}
                {/if}
            </button>
        {/each}
    </svelte:element>
{/if}

{#if modelDropdownOpen && modelRect}
    <svelte:element this={"div"} {@attach placeModelDropdown} class="portal-model-dropdown" role="listbox" aria-label={t('chat.model.selectModel')} style="position:fixed;top:{modelRect.top}px;left:{modelRect.left}px;z-index:{Z.overlay};min-width:180px;max-height:320px;overflow-y:auto;background:var(--color-surface-1);border:1px solid var(--color-border);border-radius:var(--radius-md);box-shadow:var(--shadow-popover);padding:4px;">
        {#if isAgentSelected}
            {#if agentModelsLoading}
                <div class="empty">{t('chat.model.loadingModels')}</div>
            {:else if agentModels.length === 0}
                <div class="empty">{t('chat.model.none')}</div>
            {:else}
                {#each agentModels as m}
                    {@const isActive = m.name === currentModel}
                    <button type="button" class="model-option" class:active={isActive} onclick={() => selectModel(m.name)} role="option" aria-selected={isActive}>
                        <span class="option-name">{m.name}</span>
                        {#if isActive}
                            {@render selectedTick()}
                        {/if}
                    </button>
                {/each}
            {/if}
        {:else if availableModels.length === 0}
            <div class="empty">{t('chat.model.none')}</div>
        {:else}
            {#each availableModels as m}
                {@const isActive = m.name === currentModel && m.effort === (currentReasoningEffort || 'default')}
                <button type="button" class="model-option" class:active={isActive} onclick={() => selectModel(m.name, m.effort)} role="option" aria-selected={isActive}>
                    <span class="option-name">{m.name}</span>
                    {#if m.effort && m.effort !== 'default'}
                        <span class="effort-badge">{m.effort}</span>
                    {/if}
                    {#if isActive}
                        {@render selectedTick()}
                    {/if}
                </button>
            {/each}
        {/if}
    </svelte:element>
{/if}

<style>
    .model-selector {
        display: flex;
        align-items: center;
        flex-wrap: wrap;
        gap: 4px;
    }

    .selector-trigger {
        display: inline-flex;
        align-items: center;
        gap: 4px;
        padding: 3px 8px;
        border-radius: var(--radius-lg);
        border: 1px solid var(--color-border);
        background: var(--color-surface-2);
        color: var(--color-text-secondary);
        font-size: var(--text-xs);
        font-family: inherit;
        cursor: pointer;
        transition: all var(--dur-base) ease;
        white-space: nowrap;
    }
    .selector-trigger:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
        border-color: var(--color-accent);
    }
    .selector-trigger.open {
        background: var(--color-surface-3);
        border-color: var(--color-accent);
        color: var(--color-text-primary);
    }
    .selector-label {
        max-width: 140px;
        overflow: hidden;
        text-overflow: ellipsis;
    }
    .selector-label.current {
        font-weight: 600;
        color: var(--color-text-primary);
    }
    .provider-trigger .selector-label {
        max-width: 100px;
    }

    .chevron {
        transition: transform var(--dur-base) ease;
        flex-shrink: 0;
    }
    .selector-trigger.open .chevron {
        transform: rotate(180deg);
    }

    .empty {
        padding: 12px 16px;
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
        text-align: center;
    }

    .provider-option {
        display: flex;
        align-items: center;
        gap: 6px;
        width: 100%;
        padding: 6px 8px;
        border-radius: var(--radius-sm);
        border: none;
        background: none;
        color: var(--color-text-primary);
        font-size: var(--text-xs);
        font-family: inherit;
        cursor: pointer;
        text-align: left;
        transition: background var(--dur-fast) ease;
    }
    .provider-option:hover {
        opacity: 1;
        background: var(--color-surface-3);
    }
    .provider-option-agent {
        color: var(--color-status-purple);
    }
    .provider-option-agent:hover {
        opacity: 1;
        background: rgb(from var(--color-status-purple) r g b / 0.08);
    }
    .provider-option-agent.active {
        background: rgb(from var(--color-status-purple) r g b / 0.1);
        color: var(--color-status-purple);
    }
    .provider-option.active {
        background: color-mix(in srgb, var(--color-accent) 10%, transparent);
        color: var(--color-accent);
    }
    .provider-name {
        flex: 1;
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
        font-weight: 500;
    }
    .model-count {
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
        flex-shrink: 0;
    }

    .model-option {
        display: flex;
        align-items: center;
        gap: 6px;
        width: 100%;
        padding: 6px 8px;
        border-radius: var(--radius-sm);
        border: none;
        background: none;
        color: var(--color-text-primary);
        font-size: var(--text-xs);
        font-family: inherit;
        cursor: pointer;
        text-align: left;
        transition: background var(--dur-fast) ease;
    }
    .model-option:hover {
        opacity: 1;
        background: var(--color-surface-3);
    }
    .model-option.active {
        background: color-mix(in srgb, var(--color-accent) 10%, transparent);
        color: var(--color-accent);
    }
    .option-name {
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
    }
    .effort-badge {
        font-size: var(--text-2xs);
        font-weight: 600;
        text-transform: uppercase;
        letter-spacing: 0.04em;
        color: var(--color-text-tertiary);
        background: var(--color-surface-3);
        padding: 1px 5px;
        border-radius: var(--radius-sm);
        flex-shrink: 0;
        margin-left: 4px;
    }
</style>
