import type { SandboxNetworkStats } from '$lib/types';

/**
 * SandboxNetworkStore holds the latest combined sandbox network history per task, written by
 * `sandbox_network_stats` task events on the app stream. Entries persist for the session: when a task
 * goes idle the server stops pushing, and the screen keeps the last combined flow table it received.
 * A subscription after a reload replaces it with the durable history; only task deletion removes it.
 *
 * @knipignore The tests build their own instance.
 */
export class SandboxNetworkStore {
    private stats = $state.raw<Record<string, SandboxNetworkStats>>({});

    set(taskId: string, stats: SandboxNetworkStats): void {
        this.stats = { ...this.stats, [taskId]: stats };
    }

    get(taskId: string): SandboxNetworkStats | null {
        return this.stats[taskId] ?? null;
    }

    remove(taskId: string): void {
        if (!(taskId in this.stats)) return;
        const next = { ...this.stats };
        delete next[taskId];
        this.stats = next;
    }
}

export const sandboxNetworkStore = new SandboxNetworkStore();
