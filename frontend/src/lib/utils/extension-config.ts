import type { Extension, SchemaProperty } from '$lib/types';
import { memoryLimitToInput, parseMemoryLimitMB } from './memory-stats';

export interface ConfigField {
    key: string;
    title: string;
    type: string;
    description?: string;
    default?: any;
    sensitive?: boolean;
    enum?: any[];
}

/**
 * HOST_OWNED_LSP_CONFIG_KEY is the sandbox memory limit, which is host-owned for an LSP extension: the
 * extension sandbox manager enforces it, and every LSP extension gets the option — an extension must not
 * and need not declare it. The edit form renders it in its own Sandbox section, seeded from
 * `sandbox_config`.
 */
export const HOST_OWNED_LSP_CONFIG_KEY = 'memory_limit';

/**
 * HOST_OWNED_AGENT_CONFIG_KEY is `sandbox_mount`: the host folders an agent extension may see are saved by
 * their own endpoint, so the edit form shows no field for it and never sends it.
 */
const HOST_OWNED_AGENT_CONFIG_KEY = 'sandbox_mount';

/** @knipignore The extension type decides every other rule here, so it gets its own case. */
export function isLspExtension(ext: Extension | null | undefined): boolean {
    return ext?.type === 'lsp';
}

/**
 * isChoiceField says whether the declared values are the field's whole value space: a string field with a
 * list. An absent type was already read as a string by `effectiveConfigFields`. `SchemaProp.isChoice`
 * holds the same rule in Go.
 */
export function isChoiceField(field: ConfigField): boolean {
    return field.type === 'string' && !!field.enum?.length;
}

/**
 * configChoiceValue is the choice a field shows: the stored value when the list declares it, otherwise the
 * schema default, which the load guarantees is one of the entries. `initialEditConfig` writes it into the
 * draft too, so what the field shows is what Save sends.
 */
export function configChoiceValue(config: Record<string, any>, field: ConfigField): any {
    const stored = config[field.key];
    return field.enum?.includes(stored) ? stored : field.default;
}

function isAgentExtension(ext: Extension | null | undefined): boolean {
    return ext?.type === 'agent';
}

/**
 * effectiveConfigFields are the config fields the edit form shows. A field the app manages itself is left
 * out: `memory_limit` for language servers, `sandbox_mount` for agents.
 */
export function effectiveConfigFields(ext: Extension | null | undefined): ConfigField[] {
    const schema = ext?.manifest.config_schema;
    if (!schema?.properties) return [];
    return schema.properties
        .filter((p) => !(isLspExtension(ext) && p.key === HOST_OWNED_LSP_CONFIG_KEY))
        .filter((p) => !(isAgentExtension(ext) && p.key === HOST_OWNED_AGENT_CONFIG_KEY))
        .map((p: SchemaProperty) => ({
            key: p.key,
            title: p.title || p.key,
            description: p.description,
            type: p.type || 'string',
            default: p.default,
            sensitive: p.sensitive || false,
            enum: p.enum,
        }));
}

/**
 * initialEditConfig builds the edit form's opening values. For an LSP extension `memory_limit` is seeded
 * from the effective `sandbox_config` value — the host-owned source of truth — so the form shows the limit
 * in force (0 = no limit).
 */
export function initialEditConfig(ext: Extension): Record<string, any> {
    const config: Record<string, any> = { ...ext.config };
    if (isLspExtension(ext)) {
        config[HOST_OWNED_LSP_CONFIG_KEY] = ext.sandbox_config?.memory_limit ?? 0;
    }
    if (isAgentExtension(ext)) {
        // Deleted rather than hidden: sending the field back counts as a write, which the server refuses.
        delete config[HOST_OWNED_AGENT_CONFIG_KEY];
    }
    // A stored word the list no longer declares is written back as the default, or Save would refuse it.
    for (const field of effectiveConfigFields(ext)) {
        if (isChoiceField(field) && field.key in config) {
            config[field.key] = configChoiceValue(config, field);
        }
    }
    return config;
}

/**
 * configNumberValue is the number a form field opens with. A memory limit renders blank for "no limit",
 * where every other field shows its stored value or the schema default.
 */
export function configNumberValue(config: Record<string, any>, field: ConfigField): number | null {
    const raw = config[field.key] ?? field.default;
    return field.key === HOST_OWNED_LSP_CONFIG_KEY ? memoryLimitToInput(raw) : raw;
}

/** configNumberInput reads what typing means: blank, 0 or a negative limit are the numeric 0, which is unlimited. */
export function configNumberInput(key: string, raw: string): number {
    return key === HOST_OWNED_LSP_CONFIG_KEY ? parseMemoryLimitMB(raw) : Number(raw);
}
