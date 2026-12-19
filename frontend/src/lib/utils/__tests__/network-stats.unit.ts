import { describe, expect, it } from 'vitest';
import { sandboxNetworkSummary, sandboxNetworkTotals } from '../network-stats';
import type { SandboxNetworkFlow, SandboxNetworkStats } from '$lib/types';

function flow(remote: string, rx: number, tx: number): SandboxNetworkFlow {
    return { state: 'established', local: '10.0.2.100:5000', remote, rx_bytes: rx, tx_bytes: tx };
}

function stats(overrides: Partial<SandboxNetworkStats> = {}): SandboxNetworkStats {
    return { running: true, rx_total: 0, tx_total: 0, ...overrides };
}

describe('sandboxNetworkSummary', () => {
    it('says nothing while the container is unknown or stopped', () => {
        expect(sandboxNetworkSummary(null)).toBeNull();
        expect(sandboxNetworkSummary(stats({ running: false }))).toBeNull();
    });

    it('says nothing before the run has moved or held anything', () => {
        expect(sandboxNetworkSummary(stats())).toBeNull();
        expect(sandboxNetworkSummary(stats({ flows: [] }))).toBeNull();
    });

    it('counts one connection with its run bytes', () => {
        const title = sandboxNetworkSummary(stats({ flows: [flow('1.2.3.4:443', 1024, 512)], rx_total: 1024, tx_total: 512 }));
        expect(title).toContain('1 connection');
        expect(title).toContain('↓1.0 KB');
        expect(title).toContain('↑512 B');
    });

    it('pluralizes the connection count', () => {
        const title = sandboxNetworkSummary(stats({
            flows: [flow('1.2.3.4:443', 10, 5), flow('5.6.7.8:80', 20, 6)],
            rx_total: 30,
            tx_total: 11,
        }));
        expect(title).toContain('2 connections');
    });

    it('reports bytes after the last connection closed, so a quiet run still reads as having networked', () => {
        const title = sandboxNetworkSummary(stats({ flows: [], rx_total: 30, tx_total: 11 }));
        expect(title).toContain('0 connections');
    });
});

describe('sandboxNetworkTotals', () => {
    it('names both directions in the guest\'s voice', () => {
        expect(sandboxNetworkTotals(stats({ rx_total: 2048, tx_total: 900 }))).toBe('↓ 2.0 KB  ↑ 900 B');
    });
});
