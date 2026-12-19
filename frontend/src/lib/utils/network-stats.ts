import type { SandboxNetworkStats } from '$lib/types';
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
