import type { SandboxNetworkStats, SandboxNetworkFlow, Task } from '$lib/types';
import { formatBytes } from '$lib/utils/format';
import { t } from '$lib/i18n';

/**
 * sandboxNetworkSummary is the shield tooltip's network sentence: how many connections the container
 * holds and what its run has moved, or null while nothing can be said about it.
 */
export function sandboxNetworkSummary(stats: SandboxNetworkStats | null | undefined): string | null {
    if (!stats) return null;
    const count = (stats.flows?.length ?? 0) + (stats.closed?.length ?? 0);
    if (count === 0 && stats.rx_total <= 0 && stats.tx_total <= 0 && (stats.blocked?.length ?? 0) === 0) return null;
    return t('task.sandboxTip.network', { count, down: formatBytes(stats.rx_total), up: formatBytes(stats.tx_total) });
}

/**
 * sandboxNetworkTotals formats the panel's transferred line: both directions, guest's side.
 */
export function sandboxNetworkTotals(stats: SandboxNetworkStats): string {
    return `\u2193 ${formatBytes(stats.rx_total)}  \u2191 ${formatBytes(stats.tx_total)}`;
}

/**
 * taskSandboxNetFallback is the panel's cumulative network record after a server restart: the two
 * totals the relay's stop sink banked on the task row. The durable panel supplies the rows; this
 * fallback keeps the totals visible while that frame is loading.
 */
export function taskSandboxNetFallback(task: Task): SandboxNetworkStats | null {
    const rx = task.sandbox_net_rx_total ?? 0;
    const tx = task.sandbox_net_tx_total ?? 0;
    if (rx <= 0 && tx <= 0) return null;
    return { running: false, rx_total: rx, tx_total: tx };
}

/** Flows grouped by peer, protocol, and state, with summed bytes. */
export interface FlowPeerGroup {
    remote: string;
    host?: string;
    proto?: number;
    state: string;
    runId?: number;
    rxBytes: number;
    txBytes: number;
}

/**
 * groupFlowsByPeer folds socket-level relay rows by run, state, protocol, and remote address,
 * summing bytes and preserving first-appearance order. Run identity prevents equal peers from
 * different container runs being folded into one historical row.
 */
export function groupFlowsByPeer(flows: SandboxNetworkFlow[]): FlowPeerGroup[] {
    const groups = new Map<string, FlowPeerGroup>();
    for (const f of flows) {
        const key = `${f.run_id ?? 0}\u0000${f.state}\u0000${f.proto ?? ''}\u0000${f.remote}`;
        const existing = groups.get(key);
        if (!existing) {
            groups.set(key, {
                remote: f.remote, host: f.host, proto: f.proto, state: f.state, runId: f.run_id,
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

export type DNSBadgeTone = 'configured' | 'other' | null;

interface RemoteParts {
    host: string;
    port: string;
}

function remoteParts(remote: string): RemoteParts | null {
    const match = /^(?:\[([^\]]+)\]|([^:]+)):(\d+)$/.exec(remote);
    if (!match) return null;
    return { host: match[1] ?? match[2], port: match[3] };
}

function addressHost(address: string): string {
    const parts = remoteParts(address);
    if (parts) return parts.host.toLowerCase();
    return address.replace(/^\[|\]$/g, '').toLowerCase();
}

// Guest resolver handed to the guest; the relay answers it and forwards to the
// `dns_servers` upstreams (pkg/netrelay.GuestResolverAddr).
const GUEST_RESOLVER_ADDR = '169.254.1.1';

/**
 * dnsBadgeTone returns 'configured' for the guest resolver or a peer in `dns_servers`,
 * 'other' for any other UDP/53 peer, and null for TCP/53 and unknown protocols.
 */
export function dnsBadgeTone(remote: string, proto: number | undefined, dnsServers: readonly string[] = []): DNSBadgeTone {
    const parts = remoteParts(remote);
    if (proto !== 17 || parts?.port !== '53') return null;
    const host = parts.host.toLowerCase();
    return host === GUEST_RESOLVER_ADDR || dnsServers.some(server => addressHost(server) === host) ? 'configured' : 'other';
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
