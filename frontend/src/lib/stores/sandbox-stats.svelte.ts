import type { SandboxMemoryStats } from '$lib/types';

/**
 * SandboxStatsStore holds the most recent sandbox memory stats per task, written by `sandbox_stats`
 * task events on the app stream. Entries persist for the session: when a task goes idle the server
 * stops pushing, and the screen keeps the last usage it received. Only task deletion removes an entry.
 *
 * @knipignore The tests build their own instance.
 */
export class SandboxStatsStore {
    private stats = $state.raw<Record<string, SandboxMemoryStats>>({});

    set(taskId: string, stats: SandboxMemoryStats): void {
        this.stats = { ...this.stats, [taskId]: stats };
    }

    get(taskId: string): SandboxMemoryStats | null {
        return this.stats[taskId] ?? null;
    }

    remove(taskId: string): void {
        if (!(taskId in this.stats)) return;
        const next = { ...this.stats };
        delete next[taskId];
        this.stats = next;
    }
}

export const sandboxStatsStore = new SandboxStatsStore();
