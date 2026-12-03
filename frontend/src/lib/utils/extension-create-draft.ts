import type { MessageKey } from '$lib/i18n';
import { DOCKER_DEFAULT_CAPABILITIES } from '$lib/components/SandboxConfigModal/capabilities';

/** ExtensionCreateDraft is what the Create extension form holds: a name and what the extension should do. */
export interface ExtensionCreateDraft {
    name: string;
    description: string;
}

/** ExtensionCreateErrors is the catalog key of each field's complaint, or nothing when the draft may be sent. */
export type ExtensionCreateErrors = { name?: MessageKey; description?: MessageKey };

/**
 * validateExtensionCreateDraft checks the form. The type is never asked for: the agent in the first task
 * decides it, so a picker here would be a second, worse answer to a question the task already answers.
 * The server holds the real rule, so this stops a click that could only have been a refusal.
 */
export function validateExtensionCreateDraft(draft: ExtensionCreateDraft): ExtensionCreateErrors {
    const errors: ExtensionCreateErrors = {};
    if (!draft.name.trim()) {
        errors.name = 'settings.extensions.createNameRequired';
    } else if (!/[\p{L}\p{N}]/u.test(draft.name)) {
        errors.name = 'settings.extensions.createNameUnusable';
    }
    if (!draft.description.trim()) {
        errors.description = 'settings.extensions.createDescriptionRequired';
    }
    return errors;
}

/** ExtensionCreateSandboxOptions is what the create sends for its two recommendations: the sandbox columns. */
export interface ExtensionCreateSandboxOptions {
    networkIsolation: boolean;
    capabilities: string[];
}

/**
 * extensionCreateSandboxOptions is the wire form of the two answers, both off until the person touches one.
 * Allowing network means NOT isolating, which is the column's own sense. The answer has to ride the create:
 * a running task locks a project's sandbox settings.
 */
export function extensionCreateSandboxOptions(choice: {
    allowNetwork: boolean;
    defaultCapabilities: boolean;
}): ExtensionCreateSandboxOptions {
    return {
        networkIsolation: !choice.allowNetwork,
        capabilities: choice.defaultCapabilities ? [...DOCKER_DEFAULT_CAPABILITIES] : [],
    };
}
