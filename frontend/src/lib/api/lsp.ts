import type { LSPSandboxMemory } from '../types';
import { API_BASE, apiFetch } from './helpers';

/** fetchLSPSandboxMemory reads the memory usage of the LSP extension sandbox serving one workspace
 *  and file — the cgroup stats of the language server's gVisor container, and how it ended if it stopped.
 *  It resolves to null on any failure (no LSP for the file, no running sandbox, non-200, network error);
 *  the caller shows a fallback row. */
export async function fetchLSPSandboxMemory(workspace: string, file: string): Promise<LSPSandboxMemory | null> {
    if (!workspace || !file) return null;
    try {
        const params = new URLSearchParams({ workspace, file });
        const res = await apiFetch(`${API_BASE}/lsp/memory?${params.toString()}`, { method: 'GET' });
        if (!res.ok) return null;
        return (await res.json()) as LSPSandboxMemory;
    } catch {
        return null;
    }
}
