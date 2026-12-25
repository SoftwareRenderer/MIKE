/**
 * useMultiSelectActions listens for the events MultiSelectBar dispatches on the window and delegates
 * them to view-specific callbacks. setup() registers the listeners and returns the teardown; call the
 * first from an `$effect` and the second from its cleanup.
 */
import { MultiSelect } from './use-multi-select.svelte';

export interface MultiSelectActionsOptions {
    /** Called when the person clicks "Delete N tasks" in the floating bar. */
    onDelete: (taskIds: string[], titles: string[]) => Promise<void>;
    /** Called when the person clicks "Start N tasks" in the floating bar. */
    onStart: (taskIds: string[]) => Promise<void>;
    /** Called when the person changes the model for the selected tasks in the floating bar. */
    onModelChange?: (taskIds: string[], providerUrl: string, modelName: string | undefined, reasoningEffort: string | undefined) => Promise<void>;
    /** Called when the person confirms a bulk move to one of the board's columns. */
    onMove?: (taskIds: string[], status: string) => Promise<void>;
}

export function useMultiSelectActions(options: MultiSelectActionsOptions) {
    const multiSelect = new MultiSelect();

    function handleDelete(e: CustomEvent) {
        const taskIds = e.detail.taskIds as string[];
        const titles = e.detail.titles as string[];
        options.onDelete(taskIds, titles).finally(() => {
            multiSelect.clear();
        });
    }

    function handleStart(e: CustomEvent) {
        const taskIds = e.detail.taskIds as string[];
        options.onStart(taskIds).finally(() => {
            multiSelect.clear();
        });
    }

    function handleModelChange(e: CustomEvent) {
        // The modal dispatches empty taskIds, so the live selection is used instead.
        const taskIds = multiSelect.toArray();
        const providerUrl = e.detail.providerUrl as string;
        const modelName = e.detail.modelName as string | undefined;
        const reasoningEffort = e.detail.reasoningEffort as string | undefined;
        if (options.onModelChange) {
            options.onModelChange(taskIds, providerUrl, modelName, reasoningEffort).finally(() => {
                multiSelect.clear();
            });
        }
    }

    function handleMove(e: CustomEvent) {
        const taskIds = e.detail.taskIds as string[];
        const status = e.detail.status as string;
        if (options.onMove) {
            options.onMove(taskIds, status).finally(() => {
                multiSelect.clear();
            });
        }
    }

    /** setup registers the window listeners and returns the teardown. */
    function setup(): () => void {
        window.addEventListener('multi-select-delete', handleDelete as EventListener);
        window.addEventListener('multi-select-start', handleStart as EventListener);
        window.addEventListener('multi-select-model', handleModelChange as EventListener);
        window.addEventListener('multi-select-move', handleMove as EventListener);
        return () => {
            window.removeEventListener('multi-select-delete', handleDelete as EventListener);
            window.removeEventListener('multi-select-start', handleStart as EventListener);
            window.removeEventListener('multi-select-model', handleModelChange as EventListener);
            window.removeEventListener('multi-select-move', handleMove as EventListener);
        };
    }

    return { multiSelect, setup };
}
