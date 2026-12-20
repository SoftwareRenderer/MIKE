import { describe, expect, it } from 'vitest';
import { groupFlowsByPeer, isDNSPeer, sandboxNetworkSummary, sandboxNetworkTotals } from '../network-stats';
import type { SandboxNetworkFlow, SandboxNetworkStats } from '$lib/types';

function flow(remote: string, rx: number, tx: number): SandboxNetworkFlow {
    return { state: 'established', local: '10.0.2.100:5000', remote, rx_bytes: rx, tx_bytes: tx };
}

function guestFlow(localPort: number, remote: string, rx: number, tx: number, state = 'open', host?: string): SandboxNetworkFlow {
    return { state, local: `10.0.2.100:${localPort}`, remote, host, rx_bytes: rx, tx_bytes: tx };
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

describe('groupFlowsByPeer', () => {
    it('folds the sockets one peer was reached over into one row with the bytes summed', () => {
        const groups = groupFlowsByPeer([
            guestFlow(50000, '169.254.1.1:53', 0, 64),
            guestFlow(50001, '169.254.1.1:53', 0, 64),
            guestFlow(50002, '169.254.1.1:53', 512, 64),
        ]);
        expect(groups).toHaveLength(1);
        expect(groups[0]).toMatchObject({ remote: '169.254.1.1:53', state: 'open', rxBytes: 512, txBytes: 192 });
    });

    it('keeps two ports of one address apart, because a port names a different service', () => {
        const groups = groupFlowsByPeer([
            guestFlow(50000, '169.254.1.1:53', 0, 64),
            guestFlow(50001, '169.254.1.1:443', 0, 64),
        ]);
        expect(groups.map(g => g.remote)).toEqual(['169.254.1.1:53', '169.254.1.1:443']);
    });

    it('keeps one peer\'s live row apart from its closed rows, so each row states one state', () => {
        const groups = groupFlowsByPeer([
            guestFlow(50000, '1.2.3.4:443', 10, 5, 'open'),
            guestFlow(50001, '1.2.3.4:443', 10, 5, 'closed'),
        ]);
        expect(groups.map(g => g.state)).toEqual(['open', 'closed']);
    });

    it('keeps the relay\'s order of peers, not an order by folded size', () => {
        const groups = groupFlowsByPeer([
            guestFlow(50000, '10.0.0.1:443', 1, 1),
            guestFlow(50001, '10.0.0.2:443', 1, 1),
            guestFlow(50002, '10.0.0.1:443', 1, 1),
            guestFlow(50003, '10.0.0.1:443', 1, 1),
        ]);
        expect(groups.map(g => g.remote)).toEqual(['10.0.0.1:443', '10.0.0.2:443']);
    });

    it('shows the peer name a later flow carried on the row that was born without one', () => {
        const groups = groupFlowsByPeer([
            guestFlow(50000, '104.20.23.154:80', 10, 5),
            guestFlow(50001, '104.20.23.154:80', 10, 5, 'open', 'example.com'),
            guestFlow(50002, '104.20.23.154:80', 10, 5),
        ]);
        expect(groups).toHaveLength(1);
        expect(groups[0]?.host).toBe('example.com');
    });
});

describe('isDNSPeer', () => {
    it('names the relay\'s resolver as the peer of a lookup row', () => {
        expect(isDNSPeer('169.254.1.1:53')).toBe(true);
    });

    it('keeps a port that only looks like the resolver port apart, because 5353 is mDNS', () => {
        expect(isDNSPeer('169.254.1.1:5353')).toBe(false);
        expect(isDNSPeer('169.254.1.1:153')).toBe(false);
        expect(isDNSPeer('1.2.3.4:443')).toBe(false);
    });

    it('reads the port of a bracketed address rather than its last hextet', () => {
        expect(isDNSPeer('[2001:db8::1]:53')).toBe(true);
        expect(isDNSPeer('[2001:db8::53]:443')).toBe(false);
    });

    it('says nothing about a peer with no port', () => {
        expect(isDNSPeer('example.com')).toBe(false);
    });
});
