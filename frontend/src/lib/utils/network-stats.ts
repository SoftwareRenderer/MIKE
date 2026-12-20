import type { SandboxNetworkStats, SandboxNetworkFlow, Task } from '$lib/types';
import { formatBytes } from '$lib/utils/format';
import { t } from '$lib/i18n';

/**
 * sandboxNetworkSummary is the shield tooltip's network sentence: how many connections the container
 * holds and what its run has moved, or null while nothing can be said about it.
 */
export function sandboxNetworkSummary(stats: SandboxNetworkStats | null | undefined): string | null {
    if (!stats?.running) return null;
    const count = stats.flows?.length ?? 0;
    if (count === 0 && stats.rx_total <= 0 && stats.tx_total <= 0) return null;
    return t('task.sandboxTip.network', { count, down: formatBytes(stats.rx_total), up: formatBytes(stats.tx_total) });
}

/**
 * sandboxNetworkTotals formats the panel's transferred line: both directions, guest's side.
 */
export function sandboxNetworkTotals(stats: SandboxNetworkStats): string {
    return `\u2193 ${formatBytes(stats.rx_total)}  \u2191 ${formatBytes(stats.tx_total)}`;
}

/**
 * taskSandboxNetFallback is the panel's last-run network record after a server restart: the two
 * totals the relay's stop sink banked on the task row. The flow ledger itself was live and is
 * gone — the same shape a memory bar keeps when its container is.
 */
export function taskSandboxNetFallback(task: Task): SandboxNetworkStats | null {
    const rx = task.sandbox_net_rx_total ?? 0;
    const tx = task.sandbox_net_tx_total ?? 0;
    if (rx <= 0 && tx <= 0) return null;
    return { running: false, rx_total: rx, tx_total: tx };
}

/**
 * FlowPeerGroup is one row of the panel's flow table: the flows the relay reported toward one peer in
 * one state, with their bytes summed.
 */
export interface FlowPeerGroup {
    remote: string;
    host?: string;
    state: string;
    rxBytes: number;
    txBytes: number;
}

/**
 * groupFlowsByPeer folds a flow list to one row per peer. The relay keys a flow by the guest's socket
 * as well as the peer's, so one peer reached from several sockets arrives as several rows — a DNS
 * server repeats one address per query. The port and the state stay in the key: the port names which
 * service was reached, and the state keeps a peer's live rows apart from its closed ones. Only the peer
 * and the summed bytes reach the screen, so no socket count is kept. Groups come back in first-appearance
 * order, which is the relay's own ordering.
 */
export function groupFlowsByPeer(flows: SandboxNetworkFlow[]): FlowPeerGroup[] {
    const groups = new Map<string, FlowPeerGroup>();
    for (const f of flows) {
        const key = `${f.state}\u0000${f.remote}`;
        const existing = groups.get(key);
        if (!existing) {
            groups.set(key, {
                remote: f.remote, host: f.host, state: f.state,
                rxBytes: f.rx_bytes, txBytes: f.tx_bytes,
            });
            continue;
        }
        existing.rxBytes += f.rx_bytes;
        existing.txBytes += f.tx_bytes;
        // A flow born before the resolver named the address still shows the name a later row carries.
        if (!existing.host) existing.host = f.host;
    }
    return [...groups.values()];
}

/**
 * isDNSPeer says whether a peer is the relay's own resolver service: every name the container resolved
 * was a flow toward port 53, so that row is name resolution rather than something the task connected to
 * on purpose. The wire form is "ip:port", an IPv6 bracketed, so the port follows the last colon.
 */
export function isDNSPeer(remote: string): boolean {
    return remote.slice(remote.lastIndexOf(':') + 1) === '53';
}

/**
 * networkRuleRowError returns why a typed allow-list entry cannot be saved, or '' when it can. The
 * full grammar is the server's (`types.NormalizeSandboxNetworkRule`); these are the shapes the
 * editor should refuse to accept before a save round-trip.
 */
export function networkRuleRowError(rule: string): string {
    if (rule === '') return t('sandbox.netRuleEmpty');
    if (/\s/.test(rule)) return t('sandbox.netRuleSpaces');
    if (rule === '*') return t('sandbox.netRuleStar');
    let port = '';
    if (rule.includes(']')) {
        const tail = rule.slice(rule.lastIndexOf(']') + 1);
        if (!tail.startsWith(':')) return t('sandbox.netRuleMalformed');
        port = tail.slice(1);
    } else if (rule.split(':').length === 2) { // host:port — a bare IPv6 carries two colons at least
        port = rule.slice(rule.indexOf(':') + 1);
    }
    if (port !== '' && !/^\d+(-\d+)?$/.test(port)) return t('sandbox.netRulePort');
    return '';
}
