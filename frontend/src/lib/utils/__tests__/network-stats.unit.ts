import { describe, expect, it } from 'vitest';
import { dnsBadgeTone, groupFlowsByPeer, sandboxNetworkSummary, sandboxNetworkTotals } from '../network-stats';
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

    it('reports durable rows after the container has stopped', () => {
        const title = sandboxNetworkSummary(stats({
            running: false,
            closed: [flow('1.2.3.4:443', 30, 11)],
            rx_total: 30,
            tx_total: 11,
        }));
        expect(title).toContain('1 connection');
        expect(title).toContain('↓30 B');
        expect(title).toContain('↑11 B');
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
            guestFlow(50001, '104.20.23.154:80', 10, 5, 'open', 'example.org'),
            guestFlow(50002, '104.20.23.154:80', 10, 5),
        ]);
        expect(groups).toHaveLength(1);
        expect(groups[0]?.host).toBe('example.org');
    });

    it('keeps equal peers from different runs apart while folding repeated sockets within one run', () => {
        const groups = groupFlowsByPeer([
            { ...guestFlow(50000, '1.2.3.4:443', 10, 5), run_id: 1 },
            { ...guestFlow(50001, '1.2.3.4:443', 20, 6), run_id: 2 },
            { ...guestFlow(50002, '1.2.3.4:443', 30, 7), run_id: 1 },
        ]);
        expect(groups).toHaveLength(2);
        expect(groups.map(group => group.runId)).toEqual([1, 2]);
        expect(groups[0]).toMatchObject({ rxBytes: 40, txBytes: 12 });
        expect(groups[1]).toMatchObject({ rxBytes: 20, txBytes: 6 });
    });

    it('keeps DNS and non-DNS protocols to one peer and port in separate rows', () => {
        const groups = groupFlowsByPeer([
            { ...guestFlow(50000, '192.0.2.1:53', 10, 5), proto: 17 },
            { ...guestFlow(50001, '192.0.2.1:53', 20, 6), proto: 6 },
        ]);
        expect(groups).toHaveLength(2);
        expect(groups.map(group => group.proto)).toEqual([17, 6]);
        expect(groups.map(group => group.txBytes)).toEqual([5, 6]);
    });
});

describe('dnsBadgeTone', () => {
    it('uses the configured tone for operator-configured DNS servers', () => {
        expect(dnsBadgeTone('169.254.1.1:53', 17, ['169.254.1.1'])).toBe('configured');
        expect(dnsBadgeTone('192.168.1.1:53', 17, ['169.254.1.1:53', '192.168.1.1'])).toBe('configured');
    });

    it('uses the configured tone for the relay guest resolver, which is not an upstream', () => {
        expect(dnsBadgeTone('169.254.1.1:53', 17, [])).toBe('configured');
        expect(dnsBadgeTone('169.254.1.1:53', 17, ['192.168.1.1', '8.8.8.8'])).toBe('configured');
    });

    it('uses the other tone for DNS activity to any other server', () => {
        expect(dnsBadgeTone('8.8.8.8:53', 17, ['169.254.1.1'])).toBe('other');
        expect(dnsBadgeTone('8.8.8.8:53', 17, [])).toBe('other');
    });

    it('does not badge TCP/53, missing protocol, other ports, or a peer without a port', () => {
        expect(dnsBadgeTone('169.254.1.1:53', 6, ['169.254.1.1'])).toBeNull();
        expect(dnsBadgeTone('169.254.1.1:53', undefined, ['169.254.1.1'])).toBeNull();
        expect(dnsBadgeTone('169.254.1.1:5353', 17, ['169.254.1.1'])).toBeNull();
        expect(dnsBadgeTone('1.2.3.4:443', 17, [])).toBeNull();
        expect(dnsBadgeTone('example.org', 17, [])).toBeNull();
    });

    it('reads bracketed IPv6 peers and configured addresses', () => {
        expect(dnsBadgeTone('[2001:db8::1]:53', 17, ['2001:db8::1'])).toBe('configured');
        expect(dnsBadgeTone('[2001:db8::53]:53', 17, ['2001:db8::1'])).toBe('other');
        expect(dnsBadgeTone('[2001:db8::53]:443', 17, [])).toBeNull();
    });
});
