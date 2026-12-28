<script lang="ts">
    
    import { tick } from 'svelte';
    import type { Config, Project, ProjectUpdates, Provider, Task } from '$lib/types';
    import { isAgentProvider } from '$lib/types';
    import { getModelName, getProviderDisplayName, providerRef } from '$lib/utils/providers';
    import { t } from '$lib/i18n';
    import { formatMB, usdSymbol } from '$lib/utils/format';
    import { CA_DOWNLOAD, updateConfig, fetchModels as fetchModelsApi, testConnection as testConnectionApi, testMCPServer, updateProject } from '$lib/api';
    import { appStore, dialogStore, uiStore } from '$lib/stores';
    import { useIsMobile } from '$lib/composables/use-is-mobile.svelte';
    import BaseModal from './BaseModal.svelte';
    import TaskDefaults from './ConfigModal/TaskDefaults.svelte';
    import ProjectDefaults from './ConfigModal/ProjectDefaults.svelte';
    import type { ProviderDraft } from './ConfigModal/drafts';
    import { emptySampling, samplingFromConfig, samplingPayload } from './ConfigModal/drafts';
    import PreferencesTab from './ConfigModal/PreferencesTab.svelte';
    import ProviderCard from './ConfigModal/ProviderCard.svelte';
    import ExtensionsTab from './ConfigModal/ExtensionsTab.svelte';
    import MCPTab from './ConfigModal/MCPTab.svelte';
    import type { MCPServerDraft } from './ConfigModal/mcp-drafts';
    import {
        buildMCPServers,
        newMCPServerDraft,
        mcpServerPayload,
        mcpServersPayload,
        validateMCPServers,
    } from './ConfigModal/mcp-drafts';
    import { projectMCPServerIDs, selectableMCPServers } from '$lib/utils/mcp-project';
    import PasskeysSection from './ConfigModal/PasskeysSection.svelte';
    import SessionsSection from './ConfigModal/SessionsSection.svelte';
    import ApiTokensSection from './ConfigModal/ApiTokensSection.svelte';
    import UpdatesSection from './ConfigModal/UpdatesSection.svelte';
    import EmptyState from './EmptyState.svelte';
    import Icon from './Icon.svelte';
    import mikeLogo from '$lib/assets/icons/mike.svg?raw';
    import folderIcon from '$lib/assets/icons/folder.svg?raw';
    import closeIcon from '$lib/assets/icons/close.svg?raw';
    import { checkNow, type UpdateOutcome } from '$lib/services/app-update';
    import { updateCheck } from '$lib/services/update-check.svelte';
    import fsExitIcon from '$lib/assets/icons/fullscreen-exit.svg?raw';
    import fsEnterIcon from '$lib/assets/icons/fullscreen-enter.svg?raw';

    let { config, onClose, onSaved, onSignOut, onOpenCreatedExtension }: { config: Config | null; onClose: () => void; onSaved: () => void; onSignOut?: () => void | Promise<void>; /** The Extensions tab created an extension with its project and its first started task; the shell that owns the address bar opens that task. */ onOpenCreatedExtension?: (project: Project, task: Task) => void } = $props();

    // The pairing watch in PasskeysSection can land a row in SessionsSection's list, and the two are
    // siblings: the parent carries the re-read across.
    let sessionsSection = $state<{ reload: () => void } | null>(null);

    let workerProvider = $state('');
    let workerModel = $state('');
    let utilityProvider = $state('');
    let utilityModel = $state('');
    // The agent model lists fetched for the Primary Providers rows; empty for LLM providers.
    let workerAgentModels = $state.raw<Array<{ name: string }>>([]);
    let workerAgentModelsLoading = $state(false);
    let utilityAgentModels = $state.raw<Array<{ name: string }>>([]);
    let utilityAgentModelsLoading = $state(false);
    let defaultAutoCommit = $state(false);
    let defaultAutoMerge = $state(true);
    let defaultSubtasksAutoMerge = $state(true);
    let defaultOperatingMode = $state('act');
    let defaultMaxFailedTurns = $state(3);
    let defaultAutoSummarizeThreshold = $state(90);
    let runSiblingsParallel = $state(false);
    let reclaimIdleSandbox = $state(false);
    let unpinLLMSlots = $state(false);
    let loopBreaker = $state(false);
    // Keyboard shortcut bindings (undefined = default, "" = disabled). The Save payload always sends both
    // bindings, because an absent one resets to the default.
    let keyboardCreateTask = $state<string | undefined>(undefined);
    let keyboardCreateTaskSubmit = $state<string | undefined>(undefined);
    let keyboardOpenTerminal = $state<string | undefined>(undefined);
    let keyboardStartTask = $state<string | undefined>(undefined);
    let keyboardToggleFullscreen = $state<string | undefined>(undefined);
    let keyboardMultiSelectClick = $state<string | undefined>(undefined);
    let keyboardHideHints = $state(false);
    let hideModelBadge = $state(false);
    // null means "nobody has answered yet", which is not false: the first-run question is owed until this
    // holds an answer, so an unrelated Save must not write a false of its own.
    let updateCheckEnabled = $state<boolean | null>(null);
    let pwaName = $state('');
    let sortOldestFirst = $state(false);
    let autoMaximizeChat = $state(true);
    let autoMaximizeCodeViewer = $state(true);
    let collapseReasoning = $state(false);
    let focusOnMessages = $state(false);
    let notifyOnReview = $state(false);
    // The open project's answer to the "Assisted-by" commit trailer; absent means off.
    let commitAssistedBy = $state(false);
    // The open project's own Assisted-by line; blank asks for the server's default.
    let commitAssistedByLine = $state('');
    // The open project's own commit identity, seeded from its row. A blank half is the server's
    // identity answering, so only a half that moved is written.
    let gitAuthorName = $state('');
    let gitAuthorEmail = $state('');
    // How a finished task's work leaves this project's repository, and the draft that may follow a published
    // branch. The token is typed here and written once: a row only ever says whether one is stored.
    let pushInsteadOfMerge = $state(false);
    let githubDraftPR = $state(false);
    let githubToken = $state('');
    let githubTokenSet = $state(false);
    // Bumped when a Save writes an identity half, so the fields preview the row as saved.
    let identityRevision = $state(0);
    // The MCP registry and this project's opt-in list. Both are edited here rather than in the tab: the
    // first rides the config payload, the second the project PUT.
    let mcpServers = $state<MCPServerDraft[]>([]);
    let projectMCPOpts = $state.raw<string[]>([]);
    let _mcpUidCounter = 0;
    // MIKE_RESTRICT_MCP: the registry is shown read-only and leaves the save payload entirely, because the
    // server refuses any write that would change it. A project's own enable list is untouched.
    const mcpLocked = $derived(config?.mcp_restricted === true);
    // The operator's provider file: the list is read-only and leaves the save payload, because the server
    // refuses a write to it. The two default model pairs stay writable — a person's own choice outranks the
    // pair the file seeds.
    const providersLocked = $derived(config?.providers_restricted === true);
    const providersLockedNoticeId = 'providers-locked';
    let loading = $state(false);
    let error = $state('');

    // The modal is mounted per open, so the tab the opener asked for is read once here. The Project
    // Defaults tab is hidden without a project, so it cannot be the tab asked for.
    let requestedTab = uiStore.settingsTab ?? 'providers';
    if (requestedTab === 'project-defaults' && !appStore.selectedProject) requestedTab = 'providers';
    let activeTab = $state<string>(requestedTab);

    let hasChanges = $state(false);
    function markDirty() {
        hasChanges = true;
    }

    // The currency symbol of the pricing inputs, in the active language ("$", "US$", "$US"). It is a
    // $derived, not a value taken once at init: the locale can change while this modal is open, and a
    // snapshot would keep showing the symbol of the language the person left.
    const currencySymbol = $derived(usdSymbol());

    /** isAgentDraft marks a row the server derives from an installed agent extension, not one the person
     * typed. */
    function isAgentDraft(p: ProviderDraft): boolean {
        return p.kind === 'agent';
    }

    /** findProviderByRef answers the provider draft a reference string names. */
    function findProviderByRef(ref: string) {
        if (!ref) return null;
        return providers.find(p => providerRef(p) === ref) || null;
    }

    let providers = $state<ProviderDraft[]>([]);
    let _providerUidCounter = 0;

    /** newProviderUid is the list key of a provider row the server has no id for yet. */
    function newProviderUid(): string {
        return `new-${++_providerUidCounter}-${Date.now()}`;
    }

    function buildProviderDraft(p: Provider): ProviderDraft {
        const isAgent = isAgentProvider(p);
        const draft: ProviderDraft = {
            uid: isAgent ? (p.name || p.url) : p.id ? String(p.id) : newProviderUid(),
            id: p.id || 0,
            name: p.name || '',
            ...p,
            kind: isAgent ? 'agent' : (p.kind || 'llm'),
            interface: p.interface || 'openai',
            api_key: p.api_key || '',
            concurrency: p.concurrency || 1,
            max_requests_per_second: p.max_requests_per_second || 0,
            stream_idle_seconds: p.stream_idle_seconds || 0,
            input_price: p.input_price || 0,
            output_price: p.output_price || 0,
            cache_read_price: p.cache_read_price || 0,
            cache_write_price: p.cache_write_price || 0,
            power_consumption_w: p.power_consumption_w || 0,
            electricity_cost_per_kwh: p.electricity_cost_per_kwh || 0,
            fetchingModels: false,
            fetchError: '',
            expanded: false,
            testingConnection: false,
            testResult: null,
            agent_config_dir: isAgent ? (p.agent_config_dir || '') : undefined,
            models: isAgent ? [] : (p.models || []).map(m => {
                // A model is stored either as a bare name or as an object with the name, reasoning_effort
                // and the rest.
                if (typeof m === 'string') {
                    return { name: m, readonly: false, reasoning_effort: 'default' as const, context_window: null, input_price: null, output_price: null, cache_read_price: null, cache_write_price: null, power_consumption_w: null, sampling: emptySampling() };
                }
                return {
                    name: m.name,
                    readonly: false,
                    reasoning_effort: m.reasoning_effort || 'default',
                    context_window: m.context_window ?? null,
                    input_price: m.input_price ?? null,
                    output_price: m.output_price ?? null,
                    cache_read_price: m.cache_read_price ?? null,
                    cache_write_price: m.cache_write_price ?? null,
                    power_consumption_w: m.power_consumption_w ?? null,
                    sampling: samplingFromConfig(m.sampling),
                };
            }).sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: 'base' })),
        };
        return draft;
    }

    function buildProviders(cfg: Config | null): ProviderDraft[] {
        return (cfg?.providers || []).map(buildProviderDraft);
    }

    /** agentRowSignature says what the agent rows are: the enabled agent extensions, as the server derives
     *  them. Nothing the person can edit by hand, which is what makes them safe to reconcile. */
    function agentRowSignature(cfg: Config | null): string {
        return (cfg?.providers || [])
            .filter(isAgentProvider)
            .map(p => `${p.name}\u0000${p.url}\u0000${p.display_name || ''}`)
            .join(',');
    }

    /**
     * Swap the agent rows for the ones the server currently reports, leaving every LLM draft — and the
     * person's ordering of them — untouched. Agents land at the end because that is where the server puts
     * them: persisted providers first, derived ones after.
     */
    function reconcileAgentRows(cfg: Config | null): void {
        const gone = providers.filter(isAgentDraft).map(p => p.name);
        providers = [...providers.filter(p => !isAgentDraft(p)), ...(cfg?.providers || []).filter(isAgentProvider).map(buildProviderDraft)];
        // Only a pair that pointed at one of the agent rows that disappeared is cleared. An LLM provider
        // can legitimately be referenced by its legacy name — which the server still resolves but this
        // list does not contain — so "not in the list" alone is no evidence to throw away the person's
        // choice.
        if (workerProvider && gone.includes(workerProvider) && !findProviderByRef(workerProvider)) { workerProvider = ''; workerModel = ''; }
        if (utilityProvider && gone.includes(utilityProvider) && !findProviderByRef(utilityProvider)) { utilityProvider = ''; utilityModel = ''; }
    }

    // The form is synced once per dialog open: re-syncing mid-edit discards what the person typed,
    // including a new API key.
    let formSynced = false;
    let agentRows = '';
    $effect(() => {
        if (!config) return;
        if (!formSynced) {
            formSynced = true;
            workerProvider = config.worker_provider || '';
            workerModel = config.worker_model || '';
            utilityProvider = config.utility_provider || '';
            utilityModel = config.utility_model || '';
            defaultAutoCommit = config.default_auto_commit ?? false;
            defaultAutoMerge = config.default_auto_merge ?? false;
            defaultSubtasksAutoMerge = config.default_subtasks_auto_merge ?? true;
            defaultOperatingMode = config.default_operating_mode ?? 'act';
            defaultMaxFailedTurns = config.default_max_failed_turns ?? 3;
            defaultAutoSummarizeThreshold = config.default_auto_summarize_threshold ?? 90;
            runSiblingsParallel = config.run_siblings_parallel ?? false;
            reclaimIdleSandbox = config.reclaim_idle_sandbox ?? false;
            unpinLLMSlots = config.unpin_llm_slots ?? false;
            loopBreaker = config.loop_breaker ?? false;
            keyboardCreateTask = config.keyboard_shortcuts?.create_task;
            keyboardCreateTaskSubmit = config.keyboard_shortcuts?.create_task_submit;
            keyboardOpenTerminal = config.keyboard_shortcuts?.open_terminal;
            keyboardStartTask = config.keyboard_shortcuts?.start_task;
            keyboardToggleFullscreen = config.keyboard_shortcuts?.toggle_fullscreen;
            keyboardMultiSelectClick = config.keyboard_shortcuts?.multi_select_click;
            keyboardHideHints = config.keyboard_shortcuts?.hide_hints === true;
            hideModelBadge = config.hide_model_badge === true;
            updateCheckEnabled = config.update_check_enabled ?? null;
            pwaName = config.pwa_name ?? '';
            sortOldestFirst = config.sort_oldest_first === true;
            autoMaximizeChat = config.auto_maximize_chat_mobile !== false;
            collapseReasoning = config.collapse_reasoning !== false;
            focusOnMessages = config.focus_on_messages !== false;
            notifyOnReview = uiStore.notifyOnReview;
            autoMaximizeCodeViewer = uiStore.autoMaximizeCodeViewer;
            commitAssistedBy = appStore.selectedProject?.commit_assisted_by === true;
            commitAssistedByLine = appStore.selectedProject?.commit_assisted_by_line ?? '';
            gitAuthorName = appStore.selectedProject?.git_author_name ?? '';
            gitAuthorEmail = appStore.selectedProject?.git_author_email ?? '';
            pushInsteadOfMerge = appStore.selectedProject?.push_instead_of_merge === true;
            githubDraftPR = appStore.selectedProject?.github_draft_pr === true;
            githubTokenSet = appStore.selectedProject?.github_token_set === true;
            // A stored token is never read back into the field, and one typed for a project nobody saved
            // must not follow the next row.
            githubToken = '';
            mcpServers = buildMCPServers(config);
            projectMCPOpts = [...(appStore.selectedProject?.mcp_server_ids || [])];
            providers = buildProviders(config);
            hasChanges = false;
            agentRows = agentRowSignature(config);
            return;
        }
        const next = agentRowSignature(config);
        if (next === agentRows) return;
        agentRows = next;
        reconcileAgentRows(config);
    });

    async function testProviderConnection(idx: number) {
        const p = providers[idx];
        p.testingConnection = true;
        p.testResult = null;
        try {
            if (p.kind === 'agent') {
                // An agent provider has no testable connection: its binary is checked at runtime.
                p.testResult = { success: true, message: t('settings.agentConnectionTest') };
            } else {
                if (!p.url.trim()) { p.testingConnection = false; return; }

                if (p.models.length === 0) {
                    await fetchModelsForProvider(idx);
                }
                const defaultModelName = p.models.find(m => m.name)?.name || '';
                const apiKey = p.api_key || '';
                const result = await testConnectionApi(p.url.trim(), defaultModelName, apiKey, p.interface);
                p.testResult = {
                    success: result.success,
                    message: result.message,
                };
            }
        } catch (e) {
            p.testResult = { success: false, message: String(e) };
        } finally {
            p.testingConnection = false;
        }
    }

    // The wait matches the `transition:slide={{ duration: 200 }}` in ProviderCard.svelte, so the slide-in
    // settles and the scroll target has its final height.
    const PROVIDER_CARD_SLIDE_SETTLE_MS = 250;

    /** revealNewProvider scrolls a new provider card's input area into the modal's visible area. */
    async function revealNewProvider(index: number) {
        await tick();
        await new Promise(r => setTimeout(r, PROVIDER_CARD_SLIDE_SETTLE_MS));
        const urlInput = document.getElementById(`provider-url-${index}`);
        if (!urlInput) return;
        urlInput.scrollIntoView({ block: 'nearest', behavior: 'smooth' });
        urlInput.focus({ preventScroll: true });
    }

    function addProvider() {
        providers.push({
            uid: newProviderUid(),
            id: 0,
            name: '',
            kind: 'llm',
            interface: 'openai',
            url: '',
            api_key: '',
            models: [],
            concurrency: 1,
            max_requests_per_second: 0,
            stream_idle_seconds: 0,
            input_price: 0,
            output_price: 0,
            cache_read_price: 0,
            cache_write_price: 0,
            power_consumption_w: 0,
            electricity_cost_per_kwh: 0,
            fetchingModels: false,
            fetchError: '',
            expanded: true,
            testingConnection: false,
            testResult: null,
        });
        markDirty();
        void revealNewProvider(providers.length - 1);
    }

    function removeProvider(idx: number) {
        providers.splice(idx, 1);
        markDirty();
    }

    function swapProviders(fromIdx: number, toIdx: number) {
        if (fromIdx === toIdx || toIdx < 0 || toIdx >= providers.length) return;
        const [item] = providers.splice(fromIdx, 1);
        providers.splice(toIdx, 0, item);
    }

    let dragIndex = $state(-1);
    let dragDropIndex = $state(-1);
    let dragPreview: HTMLElement | null = null;
    /** getCardIndexAt answers the index of the provider card under a pointer position. */
    function getCardIndexAt(x: number, y: number): number {
        const el = document.elementFromPoint(x, y);
        if (!el) return -1;
        const card = el.closest('.provider-card');
        if (!card) return -1;
        return parseInt(card.getAttribute('data-index') || '-1', 10);
    }

    function handleDragStart(e: PointerEvent, idx: number) {
        e.preventDefault();
        e.stopPropagation();
        if (providers.length < 2) return;

        dragIndex = idx;
        dragDropIndex = -1;

        dragPreview = document.createElement('div');
        dragPreview.className = 'drag-preview';
        dragPreview.style.left = `${e.clientX - 12}px`;
        dragPreview.style.top = `${e.clientY - 12}px`;
        document.body.appendChild(dragPreview);

        const startIdx = idx;

        function onPointerMove(ev: PointerEvent) {
            ev.preventDefault();
            if (dragPreview) {
                dragPreview.style.left = `${ev.clientX - 12}px`;
                dragPreview.style.top = `${ev.clientY - 12}px`;
            }
            const targetIdx = getCardIndexAt(ev.clientX, ev.clientY);
            if (targetIdx >= 0 && targetIdx !== dragIndex && targetIdx !== dragDropIndex) {
                // Dragging downwards onto the position the card left shifts the index.
                let adjustedIdx = targetIdx;
                if (dragIndex < targetIdx && targetIdx !== startIdx) {
                    // The target is below the drag source: no adjustment.
                }
                dragDropIndex = adjustedIdx;
                swapProviders(dragIndex, adjustedIdx);
                dragIndex = adjustedIdx;
            }
        }

        function onPointerUp(ev: PointerEvent) {
            ev.preventDefault();
            document.removeEventListener('pointermove', onPointerMove as any);
            document.removeEventListener('pointerup', onPointerUp as any);

            if (dragPreview) {
                dragPreview.remove();
                dragPreview = null;
            }
            dragIndex = -1;
            dragDropIndex = -1;
        }

        document.addEventListener('pointermove', onPointerMove, { passive: false });
        document.addEventListener('pointerup', onPointerUp);
    }

    async function fetchModelsForProvider(idx: number) {
        const p = providers[idx];
        if (!p.url.trim()) return;
        p.fetchingModels = true;
        p.fetchError = '';
        try {
            const apiKey = p.api_key || '';
            const result = await fetchModelsApi(p.url.trim(), apiKey, p.interface);
            if (result.error) {
                p.fetchError = result.error;
            } else {
                // Pricing and power the person typed survive a re-fetch; the context is refreshed.
                const existing = new Map(p.models.map(m => [m.name, m]));
                p.models = result.models.map(m => {
                    const prior = existing.get(m.name);
                    return {
                        name: m.name,
                        readonly: true,
                        reasoning_effort: prior?.reasoning_effort || 'default',
                        context_window: m.context_window ?? prior?.context_window ?? null,
                        input_price: prior?.input_price ?? null,
                        output_price: prior?.output_price ?? null,
                        cache_read_price: prior?.cache_read_price ?? null,
                        cache_write_price: prior?.cache_write_price ?? null,
                        power_consumption_w: prior?.power_consumption_w ?? null,
                        sampling: prior?.sampling ?? emptySampling(),
                    };
                });
                p.models.sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: 'base' }));
            }
        } catch (e) {
            p.fetchError = String(e);
        } finally {
            p.fetchingModels = false;
        }
    }

    // fetchPrimaryAgentModels asks the selected agent for the models it offers, mirroring what
    // ModelSelector does when a task is created.
    async function fetchPrimaryAgentModels(kind: 'worker' | 'utility', url: string) {
        if (!url) {
            if (kind === 'worker') workerAgentModels = [];
            else utilityAgentModels = [];
            return;
        }
        if (kind === 'worker') workerAgentModelsLoading = true;
        else utilityAgentModelsLoading = true;
        try {
            const result = await fetchModelsApi(url);
            if (!result.error) {
                const models = (result.models || []).map(m => ({ name: m.name }));
                models.sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: 'base' }));
                if (kind === 'worker') workerAgentModels = models;
                else utilityAgentModels = models;
                // With nothing selected the first available model is taken, as ModelSelector does when a
                // task is created.
                if (kind === 'worker' && models.length > 0 && (!workerModel || workerModel === workerProvider)) {
                    workerModel = models[0].name;
                }
                if (kind === 'utility' && models.length > 0 && (!utilityModel || utilityModel === utilityProvider)) {
                    utilityModel = models[0].name;
                }
            } else if (kind === 'worker') {
                workerAgentModels = [];
            } else {
                utilityAgentModels = [];
            }
        } catch (e) {
            console.error('Failed to fetch agent models:', e);
            if (kind === 'worker') workerAgentModels = [];
            else utilityAgentModels = [];
        } finally {
            if (kind === 'worker') workerAgentModelsLoading = false;
            else utilityAgentModelsLoading = false;
        }
    }

    $effect(() => {
        const workerProv = findProviderByRef(workerProvider);
        if (workerProv && isAgentProvider(workerProv)) fetchPrimaryAgentModels('worker', workerProv.url);
        else workerAgentModels = [];
    });
    $effect(() => {
        const utilityProv = findProviderByRef(utilityProvider);
        if (utilityProv && isAgentProvider(utilityProv)) fetchPrimaryAgentModels('utility', utilityProv.url);
        else utilityAgentModels = [];
    });

    function addModelToProvider(idx: number) {
        providers[idx].models.push({ name: '', readonly: false, reasoning_effort: 'default', context_window: null, input_price: null, output_price: null, cache_read_price: null, cache_write_price: null, power_consumption_w: null, sampling: emptySampling() });
        providers[idx].models.sort((a, b) => a.name.localeCompare(b.name, undefined, { sensitivity: 'base' }));
    }

    function removeModelFromProvider(idx: number, modelIdx: number) {
        const p = providers[idx];
        p.models.splice(modelIdx, 1);
    }

    /** validatePrimaryProviders checks that both the Worker and the Utility pair are selected and name a
     *  valid provider and model. */
    function validatePrimaryProviders(): string {
        const workerProv = findProviderByRef(workerProvider);
        const utilityProv = findProviderByRef(utilityProvider);
        const modelValid = (prov: ProviderDraft | null, model: string) => {
            if (!prov) return false;
            if (prov.kind === 'agent') return !!model;
            return !!model && prov.models.some(m => m.name.trim() === model);
        };
        const addressable = (prov: ProviderDraft | null) =>
            prov === null || isAgentDraft(prov) || !!prov.url.trim();
        if (!addressable(workerProv)) return t('settings.validatePairNoURL', { title: t('settings.pair.worker') });
        if (!addressable(utilityProv)) return t('settings.validatePairNoURL', { title: t('settings.pair.utility') });
        if (!workerProvider || !workerModel || !modelValid(workerProv, workerModel)) {
            return t('settings.validateWorker');
        }
        if (!utilityProvider || !utilityModel || !modelValid(utilityProv, utilityModel)) {
            return t('settings.validateUtility');
        }
        return '';
    }

    // Writing `false` because the row was never touched would take the first-run question off the table for
    // good; "declined" is a thing a person said.
    function updateCheckPayload(payload: Config): Config {
        return updateCheckEnabled === null ? payload : { ...payload, update_check_enabled: updateCheckEnabled };
    }

    // Project Defaults writes to the open project's row, not to the config payload. A Save that did not
    // touch the row sends nothing.
    async function saveProjectDefaults() {
        const row = appStore.selectedProject;
        if (!row) return;
        const assistedBy = commitAssistedBy !== (row.commit_assisted_by === true);
        // The typed value is compared trimmed, which is the value the server stores: a Save must not call
        // a field unchanged because a space was typed and then read back as changed.
        const assistedByLine = commitAssistedByLine.trim();
        const lineChanged = assistedByLine !== (row.commit_assisted_by_line ?? '');
        const authorName = gitAuthorName.trim();
        const authorEmail = gitAuthorEmail.trim();
        const nameChanged = authorName !== (row.git_author_name ?? '');
        const emailChanged = authorEmail !== (row.git_author_email ?? '');
        const chosen = projectMCPServerIDs(config, projectMCPOpts);
        const mcpChanged = !sameIds(chosen, row.mcp_server_ids || []);
        const pushMode = pushInsteadOfMerge !== (row.push_instead_of_merge === true);
        const draftPR = githubDraftPR !== (row.github_draft_pr === true);
        // Blank means "keep the stored one", so a token is never compared: only text the person typed is sent.
        const token = githubToken.trim();
        const tokenWritten = token !== '';
        if (!assistedBy && !lineChanged && !nameChanged && !emailChanged && !mcpChanged
            && !pushMode && !draftPR && !tokenWritten) return;
        const updates: ProjectUpdates = {};
        if (assistedBy) updates.commit_assisted_by = commitAssistedBy;
        if (lineChanged) updates.commit_assisted_by_line = assistedByLine;
        if (nameChanged) updates.git_author_name = authorName;
        if (emailChanged) updates.git_author_email = authorEmail;
        if (mcpChanged) updates.mcp_server_ids = chosen;
        if (pushMode) updates.push_instead_of_merge = pushInsteadOfMerge;
        if (draftPR) updates.github_draft_pr = githubDraftPR;
        if (tokenWritten) updates.github_token = token;
        await updateProject(row.id, updates);
        // The offline queue answers with a partial row, so the stored row is patched rather than replaced.
        const patched = { ...row };
        if (assistedBy) patched.commit_assisted_by = commitAssistedBy;
        if (lineChanged) patched.commit_assisted_by_line = assistedByLine;
        if (nameChanged) patched.git_author_name = authorName;
        if (emailChanged) patched.git_author_email = authorEmail;
        if (mcpChanged) patched.mcp_server_ids = chosen;
        if (pushMode) patched.push_instead_of_merge = pushInsteadOfMerge;
        if (draftPR) patched.github_draft_pr = githubDraftPR;
        if (tokenWritten) patched.github_token_set = true;
        appStore.projects = appStore.projects.map(p => (p.id === row.id ? patched : p));
        if (appStore.selectedProject?.id === row.id) appStore.selectedProject = patched;
        if (nameChanged || emailChanged) identityRevision++;
        // The field is an entry, not a mirror: what was written is not shown again, only that something is.
        if (tokenWritten) {
            githubToken = '';
            githubTokenSet = true;
        }
    }

    /** sameIds compares two id lists without regard to order: two saves of one selection read as
     * unchanged. */
    function sameIds(left: string[], right: string[]): boolean {
        if (left.length !== right.length) return false;
        const seen = new Set(right);
        return left.every((id) => seen.has(id));
    }

    // -- MCP servers --

    function addMCPServer() {
        mcpServers.push(newMCPServerDraft(`mcp-new-${++_mcpUidCounter}-${Date.now()}`));
        markDirty();
    }

    function removeMCPServer(uid: string) {
        mcpServers = mcpServers.filter((s) => s.uid !== uid);
        markDirty();
    }

    /** testMCPServerDraft sends the card's current values, so an address typed and never saved is the
     *  address that gets dialled. A header still holding the placeholder is resolved server-side. */
    async function testMCPServerDraft(uid: string) {
        const draft = mcpServers.find((s) => s.uid === uid);
        if (!draft || draft.testing) return;
        draft.testing = true;
        draft.result = null;
        try {
            const payload = mcpServerPayload(draft);
            const answer = await testMCPServer({
                id: draft.id || undefined,
                name: payload.name,
                url: payload.url,
                timeout_seconds: payload.timeout_seconds,
                headers: payload.headers,
            });
            draft.result = {
                ok: answer.ok,
                message: !answer.ok
                    ? answer.message
                    : answer.tools === 0
                        ? t('settings.mcp.testNone')
                        : (answer.dropped ?? 0) > 0
                            ? t('settings.mcp.testOkDropped', { tools: answer.tools, dropped: answer.dropped ?? 0 })
                            : t('settings.mcp.testOk', { tools: answer.tools }),
            };
        } catch (e) {
            draft.result = { ok: false, message: String(e) };
        } finally {
            draft.testing = false;
        }
    }

    function draftBehindRef(ref: string): ProviderDraft | null {
        if (!ref) return null;
        const p = findProviderByRef(ref);
        return p && !isAgentDraft(p) && !p.id ? p : null;
    }

    function savedIDForDraft(draft: ProviderDraft, saved: Provider[]): string {
        const url = (draft.url || '').trim();
        const rowsHere = saved.filter(p => !isAgentProvider(p) && (p.url || '').trim() === url);
        if (rowsHere.length === 0) return '';
        const position = providers
            .filter(d => !isAgentDraft(d) && (d.url || '').trim() === url)
            .findIndex(d => d.uid === draft.uid);
        const row = rowsHere[position] ?? rowsHere[0];
        return row.id ? String(row.id) : '';
    }

    /** adoptSavedIDs takes the ids the save just created, so the form names providers the way the server
     *  does. A draft left without an id would be given a fresh one by the next save, and a fresh id
     *  orphans the API key sealed against the old one. */
    function adoptSavedIDs(saved: Provider[]): void {
        for (const d of providers) {
            if (isAgentDraft(d) || d.id) continue;
            const id = savedIDForDraft(d, saved);
            if (id) d.id = Number(id);
        }
    }

    async function handleSave() {
        const validationError = validatePrimaryProviders();
        if (validationError) {
            error = validationError;
            return;
        }
        const mcpError = mcpLocked ? null : validateMCPServers(mcpServers);
        if (mcpError) {
            error = t(mcpError.key, mcpError.params);
            return;
        }
        loading = true;
        error = '';
        try {
            // An agent provider comes from the registry (an enabled agent extension) and is never
            // persisted, so it stays out of the payload.
            const filteredProviders = providers.filter(p => p.kind !== 'agent' && p.url.trim());
            const savedProviders: Provider[] = filteredProviders.map((p) => {
                    const trimmedKey = p.api_key?.trim() || '';
                    // A masked key is all bullets, and is not sent; only a real value is.
                    const isMasked = trimmedKey && trimmedKey.replace(/•/g, '').length === 0;
                    const base: Provider = {
                        id: p.id || undefined,
                        name: p.kind === 'agent' ? p.name.trim() : '',
                        kind: p.kind,
                        interface: p.interface,
                        url: p.url.trim(),
                        models: p.models.filter(m => m.name.trim()).map(m => ({
                            name: m.name.trim(),
                            reasoning_effort: (m.reasoning_effort || '').trim() || 'default',
                            // undefined omits the field, so the provider default is inherited.
                            context_window: m.context_window ?? undefined,
                            input_price: m.input_price ?? undefined,
                            output_price: m.output_price ?? undefined,
                            cache_read_price: m.cache_read_price ?? undefined,
                            cache_write_price: m.cache_write_price ?? undefined,
                            power_consumption_w: m.power_consumption_w ?? undefined,
                            // undefined omits the field: an untouched row sends no sampler override at all.
                            sampling: samplingPayload(m.sampling),
                        })),
                        concurrency: Math.max(1, p.concurrency || 1),
                        max_requests_per_second: Math.max(0, Math.floor(p.max_requests_per_second || 0)),
                        stream_idle_seconds: Math.max(0, Math.floor(p.stream_idle_seconds || 0)),
                        agent_config_dir: p.agent_config_dir || '',
                        input_price: p.input_price,
                        output_price: p.output_price,
                        cache_read_price: p.cache_read_price,
                        cache_write_price: p.cache_write_price,
                        power_consumption_w: p.power_consumption_w,
                        electricity_cost_per_kwh: p.electricity_cost_per_kwh,
                    };
                    if (!isMasked && p.kind !== 'agent') {
                        base.api_key = trimmedKey;
                    }
                    // Only an agent provider carries a display name (from its manifest). An LLM display
                    // name is derived from the URL and is never persisted.
                    if (p.kind === 'agent') {
                        base.display_name = p.display_name?.trim() || '';
                    }
                    return base;
                });
            const body = updateCheckPayload({
                workspace_dir: config?.workspace_dir || '',
                // The whole list on every save: a provider missing from this body is a deleted one. Under the
                // provider file, nothing is sent.
                ...(providersLocked ? {} : { providers: savedProviders }),
                default_auto_commit: defaultAutoCommit,
                default_auto_merge: defaultAutoMerge,
                default_subtasks_auto_merge: defaultSubtasksAutoMerge,
                default_operating_mode: defaultOperatingMode,
                default_max_failed_turns: defaultMaxFailedTurns,
                default_auto_summarize_threshold: defaultAutoSummarizeThreshold,
                run_siblings_parallel: runSiblingsParallel,
                reclaim_idle_sandbox: reclaimIdleSandbox,
                unpin_llm_slots: unpinLLMSlots,
                loop_breaker: loopBreaker,
                hide_model_badge: hideModelBadge,
                sort_oldest_first: sortOldestFirst,
                auto_maximize_chat_mobile: autoMaximizeChat,
                collapse_reasoning: collapseReasoning,
                focus_on_messages: focusOnMessages,
                pwa_name: pwaName,
                keyboard_shortcuts: { create_task: keyboardCreateTask, create_task_submit: keyboardCreateTaskSubmit, open_terminal: keyboardOpenTerminal, start_task: keyboardStartTask, toggle_fullscreen: keyboardToggleFullscreen, multi_select_click: keyboardMultiSelectClick, hide_hints: keyboardHideHints },
                // The whole registry on every save: a server missing from this body is a deleted one. Under
                // the operator's lock nothing is sent, so nothing is claimed.
                ...(mcpLocked ? {} : { mcp_servers: mcpServersPayload(mcpServers) }),
            } as Config);
            const workerDraft = draftBehindRef(workerProvider);
            const utilityDraft = draftBehindRef(utilityProvider);
            if (!workerDraft) { body.worker_provider = workerProvider; body.worker_model = workerModel; }
            if (!utilityDraft) { body.utility_provider = utilityProvider; body.utility_model = utilityModel; }
            let saved = await updateConfig(body);
            if (workerDraft || utilityDraft) {
                adoptSavedIDs(saved.providers || []);
                const pair = {} as Config;
                let pending = false;
                if (workerDraft?.id) {
                    workerProvider = providerRef(workerDraft);
                    pair.worker_provider = workerProvider;
                    pair.worker_model = workerModel;
                    pending = true;
                }
                if (utilityDraft?.id) {
                    utilityProvider = providerRef(utilityDraft);
                    pair.utility_provider = utilityProvider;
                    pair.utility_model = utilityModel;
                    pending = true;
                }
                if (!pending) error = t('settings.pairSaveFailed');
                else {
                    try { saved = await updateConfig(pair); } catch { error = t('settings.pairSaveFailed'); }
                }
            }
            appStore.config = saved;
            await saveProjectDefaults();
            uiStore.notifyOnReview = notifyOnReview;
            uiStore.persistNotifyOnReview();
            uiStore.autoMaximizeCodeViewer = autoMaximizeCodeViewer;
            uiStore.persistAutoMaximizeCodeViewer();
            // The switch may have answered the question the dot is waiting on.
            void updateCheck.refresh();
            if (!error) onSaved();
        } catch (e) {
            error = String(e);
        } finally {
            loading = false;
        }
    }

    async function handleClose() {
        if (hasChanges) {
            const confirmed = await dialogStore.showConfirm({
                title: t('settings.discardTitle'),
                message: t('settings.discardMessage'),
                confirmText: t('settings.discard'),
                cancelText: t('settings.keepEditing'),
                variant: 'destructive',
            });
            if (!confirmed) return;
        }
        hasChanges = false;
        onClose();
    }

    async function handleSignOut() {
        const confirmed = await dialogStore.showConfirm({
            title: t('settings.signOut'),
            message: t('settings.signOutConfirm'),
            confirmText: t('settings.signOut'),
            variant: 'destructive',
        });
        if (confirmed && onSignOut) {
            await onSignOut();
        }
    }

    let modalFullscreen = $state(false);
    const isMobileCtx = useIsMobile();
    function toggleModalFullscreen() {
        modalFullscreen = !modalFullscreen;
    }

    async function handlePwaInstall() {
        const promptEvent = appStore.pwaInstallPrompt;
        if (!promptEvent) return;
        (promptEvent as any).prompt?.();
        // The wait is for the person to accept or dismiss.
        const { outcome } = await (promptEvent as any).userChoice || { outcome: 'dismissed' };
        if (outcome === 'dismissed') {
            // A dismissal clears the prompt, so the button goes away.
            appStore.pwaInstallPrompt = null;
        }
    }

    // An automatic update is silent; a check this button started has to answer.
    let updateOutcome = $state.raw<UpdateOutcome | null>(null);
    let checkingUpdates = $state(false);
    const updateOutcomeText = $derived(
        updateOutcome === 'current' ? t('settings.upToDate')
            : updateOutcome === 'applying' ? t('settings.updateApplying')
            : t('settings.updateCheckFailed'),
    );

    async function handleCheckUpdates() {
        if (checkingUpdates) return;
        checkingUpdates = true;
        updateOutcome = null;
        try {
            updateOutcome = await checkNow();
        } finally {
            checkingUpdates = false;
        }
    }
</script>

{#snippet customHeader({ title }: { title: string })}
    <div class="header-wrap">
        <h2 id="modal-title">{title}</h2>
        <div class="header-tabs">
            <button type="button" class={["tab-btn", (activeTab === 'providers') && 'active']} onclick={() => activeTab = 'providers'}>{t('settings.tab.providers')}</button>
            {#if appStore.selectedProject}
                <button type="button" class={["tab-btn tab-btn-project", (activeTab === 'project-defaults') && 'active']} onclick={() => activeTab = 'project-defaults'} title={appStore.selectedProject.name}><Icon src={folderIcon} width={12} height={12} class="tab-icon" />{appStore.selectedProject.name}</button>
            {/if}
            <button type="button" class={["tab-btn", (activeTab === 'task-defaults') && 'active']} onclick={() => activeTab = 'task-defaults'}>{t('settings.tab.task')}</button>
            <button type="button" class={["tab-btn", (activeTab === 'preferences') && 'active']} onclick={() => activeTab = 'preferences'}>{t('settings.tab.preferences')}</button>
            <button type="button" class={["tab-btn", (activeTab === 'extensions') && 'active']} onclick={() => activeTab = 'extensions'}>{t('settings.tab.extensions')}</button>
            <button type="button" class={["tab-btn", (activeTab === 'mcp') && 'active']} onclick={() => activeTab = 'mcp'}>{t('settings.tab.mcp')}</button>
            <button type="button" class={["tab-btn", (activeTab === 'about') && 'active']} onclick={() => activeTab = 'about'}>{t('settings.tab.about')}</button>
        </div>
        <div class="header-actions">
            {#if !isMobileCtx.isMobile}
                <button type="button" class="icon-btn" onclick={toggleModalFullscreen} title={t('settings.toggleFullscreen')} aria-label={t('settings.toggleFullscreen')}>
                    {#if modalFullscreen}
                        <Icon src={fsExitIcon} width={14} height={14} />
                    {:else}
                        <Icon src={fsEnterIcon} width={14} height={14} />
                    {/if}
                </button>
            {/if}
            <button class="close-btn" onclick={handleClose} aria-label={t('settings.close')} title={t('settings.close')}><Icon src={closeIcon} width={16} height={16} /></button>
        </div>
    </div>
{/snippet}

<BaseModal title={t('settings.title')} width={modalFullscreen ? '100vw' : '720px'} footer={footer} onClose={handleClose} modalClass={modalFullscreen ? 'config-modal fullscreen-modal' : 'config-modal'} bodyStyle={activeTab === 'extensions' ? 'padding-top: 0;' : undefined} header={customHeader}>
    <div class="tab-content">

        {#if activeTab === 'providers'}
            <div class="settings-section">
                <div class="section-header">
                    <h3 class="settings-section-title">{t('settings.primaryProviders')}</h3>
                    <span class="field-help">{t('settings.primaryProvidersHelp')}</span>
                </div>
                <div class="primary-providers-list">
                    {#snippet pairRow(title: string, hint: string, kind: 'worker' | 'utility')}
                        {@const selProvider = kind === 'worker' ? workerProvider : utilityProvider}
                        {@const selModel = kind === 'worker' ? workerModel : utilityModel}
                        {@const selProv = findProviderByRef(selProvider)}
                        <div class="primary-provider-row">
                            <div class="primary-provider-info">
                                <span class="primary-provider-title">{title}</span>
                                <span class="field-help">{hint}</span>
                            </div>
                            <select
                                class="primary-provider-select"
                                value={selProvider}
                                onchange={(e) => {
                                    const val = (e.target as HTMLSelectElement).value;
                                    if (kind === 'worker') { workerProvider = val; workerModel = ''; }
                                    else { utilityProvider = val; utilityModel = ''; }
                                    markDirty();
                                }}
                                aria-label={t('settings.pair.providerAria', { title })}
                            >
                                <option value="">{t('settings.selectProvider')}</option>
                                {#each providers as p (providerRef(p))}
                                    <option value={providerRef(p)}>{getProviderDisplayName(p, providers)}</option>
                                {/each}
                            </select>
                            <select
                                class="primary-provider-select"
                                value={selModel}
                                onchange={(e) => {
                                    const val = (e.target as HTMLSelectElement).value;
                                    if (kind === 'worker') { workerModel = val; }
                                    else { utilityModel = val; }
                                    markDirty();
                                }}
                                disabled={!selProv || (selProv && !isAgentProvider(selProv) && !selProv.models.length)}
                                aria-label={t('settings.pair.modelAria', { title })}
                            >
                                <option value="">{t('settings.selectModel')}</option>
                                {#if selProv}
                                    {#if isAgentProvider(selProv)}
                                        {@const agentModels = kind === 'worker' ? workerAgentModels : utilityAgentModels}
                                        {@const agentLoading = kind === 'worker' ? workerAgentModelsLoading : utilityAgentModelsLoading}
                                        {#if agentLoading}
                                            <option value="" disabled>{t('settings.loadingModels')}</option>
                                        {:else if agentModels.length > 0}
                                            {#each agentModels as m (m.name)}
                                                <option value={m.name} selected={selModel === m.name}>{m.name}</option>
                                            {/each}
                                        {:else}
                                            <option value={selProvider} selected={selModel === selProvider}>{selProvider}</option>
                                        {/if}
                                    {:else}
                                        {#each selProv.models.filter(m => m.name.trim()) as m}
                                            <option value={getModelName(m)} selected={selModel === getModelName(m)}>{getModelName(m)}</option>
                                        {/each}
                                    {/if}
                                {/if}
                            </select>
                        </div>
                    {/snippet}
                    {@render pairRow(t('settings.pair.worker'), t('settings.pair.workerHint'), 'worker')}
                    {@render pairRow(t('settings.pair.utility'), t('settings.pair.utilityHint'), 'utility')}
                </div>
            </div>

            <div class="settings-section">
                <div class="section-header">
                    <h3 class="settings-section-title">{t('settings.providers')}</h3>
                    <div class="settings-section-actions">
                        {#if providersLocked}
                            <p class="settings-note" id={providersLockedNoticeId} role="note" data-testid="providers-locked">
                                {t('settings.providers.adminConfigured')}
                            </p>
                        {:else}
                            <button type="button" class="settings-btn-small" onclick={addProvider} title={t('settings.addProviderHint')}>{t('settings.addProvider')}</button>
                        {/if}
                    </div>
                </div>
                <div class="providers-list">
                    {#each providers as p, i (p.uid)}
                        <ProviderCard
                            {providers}
                            provider={p}
                            index={i}
                            {currencySymbol}
                            locked={providersLocked}
                            lockedNoticeId={providersLockedNoticeId}
                            isDragging={dragIndex === i}
                            onDragStart={(e: PointerEvent) => handleDragStart(e, i)}
                            onRemove={() => removeProvider(i)}
                            onFetchModels={() => fetchModelsForProvider(i)}
                            onTestConnection={() => testProviderConnection(i)}
                            onAddModel={() => addModelToProvider(i)}
                            onRemoveModel={(mi: number) => removeModelFromProvider(i, mi)}
                            onDirty={markDirty}
                        />
                    {/each}
                </div>
                {#if providers.length > 0 && !providers.some(p => p.kind === 'llm')}
                    <div class="no-llm-warning">
                        <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
                            <path d="M8 1L1 14h14L8 1Z" stroke="currentColor" stroke-width="1.3" stroke-linejoin="round"/>
                            <path d="M8 6v4M8 11.5v.5" stroke="currentColor" stroke-width="1.3" stroke-linecap="round"/>
                        </svg>
                        <span>{t('settings.noLlmWarning.before')} <strong>{t('settings.noLlmWarning.labels')}</strong> {t('settings.noLlmWarning.between')} <strong>{t('settings.noLlmWarning.resolution')}</strong>.</span>
                    </div>
                {/if}
                {#if providers.length === 0}
                    <EmptyState title={t('settings.noProviders')} hint={t('settings.providersEmptyHint')} />
                {/if}
            </div>
        {/if}

        {#if activeTab === 'task-defaults'}
            <TaskDefaults
                bind:defaultOperatingMode
                bind:defaultAutoMerge
                bind:defaultSubtasksAutoMerge
                bind:defaultMaxFailedTurns
                bind:defaultAutoSummarizeThreshold
                bind:runSiblingsParallel
                bind:reclaimIdleSandbox
                bind:unpinLLMSlots
                bind:loopBreaker
                originBranch={appStore.selectedProject?.origin_branch || 'main'}
                onDirty={markDirty}
            />
        {/if}

        {#if activeTab === 'project-defaults' && appStore.selectedProject}
            <ProjectDefaults
                bind:commitAssistedBy
                bind:commitAssistedByLine
                bind:gitAuthorName
                bind:gitAuthorEmail
                bind:pushInsteadOfMerge
                bind:githubDraftPR
                bind:githubToken
                githubTokenSet={githubTokenSet}
                bind:mcpServerIDs={projectMCPOpts}
                mcpOptions={selectableMCPServers(config)}
                projectName={appStore.selectedProject.name}
                projectId={appStore.selectedProject.id}
                identityRevision={identityRevision}
                onDirty={markDirty}
            />
        {/if}

        {#if activeTab === 'preferences'}
            <PreferencesTab bind:createTaskKey={keyboardCreateTask} bind:createTaskSubmitKey={keyboardCreateTaskSubmit} bind:openTerminalKey={keyboardOpenTerminal} bind:startTaskKey={keyboardStartTask} bind:toggleFullscreenKey={keyboardToggleFullscreen} bind:multiSelectClickKey={keyboardMultiSelectClick} bind:hideHints={keyboardHideHints} bind:hideModelBadge={hideModelBadge} bind:sortOldestFirst={sortOldestFirst} bind:autoMaximizeChat={autoMaximizeChat} bind:autoMaximizeCodeViewer={autoMaximizeCodeViewer} bind:collapseReasoning={collapseReasoning} bind:focusOnMessages={focusOnMessages} bind:notifyOnReview={notifyOnReview} onDirty={markDirty} />
        {/if}

        {#if activeTab === 'extensions'}
            <ExtensionsTab {onOpenCreatedExtension} />
        {/if}

        {#if activeTab === 'mcp'}
            <MCPTab
                servers={mcpServers}
                locked={mcpLocked}
                onAdd={addMCPServer}
                onRemove={removeMCPServer}
                onTest={testMCPServerDraft}
                onDirty={markDirty}
            />
        {/if}

        {#if activeTab === 'about'}
            <div class="settings-section">
                <div class="about-header">
                    <div class="about-icon">{@html mikeLogo}</div>
                    <div>
                        <h3 class="settings-section-title">{t('settings.aboutTitle')} <span class="about-version">{config?.version || 'dev'}</span></h3>
                        <p class="about-description">{t('app.copyright', { year: 2026, name: 'Mike Wren' })}</p>
                        <p class="about-description">
                            <a href="https://getmike.dev" target="_blank" rel="noopener noreferrer">
                                <span>getmike.dev</span>
                            </a>
                        </p>
                        <p class="about-update">
                            <button
                                type="button"
                                class="btn-check-updates"
                                onclick={handleCheckUpdates}
                                disabled={checkingUpdates}
                                title={t('settings.checkUpdatesHint')}
                            >{checkingUpdates ? t('settings.checking') : t('settings.checkUpdates')}</button>
                            {#if updateOutcome !== null}
                                <span class="about-update-outcome" role="status">{updateOutcomeText}</span>
                            {/if}
                        </p>
                    </div>
                </div>
            </div>

            <!-- The server's own release: a different question from the one above (that button asks about
                 this browser's assets), and the only place the update answers are given. -->
            <UpdatesSection bind:enabled={updateCheckEnabled} onDirty={markDirty} />

            <div class="settings-section">
                <h3 class="settings-section-title">{t('settings.pwa')}</h3>
                <label class="field-label" for="pwa-name">
                    <span class="field-label-inline">{t('settings.pwaName')}</span>
                    <input
                        id="pwa-name"
                        type="text"
                        class="settings-text-input"
                        bind:value={pwaName}
                        maxlength={100}
                        autocomplete="off"
                        spellcheck="false"
                        aria-describedby="pwa-name-help"
                        oninput={markDirty}
                    />
                    <span id="pwa-name-help" class="field-help">{t('settings.pwaNameHelp')}</span>
                </label>
                {#if appStore.pwaInstallPrompt}
                    <button type="button" class="btn-pwa-install" onclick={handlePwaInstall} title={t('settings.pwaInstallHint')}>
                        <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
                            <path d="M8 2v9M5 8l3 3 3-3M3 12v2h10v-2" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                        </svg>
                        {t('settings.pwaInstall')}
                    </button>
                {/if}
            </div>

            <div class="settings-section">
                <h3 class="settings-section-title">{t('settings.systemInfo')}</h3>
                <div class="field-label">
                    <span class="field-label-inline">{t('settings.worktreesDir')}</span>
                    <div class="readonly-value">{config?.workspace_dir || '\u2014'}</div>
                    <span class="field-help">{t('settings.worktreesDirHelp')}</span>
                </div>
                <div class="field-label">
                    <span class="field-label-inline">{t('settings.database')}</span>
                    <div class="readonly-value">{config?.database_path || '\u2014'}</div>
                    <span class="field-help">{t('settings.databaseHelp')}</span>
                </div>
                {#if config?.memory_budget_mb}
                    <!-- 0 means the gate is off (no installed RAM read), and a config written by such a
                         server has nothing to say about memory. -->
                    <div class="field-label">
                        <span class="field-label-inline">{t('settings.maxMemory')}</span>
                        <div class="readonly-value">{formatMB(config.memory_budget_mb)}</div>
                        <span class="field-help">{t('settings.maxMemoryHelp')}</span>
                    </div>
                {/if}
                {#if config?.gvisor_version !== undefined}
                    <!-- Absent means the server never probed: no row. "" means no runsc answers, and the
                         cell must say so rather than print nothing. -->
                    <div class="field-label">
                        <span class="field-label-inline">{t('settings.gvisor')}</span>
                        <div class="readonly-value">{config?.gvisor_version || t('settings.gvisorNotInstalled')}</div>
                    </div>
                {/if}
                {#if config?.tls_ca_available}
                    <!-- Only when the server signed its own certificate. A plain link,
                         not apiFetch: a certificate is a file, and the browser's own download
                         UI handles it. One path for this and the login gate's notice. -->
                    <div class="field-label">
                        <span class="field-label-inline">{t('settings.caCert')}</span>
                        <div>
                            <a class="btn-ca-download" href={CA_DOWNLOAD.path} download={CA_DOWNLOAD.fileName}
                               title={t('settings.caCertHint')}>
                                <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
                                    <path d="M8 2v9M5 8l3 3 3-3M3 12v2h10v-2" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"/>
                                </svg>
                                {t('settings.caCertDownload')}
                            </a>
                        </div>
                    </div>
                {/if}
            </div>

            <!-- The credentials that sign a browser in: mutates immediately, same rule as the
                 sessions and tokens under it. -->
            <PasskeysSection reloadSessions={() => sessionsSection?.reload()} />

            <!-- Login sessions: mutates immediately (like the PWA button above),
                 so it is deliberately outside the dirty/Save flow. -->
            <SessionsSection bind:this={sessionsSection} onSignOut={onSignOut} />

            <!-- Bearer tokens for headless clients: same rule, same flow. -->
            <ApiTokensSection />
        {/if}

        {#if error}
            <div id="config-error" class="error" role="alert" aria-live="assertive">{error}</div>
        {/if}
    </div>
</BaseModal>

{#snippet footer()}
    {#if onSignOut}
        <!-- `btn-signout` carries no style of its own; the e2e sign-out spec names the button. -->
        <button type="button" class="btn btn-signout" onclick={handleSignOut} title={t('settings.signOutHint')}>{t('settings.signOut')}</button>
    {/if}
    <div class="modal-footer-right">
        {#if activeTab !== 'extensions'}
            <button type="button" class="btn" onclick={handleClose} title={t('settings.cancelHint')}>{t('app.cancel')}</button>
            <button type="button" class="btn btn-primary" disabled={loading} onclick={handleSave} title={t('settings.saveHint')}>
                {loading ? t('settings.saving') : t('app.save')}
            </button>
        {/if}
    </div>
{/snippet}

<style>
    @import '$lib/styles/settings-section.css';

    :global(.config-modal) {
        height: 600px;
        max-height: 600px;
    }

    /* Header wrapper: single flex child in modal-header, single row */
    .header-wrap {
        display: flex;
        align-items: center;
        gap: 16px;
        flex: 1;
        min-width: 0;
    }
    .header-wrap h2 {
        margin: 0;
        font-size: var(--text-lg);
        font-weight: 600;
        white-space: nowrap;
    }

    .header-tabs {
        display: flex;
        gap: 0;
        flex: 1;
        min-width: 0;
        flex-wrap: wrap;
    }

    @media (max-width: 768px) {
        .header-wrap {
            flex-wrap: wrap;
        }
        .header-tabs {
            order: 3;
            flex-basis: 100%;
            margin-top: 8px;
            overflow-x: auto;
        }
        .header-actions {
            order: 2;
            margin-left: auto;
        }
    }
    .tab-btn {
        padding: 8px 16px;
        border: none;
        background: none;
        color: var(--color-text-secondary);
        font-size: var(--text-base);
        font-weight: 500;
        font-family: inherit;
        cursor: pointer;
        border-bottom: 1px solid var(--color-border);
        margin-bottom: -1px;
        transition: color var(--dur-base), border-color var(--dur-base);
        white-space: nowrap;
    }
    .tab-btn:hover {
        color: var(--color-text-primary);
    }
    .tab-btn-project {
        max-width: 19ch;
        overflow: hidden;
        text-overflow: ellipsis;
    }
    .tab-btn-project :global(.tab-icon) {
        display: inline-flex;
        vertical-align: middle;
        margin-right: 5px;
    }
    .tab-btn.active {
        color: var(--color-accent);
        border-bottom-color: var(--color-accent);
    }
    .tab-btn:focus-visible {
        outline: 2px solid var(--color-accent);
        outline-offset: -2px;
        border-radius: var(--radius-sm);
    }

    .tab-content {
        display: flex;
        flex-direction: column;
        gap: 16px;
        padding-bottom: 8px;
    }

    /* Only the header row is here; the panel box comes from settings-section.css. */
    .section-header {
        display: flex;
        align-items: center;
        justify-content: space-between;
    }
    .field-label {
        display: flex;
        flex-direction: column;
        gap: 6px;
        font-size: var(--text-base);
        font-weight: 500;
        color: var(--color-text-primary);
    }
    .field-help {
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
        font-weight: 400;
    }
    .readonly-value {
        font-family: var(--font-mono, 'SF Mono', 'Cascadia Code', 'Fira Code', monospace);
        font-size: var(--text-sm);
        background: var(--color-surface-2);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-md);
        padding: 8px 12px;
        color: var(--color-text-secondary);
        user-select: all;
        overflow-wrap: break-word;
    }
    .field-label-inline {
        font-size: var(--text-base);
        font-weight: 500;
        color: var(--color-text-primary);
    }


    .primary-providers-list {
        display: flex;
        flex-direction: column;
        gap: 10px;
    }
    .primary-provider-row {
        display: grid;
        grid-template-columns: 1fr 1fr 1fr;
        align-items: center;
        gap: 10px;
    }
    .primary-provider-info {
        display: flex;
        flex-direction: column;
        gap: 2px;
        min-width: 0;
    }
    .primary-provider-title {
        font-size: var(--text-base);
        font-weight: 600;
        color: var(--color-text-primary);
    }
    .primary-provider-select {
        font-size: var(--text-sm);
        padding: 6px 8px;
        background: var(--color-surface-1);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-sm);
        color: var(--color-text-primary);
        min-width: 0;
    }
    .primary-provider-select:focus {
        outline: none;
        border-color: var(--color-accent);
    }
    .primary-provider-select:disabled {
        opacity: var(--opacity-disabled);
        cursor: not-allowed;
    }

    .providers-list {
        display: flex;
        flex-direction: column;
        gap: 8px;
    }
    .no-llm-warning {
        display: flex;
        align-items: flex-start;
        gap: 6px;
        margin-top: 10px;
        padding: 8px 10px;
        background: rgb(from var(--color-warning) r g b / 0.08);
        border: 1px solid rgb(from var(--color-warning) r g b / 0.25);
        border-radius: var(--radius-sm);
        font-size: var(--text-sm);
        color: var(--color-warning);
        line-height: 1.4;
    }
    .no-llm-warning svg {
        flex-shrink: 0;
        margin-top: 1px;
    }
    .no-llm-warning strong {
        color: var(--color-status-yellow);
    }

    .error {
        color: var(--color-status-red);
        font-size: var(--text-base);
        font-weight: 500;
    }
    .modal-footer-right {
        display: flex;
        gap: 8px;
        margin-left: auto;
    }
    .btn-pwa-install {
        display: inline-flex;
        align-items: center;
        gap: 6px;
        padding: 8px 14px;
        border-radius: var(--radius-md);
        background: var(--color-surface-3);
        color: var(--color-accent);
        font-size: var(--text-base);
        font-weight: 500;
        cursor: pointer;
        border: 1px solid var(--color-accent);
        transition: background var(--dur-base), color var(--dur-base);
    }
    .btn-pwa-install:hover {
        opacity: 1;
        background: var(--color-accent-dark);
        color: var(--color-btn-text);
    }

    .btn-ca-download {
        display: inline-flex;
        align-items: center;
        gap: 6px;
        width: fit-content;
        padding: 8px 14px;
        border-radius: var(--radius-md);
        background: var(--color-surface-3);
        color: var(--color-accent);
        font-size: var(--text-base);
        font-weight: 500;
        text-decoration: none;
        cursor: pointer;
        border: 1px solid var(--color-accent);
        transition: background var(--dur-base), color var(--dur-base);
    }
    .btn-ca-download:hover {
        background: var(--color-accent-dark);
        color: var(--color-btn-text);
    }

    .btn-check-updates {
        display: inline-flex;
        align-items: center;
        padding: 6px 12px;
        border-radius: var(--radius-md);
        background: var(--color-surface-3);
        color: var(--color-accent);
        font-size: var(--text-sm);
        font-weight: 500;
        font-family: inherit;
        border: 1px solid var(--color-accent);
        transition: background var(--dur-base), color var(--dur-base);
    }
    .btn-check-updates:hover {
        opacity: 1;
        background: var(--color-accent-dark);
        color: var(--color-btn-text);
    }
    .about-update {
        display: flex;
        align-items: center;
        gap: 10px;
        margin: 10px 0 0;
    }
    .about-update-outcome {
        font-size: var(--text-sm);
        color: var(--color-text-secondary);
    }

    .about-header {
        display: flex;
        align-items: flex-start;
        gap: 12px;
    }
    .about-icon {
        width: 48px;
        height: 48px;
        flex-shrink: 0;
    }
    .about-icon :global(svg) {
        width: 100%;
        height: 100%;
        border-radius: var(--radius-md);
    }
    .about-description {
        margin: 4px 0 0;
        font-size: var(--text-base);
        color: var(--color-text-secondary);
        line-height: 1.6;
    }
    .about-version {
        display: inline-block;
        font-size: var(--text-xs);
        font-weight: 500;
        font-family: var(--font-mono, 'SF Mono', 'Cascadia Code', 'Fira Code', monospace);
        text-transform: none;
        color: var(--color-text-tertiary);
        background: var(--color-surface-3);
        padding: 2px 8px;
        border-radius: var(--radius-pill);
        vertical-align: middle;
        margin-left: 4px;
    }

    /* BaseModal's close button is hidden: this modal draws its own in the header snippet. */
    :global(.config-modal > .modal-header > .close-btn) {
        display: none;
    }

    .header-actions {
        display: flex;
        align-items: center;
        gap: 4px;
    }
    .icon-btn {
        display: flex;
        align-items: center;
        justify-content: center;
        width: 28px;
        height: 28px;
        padding: 0;
        border: none;
        background: transparent;
        color: var(--color-text-tertiary);
        cursor: pointer;
        border-radius: var(--radius-sm);
        transition: background var(--dur-base), color var(--dur-base);
        flex-shrink: 0;
    }
    .icon-btn:hover {
        opacity: 1;
        background: var(--color-surface-3);
        color: var(--color-text-primary);
    }

    :global(.config-modal.fullscreen-modal) {
        width: 100vw !important;
        max-width: none;
        max-height: 100dvh !important;
        height: 100dvh !important;
        border-radius: 0;
        border: none;
    }
    :global(.config-modal.fullscreen-modal .modal-body) {
        padding: 16px 32px;
    }

    </style>
