import { appStore, dialogStore, uiStore } from '$lib/stores';

/**
 * ModalFlag is one modal that owns the Escape key while it is open. `store` + `field` name the property on
 * a store instance, which is what `__tests__/modal-state.unit.svelte.ts` enumerates; `open` says whether
 * that modal is up right now.
 */
export interface ModalFlag {
    store: 'uiStore' | 'appStore' | 'dialogStore';
    field: string;
    open: () => boolean;
}

/**
 * MODAL_FLAGS lists every modal that consumes Escape, so the app behind it does not react to one. A store
 * that grows a modal-shaped field fails `__tests__/modal-state.unit.svelte.ts`: list the field here, or
 * decline it in that file.
 *
 * @knipignore The completeness check enumerates the stores against the whole table.
 */
export const MODAL_FLAGS: readonly ModalFlag[] = [
    { store: 'uiStore', field: 'showCreateTask', open: () => uiStore.showCreateTask },
    { store: 'uiStore', field: 'showConfig', open: () => uiStore.showConfig },
    { store: 'uiStore', field: 'showTerminal', open: () => uiStore.showTerminal },
    { store: 'uiStore', field: 'showStats', open: () => uiStore.showStats },
    { store: 'uiStore', field: 'showSandboxConfig', open: () => uiStore.showSandboxConfig },
    { store: 'appStore', field: 'showEditTask', open: () => appStore.showEditTask },
    { store: 'dialogStore', field: 'confirmationSlot', open: () => dialogStore.confirmationSlot.pending !== null },
    { store: 'dialogStore', field: 'deleteProjectSlot', open: () => dialogStore.deleteProjectSlot.pending !== null },
    { store: 'dialogStore', field: 'commitDialogSlot', open: () => dialogStore.commitDialogSlot.pending !== null },
    { store: 'dialogStore', field: 'compressContextDialogSlot', open: () => dialogStore.compressContextDialogSlot.pending !== null },
];

/** isAnyModalOpen is true when any modal owns the Escape key, which the app behind
 *  must not react to. The explorer views' Escape handlers, the board and task-view
 *  shortcut gates and the start-task shortcut all ask it, so a new modal needs no
 *  new check. */
export function isAnyModalOpen(): boolean {
    return MODAL_FLAGS.some((flag) => flag.open());
}
