<script lang="ts">
    import ToggleSwitch from '../ToggleSwitch.svelte';
    import { getProjectGitAuthor, getProjectGitRemote } from '$lib/api';
    import { t } from '$lib/i18n';
    import type { MCPServer } from '$lib/types';
    import { projectEnablesMCPServer } from '$lib/utils/mcp-project';

    let {
        commitAssistedBy = $bindable(false),
        commitAssistedByLine = $bindable(''),
        gitAuthorName = $bindable(''),
        gitAuthorEmail = $bindable(''),
        pushInsteadOfMerge = $bindable(false),
        githubDraftPR = $bindable(false),
        githubToken = $bindable(''),
        githubTokenSet = false,
        mcpServerIDs = $bindable<string[]>([]),
        mcpOptions = [] as MCPServer[],
        projectName = '',
        projectId = '',
        identityRevision = 0,
        onDirty,
    }: {
        commitAssistedBy?: boolean;
        /** The project's own Assisted-by line. Blank asks for the default prefill the placeholder shows. */
        commitAssistedByLine?: string;
        /** Half of the project's own commit identity; blank leaves the half to the server's identity. */
        gitAuthorName?: string;
        gitAuthorEmail?: string;
        /** Whether this project publishes a finished task's branch instead of merging it. */
        pushInsteadOfMerge?: boolean;
        /** Whether a published branch also becomes a draft pull request. Meaningful only on a GitHub remote. */
        githubDraftPR?: boolean;
        /** The credential to store. Blank leaves the stored one alone; the row never carries it back. */
        githubToken?: string;
        /** Whether a token is already stored, which the field's placeholder says. */
        githubTokenSet?: boolean;
        /** This project's MCP opt-in list, written whole by the Save beside the trailer answer. */
        mcpServerIDs?: string[];
        /** The globally enabled servers — the only ones a project can be offered. */
        mcpOptions?: MCPServer[];
        projectName?: string;
        /** Which project this form edits; its identity is what the placeholders show. */
        projectId?: string;
        /** Bumped by the Save beside these fields, which re-reads the preview with the row. */
        identityRevision?: number;
        onDirty?: () => void;
    } = $props();

    function toggle(id: string, on: boolean) {
        mcpServerIDs = on ? [...mcpServerIDs.filter((s) => s !== id), id] : mcpServerIDs.filter((s) => s !== id);
        onDirty?.();
    }

    // The ceiling the server refuses beyond (types.ValidateGitAuthorName / ValidateGitAuthorEmail),
    // typed here only so a paste cannot fill a field the Save will send back.
    const IDENTITY_FIELD_MAX = 255;

    // The ceiling types.ValidateAssistedByLine refuses beyond.
    const ASSISTED_BY_LINE_MAX = 255;

    // The ceiling types.ValidateGitHubToken refuses beyond, typed here so a paste cannot fill a field the
    // server would send back.
    const GITHUB_TOKEN_MAX = 512;

    // The pair a commit carries while one of the fields is blank. The server resolves it, because the
    // layering — row, then this server's stamp, then the repository's config — lives there.
    let effectiveName = $state('');
    let effectiveEmail = $state('');

    // Whether the project's origin is a GitHub repository, which is what makes the draft pull request an
    // answer at all.
    let githubRemote = $state(false);

    // Component-scoped — a read of the project's author identity; `live` only refuses to land the answer.
    $effect(() => {
        const id = projectId;
        // A Save that moved a half changes the fallback; nothing else wakes this read.
        void identityRevision;
        if (!id) return;
        let live = true;
        getProjectGitAuthor(id)
            .then((pair) => {
                if (!live) return;
                effectiveName = pair.authorName;
                effectiveEmail = pair.authorEmail;
            })
            .catch(() => { /* the preview is missing; the fields still take a value */ });
        return () => { live = false; };
    });

    // Component-scoped — a read of where the project's origin points; `live` only refuses to land the answer.
    // A project with no remote reads as "not GitHub", which hides the draft answers rather than offering a
    // push git would refuse.
    $effect(() => {
        const id = projectId;
        if (!id) return;
        let live = true;
        getProjectGitRemote(id)
            .then((remote) => { if (live) githubRemote = remote.github; })
            .catch(() => { githubRemote = false; });
        return () => { live = false; };
    });
</script>

<fieldset class="settings-section project-defaults">
    <h3 class="section-label">{t('settings.tab.projectDefaults')}</h3>
    <p class="section-description">{t('settings.project.description', { project: projectName })}</p>

    <div class="toggle-field">
        <div class="toggle-label-group">
            <span id="project-assisted-by-label" class="toggle-label">{t('settings.project.assistedBy')}</span>
            <span id="project-assisted-by-desc" class="toggle-desc">{t('settings.project.assistedByDesc')}</span>
        </div>
        <ToggleSwitch bind:checked={commitAssistedBy} ariaLabel={t('settings.project.assistedByAria')} ariaDescribedby="project-assisted-by-desc" onChange={() => onDirty?.()} />
    </div>

    <div class="assisted-by-field">
        <!-- The placeholder is the line buildAssistedBy (backend/exec/context.go) writes when the field is blank. -->
        <label>
            <span class="assisted-by-label">{t('settings.project.assistedByLine')}</span>
            <input
                type="text"
                class="settings-text-input"
                bind:value={commitAssistedByLine}
                maxlength={ASSISTED_BY_LINE_MAX}
                placeholder={'Assisted-by: MIKE:<model>'}
                disabled={!commitAssistedBy}
                autocomplete="off"
                spellcheck="false"
                aria-describedby="project-assisted-by-line-desc"
                oninput={() => onDirty?.()}
            />
        </label>
        <span id="project-assisted-by-line-desc" class="toggle-desc">{t('settings.project.assistedByLineDesc')}</span>
    </div>

    <div class="identity-block">
        <span class="toggle-label">{t('settings.project.gitAuthor')}</span>
        <label class="identity-field">
            <span class="identity-label">{t('settings.project.gitAuthorName')}</span>
            <input
                type="text"
                class="settings-text-input"
                bind:value={gitAuthorName}
                maxlength={IDENTITY_FIELD_MAX}
                placeholder={effectiveName || t('settings.project.gitAuthorUnset')}
                autocomplete="off"
                spellcheck="false"
                oninput={() => onDirty?.()}
            />
        </label>
        <label class="identity-field">
            <span class="identity-label">{t('settings.project.gitAuthorEmail')}</span>
            <input
                type="email"
                class="settings-text-input"
                bind:value={gitAuthorEmail}
                maxlength={IDENTITY_FIELD_MAX}
                placeholder={effectiveEmail || t('settings.project.gitAuthorUnset')}
                autocomplete="off"
                spellcheck="false"
                oninput={() => onDirty?.()}
            />
        </label>
    </div>

    <div class="publish-block">
        <div class="toggle-field">
            <div class="toggle-label-group">
                <span id="project-push-label" class="toggle-label">{t('settings.project.pushMode')}</span>
                <span id="project-push-desc" class="toggle-desc">{t('settings.project.pushModeDesc')}</span>
            </div>
            <ToggleSwitch bind:checked={pushInsteadOfMerge} ariaLabel={t('settings.project.pushModeAria')} ariaDescribedby="project-push-desc" onChange={() => onDirty?.()} />
        </div>
        <!-- A draft pull request exists only where one can be opened: publishing on, and a GitHub remote. -->
        {#if pushInsteadOfMerge && githubRemote}
            <div class="toggle-field">
                <div class="toggle-label-group">
                    <span id="project-draft-pr-label" class="toggle-label">{t('settings.project.draftPR')}</span>
                    <span id="project-draft-pr-desc" class="toggle-desc">{t('settings.project.draftPRDesc')}</span>
                </div>
                <ToggleSwitch bind:checked={githubDraftPR} ariaLabel={t('settings.project.draftPRAria')} ariaDescribedby="project-draft-pr-desc" onChange={() => onDirty?.()} />
            </div>
            <label class="token-field">
                <span class="identity-label">{t('settings.project.githubToken')}</span>
                <!-- Blank leaves the stored token alone, so the row's `github_token_set` is what the
                     placeholder reports; the token itself never reaches this field. -->
                <input
                    type="password"
                    class="settings-text-input"
                    bind:value={githubToken}
                    maxlength={GITHUB_TOKEN_MAX}
                    placeholder={githubTokenSet ? t('settings.project.githubTokenStored') : t('settings.project.githubTokenUnset')}
                    autocomplete="new-password"
                    spellcheck="false"
                    aria-describedby="project-github-token-desc"
                    oninput={() => onDirty?.()}
                />
                <span id="project-github-token-desc" class="toggle-desc">{t('settings.project.githubTokenDesc')}</span>
            </label>
        {/if}
    </div>

    <div class="mcp-block">
        <span class="toggle-label">{t('settings.project.mcp')}</span>
        {#if mcpOptions.length === 0}
            <span class="toggle-desc">{t('settings.project.mcpNone')}</span>
        {:else}
            {#each mcpOptions as server (server.id)}
                <label class="mcp-row">
                    <input
                        type="checkbox"
                        checked={projectEnablesMCPServer({ mcp_server_ids: mcpServerIDs }, server.id)}
                        onchange={(e) => toggle(server.id || '', (e.target as HTMLInputElement).checked)}
                    />
                    <span class="toggle-label">{server.name}</span>
                    <span class="mcp-row-url">{server.url}</span>
                </label>
            {/each}
        {/if}
    </div>
</fieldset>

<style>
    @import '$lib/styles/settings-section.css';
    .project-defaults {
        margin-bottom: 16px;
    }
    .mcp-block,
    .identity-block,
    .publish-block {
        display: flex;
        flex-direction: column;
        gap: 6px;
        padding-top: 12px;
        border-top: 1px solid var(--color-border);
    }
    .identity-block {
        padding-bottom: 12px;
    }
    /* No border: these belong to the publishing answer above them. */
    .token-field {
        display: flex;
        flex-direction: column;
        gap: 2px;
        max-width: 320px;
    }
    /* No border: the line belongs to the toggle above it. */
    .assisted-by-field {
        display: flex;
        flex-direction: column;
        gap: 4px;
        padding-bottom: 12px;
    }
    .assisted-by-field label,
    .identity-field {
        display: flex;
        flex-direction: column;
        gap: 2px;
        max-width: 320px;
    }
    .assisted-by-label,
    .identity-label {
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
    }
    /* A placeholder that carries a fact — the effective identity, or that a token is stored — reads as the
       label above it. */
    .assisted-by-field :global(.settings-text-input::placeholder),
    .identity-field :global(.settings-text-input::placeholder),
    .token-field :global(.settings-text-input::placeholder) {
        color: var(--color-text-tertiary);
        opacity: 1;
    }
    .assisted-by-field :global(.settings-text-input:disabled) {
        opacity: var(--opacity-disabled);
    }
    .mcp-row {
        display: flex;
        align-items: baseline;
        gap: 8px;
        cursor: pointer;
    }
    .mcp-row-url {
        font-family: var(--font-mono, monospace);
        font-size: var(--text-xs);
        overflow: hidden;
        text-overflow: ellipsis;
        white-space: nowrap;
    }
</style>
