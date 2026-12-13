/**
 * Capability catalog — the single source of truth for sandboxed UI extensions.
 *
 * The host grants an extension the intersection of its manifest `permissions`
 * and this catalog. Anything not here is unreachable.
 */
import type { CapabilityDef } from './types';
import { createTaskCapabilities } from './handlers/createTask';
import { networkCapabilities } from './handlers/network';
import { configCapabilities } from './handlers/config';
import { logCapabilities } from './handlers/log';
import { uiCapabilities } from './handlers/ui';
import { storageCapabilities } from './handlers/storage';
import { editorCapabilities } from './handlers/editor';
import { fsCapabilities } from './handlers/fs';
import { themeCapabilities } from './handlers/theme';
import { previewCapabilities } from './handlers/preview';
import { boardCapabilities } from './handlers/board';
import { dialogCapabilities } from './handlers/dialog';
import { chatCapabilities } from './handlers/chat';

export {
    CAP_CREATE_TASK_INSERT_TEXT,
    CAP_CREATE_TASK_PASTE,
} from './handlers/createTask';
export {
    CAP_NETWORK_PROXY,
} from './handlers/network';
export {
    CAP_CONFIG_GET,
} from './handlers/config';
export {
    CAP_LOG_WRITE,
} from './handlers/log';
export {
    CAP_UI_STATUS,
    CAP_UI_SET_SIZE,
    CAP_UI_MODAL,
    CAP_UI_MODAL_UPDATE,
    CAP_UI_MODAL_CLOSE,
    CAP_UI_MODAL_BUTTON_CLICK,
} from './handlers/ui';
export {
    CAP_STORAGE_SET,
} from './handlers/storage';
export {
    CAP_EDITOR_ADD_FOOTER_BUTTON,
    CAP_EDITOR_REMOVE_FOOTER_BUTTON,
    CAP_EDITOR_FOOTER_CLICK,
    CAP_EDITOR_GET_CONTENT,
    CAP_EDITOR_SET_CONTENT,
    CAP_EDITOR_SET_OVERLAY,
    CAP_EDITOR_CONTENT_CHANGE,
    CAP_EDITOR_SAVE,
} from './handlers/editor';
export { CAP_FS_GET_BYTES } from './handlers/fs';
export {
    CAP_THEME_GET,
    CAP_THEME_UPDATE,
} from './handlers/theme';
export {
    CAP_PREVIEW_SERVE,
    CAP_PREVIEW_SERVE_SCRIPTS,
    CAP_PREVIEW_SERVE_NETWORK,
    CAP_PREVIEW_RELEASE,
    CAP_PREVIEW_NAV_STATE,
} from './handlers/preview';
export {
    CAP_BOARD_ADD_COLUMN_BUTTON,
    CAP_BOARD_REMOVE_COLUMN_BUTTON,
    CAP_BOARD_COLUMN_BUTTON_CLICK,
} from './handlers/board';
export { CAP_DIALOG_SAVE } from './handlers/dialog';
export { CAP_CHAT_GET_ROWS } from './handlers/chat';

/** Fully-qualified capability name → definition. */
export const SUPPORTED_CAPABILITIES: Record<string, CapabilityDef> = {
    ...createTaskCapabilities,
    ...networkCapabilities,
    ...configCapabilities,
    ...logCapabilities,
    ...uiCapabilities,
    ...storageCapabilities,
    ...editorCapabilities,
    ...fsCapabilities,
    ...themeCapabilities,
    ...previewCapabilities,
    ...boardCapabilities,
    ...dialogCapabilities,
    ...chatCapabilities,
};

/**
 * Compute the set of capabilities to grant an extension. The result is always a subset of the
 * manifest's requested permissions that exist in the catalog — least privilege — and a name
 * that is unknown or unsupported is dropped. An implied permission needs no manifest
 * declaration; `ExtensionHostChannel` applies it.
 */
export function computeGrants(requested: string[] | undefined): string[] {
    if (!requested || !Array.isArray(requested)) return [];
    const seen = new Set<string>();
    const out: string[] = [];
    for (const name of requested) {
        if (SUPPORTED_CAPABILITIES[name] && !seen.has(name)) {
            seen.add(name);
            out.push(name);
        }
    }
    return out;
}
