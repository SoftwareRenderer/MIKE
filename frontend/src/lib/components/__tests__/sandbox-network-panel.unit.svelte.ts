import { describe, it, expect, vi, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';
import { t } from '$lib/i18n';

vi.mock('$lib/assets/icons/shield.svg?raw', () => ({ default: '' }));
vi.mock('$lib/components/Icon.svelte', () => ({ default: () => '' }));

vi.mock('$lib/api', () => ({
    getProject: vi.fn().mockResolvedValue({
        id: 'p1',
        name: 'Test Project',
        sandbox_enabled: true,
        sandbox_network_isolation: false,
        sandbox_memory_limit: 1024,
    }),
    dismissMemoryAlert: vi.fn().mockResolvedValue({}),
}));

import SandboxPanel from '$lib/components/SandboxPanel.svelte';
import type { Task, SandboxNetworkStats } from '$lib/types';
import { SandboxNetworkStore } from '$lib/stores/sandbox-network.svelte';

const task = { id: 'task-1', project_id: 'p1', status: 'in_progress', title: 'T' } as unknown as Task;

function netStats(overrides: Partial<SandboxNetworkStats> = {}): SandboxNetworkStats {
    return { running: true, rx_total: 0, tx_total: 0, ...overrides };
}

function renderPanel(stats: SandboxNetworkStats | null) {
    return render(SandboxPanel, {
        props: { task, stats: null, netStats: stats, onClose: () => {} },
    });
}

afterEach(cleanup);

describe('SandboxPanel network section', () => {
    it('draws one row per live flow with both byte directions', async () => {
        const { container } = renderPanel(netStats({
            flows: [
                { state: 'established', local: '10.0.2.100:5000', remote: '151.101.0.81:80', rx_bytes: 2048, tx_bytes: 512 },
                { state: 'syn-sent', local: '10.0.2.100:5001', remote: '93.184.216.34:443', rx_bytes: 0, tx_bytes: 64 },
            ],
            rx_total: 2048,
            tx_total: 576,
        }));
        const rows = Array.from(container.querySelectorAll('.net-flows tbody tr'));
        expect(rows).toHaveLength(2);
        expect(rows[0].textContent).toContain('151.101.0.81:80');
        expect(rows[0].textContent).toContain('established');
        expect(rows[0].textContent).toContain('2.0 KB');
        expect(rows[1].textContent).toContain('syn-sent');
    });

    it('names the silence when the container holds nothing', () => {
        const { container } = renderPanel(netStats({ flows: [] }));
        expect(container.querySelector('.net-none')?.textContent).toContain(t('sandbox.networkNone'));
    });

    it('lists closed flows under a counted heading, so the run history stays readable after the fact', () => {
        const { container } = renderPanel(netStats({
            flows: [],
            closed: [
                { state: 'established', local: '10.0.2.100:5000', remote: '1.2.3.4:443', rx_bytes: 1024, tx_bytes: 256 },
                { state: 'established', local: '10.0.2.100:5001', remote: '5.6.7.8:80', rx_bytes: 128, tx_bytes: 32 },
            ],
            rx_total: 1152,
            tx_total: 288,
        }));
        expect(container.querySelector('.net-closed-title')?.textContent).toContain(t('sandbox.net.closed', { count: 2 }));
        const rows = Array.from(container.querySelectorAll('.net-closed-flows tbody tr'));
        expect(rows).toHaveLength(2);
        expect(rows[0].textContent).toContain('1.2.3.4:443');
    });

    it('reads a closed flow in the columns a live flow is read in, so the two lists stay comparable', () => {
        const { container } = renderPanel(netStats({
            flows: [{ state: 'established', local: '10.0.2.100:5000', remote: '1.2.3.4:443', host: 'live.example', rx_bytes: 1024, tx_bytes: 256 }],
            closed: [{ state: 'time-wait', local: '10.0.2.100:5001', remote: '5.6.7.8:80', rx_bytes: 128, tx_bytes: 32 }],
            rx_total: 1184,
            tx_total: 288,
        }));
        const live = '.net-flows:not(.net-closed-flows)';
        const closed = '.net-flows.net-closed-flows';
        const texts = (selector: string) => Array.from(container.querySelectorAll(selector)).map(el => el.textContent?.trim());
        expect(texts(`${closed} thead th`)).toEqual(texts(`${live} thead th`));
        expect(texts(`${closed} tbody tr:first-child td`)).toEqual(['5.6.7.8:80', 'time-wait', '↓ 128 B', '↑ 32 B']);
    });

    it('names what the allow-list refused, with the repeats folded', () => {
        const { container } = renderPanel(netStats({
            flows: [],
            blocked: [
                { dest: '1.1.1.1:443', ts: 2, count: 3 },
                { dest: '2.2.2.2:80', ts: 1, count: 1 },
            ],
        }));
        expect(container.querySelector('.net-blocked-title')?.textContent).toContain(t('sandbox.net.blocked', { count: 2 }));
        const rows = Array.from(container.querySelectorAll('.net-blocked-row'));
        expect(rows).toHaveLength(2);
        expect(rows[0].textContent).toContain('1.1.1.1:443');
        expect(rows[0].textContent).toContain('×3');
        expect(rows[1].textContent).not.toContain('×');
    });

    it('draws no network section before the first frame', () => {
        const { container } = renderPanel(null);
        expect(container.querySelector('.network-section')).toBeNull();
    });

    it('paints the totals the stop sink banked on the task row when no relay is alive to push', () => {
        // The server restarted: no live frame exists, and the panel still answers what the run moved.
        const savedTask = { ...task, sandbox_net_rx_total: 4096, sandbox_net_tx_total: 1024 } as unknown as Task;
        const { container } = render(SandboxPanel, { props: { task: savedTask, stats: null, netStats: null, onClose: () => {} } });
        const section = container.querySelector('.network-section');
        expect(section).not.toBeNull();
        expect(section?.textContent).toContain('↓ 4.0 KB');
        expect(section?.textContent).toContain('↑ 1.0 KB');
    });

    it('paints every peer the relay reported, and folds a peer\'s repeated rows into one counted row', () => {
        const flows = (n: number, port: number) => Array.from({ length: n }, (_, i) => ({
            state: 'established', local: `10.0.2.100:${port + i}`, remote: `203.0.113.${i % 250}:443`, rx_bytes: 10, tx_bytes: 5,
        }));
        const { container } = renderPanel(netStats({
            flows: [...flows(35, 40000), flows(3, 41000)[0]],
            closed: flows(40, 50000),
            blocked: [{ dest: '198.51.100.9:443', ts: 1, count: 1 }],
            rx_total: 750, tx_total: 375,
        }));
        // 36 live rows, 35 peers: one peer was reached over two sockets and paints once.
        const liveRows = Array.from(container.querySelectorAll('.net-flows:not(.net-closed-flows) tbody tr'));
        const closedRows = container.querySelectorAll('.net-flows.net-closed-flows tbody tr');
        expect(liveRows).toHaveLength(35);
        expect(closedRows).toHaveLength(40);
        const folded = liveRows.find(r => r.textContent?.includes('×2'));
        expect(folded?.textContent).toContain('203.0.113.0:443');
        expect(folded?.textContent).toContain('↓ 20 B');
        expect(folded?.querySelector('.net-fold-count')?.getAttribute('title')).toContain('2 connections');
    });

    it('keeps live rows, closed rows and refusals in one activity region', () => {
        const { container } = renderPanel(netStats({
            flows: [{ state: 'open', local: '10.0.2.100:5000', remote: '1.2.3.4:443', rx_bytes: 1024, tx_bytes: 256 }],
            closed: [{ state: 'closed', local: '10.0.2.100:5001', remote: '5.6.7.8:80', rx_bytes: 128, tx_bytes: 32 }],
            blocked: [{ dest: '198.51.100.9:443', ts: 1, count: 2 }],
            rx_total: 1152,
            tx_total: 288,
        }));
        const activity = container.querySelector('.net-activity');
        expect(activity).not.toBeNull();
        expect(activity?.querySelector('.net-flows:not(.net-closed-flows)')).not.toBeNull();
        expect(activity?.querySelector('.net-flows.net-closed-flows')).not.toBeNull();
        expect(activity?.querySelectorAll('.net-blocked-row')).toHaveLength(1);
        // The totals row is the section's own heading and stays above the scroll region.
        expect(container.querySelector('.network-section > .memory-row')).not.toBeNull();
    });

    it('names a resolved peer with the name the container resolved, keeping the address visible', () => {
        const { container } = renderPanel(netStats({
            flows: [
                { state: 'established', local: '10.0.2.100:5000', remote: '104.20.23.154:80', host: 'example.com', rx_bytes: 2048, tx_bytes: 512 },
                { state: 'established', local: '10.0.2.100:5001', remote: '203.0.113.9:443', rx_bytes: 0, tx_bytes: 0 },
            ],
            blocked: [{ dest: '198.51.100.9:443', host: 'blocked.example', ts: 1, count: 1 }],
        }));
        const peers = Array.from(container.querySelectorAll('.net-peer'));
        expect(peers[0]?.textContent).toContain('example.com');
        expect(peers[0]?.textContent).toContain('104.20.23.154:80'); // the address stays — the name is display, never identity
        expect(peers[1]?.textContent?.trim()).toBe('203.0.113.9:443'); // no name seen: the bare address, nothing guessed
        const blocked = container.querySelector('.net-blocked-row');
        expect(blocked?.textContent).toContain('blocked.example');
        expect(blocked?.textContent).toContain('198.51.100.9:443');
    });
});

describe('SandboxNetworkStore'
, () => {
    it('keeps the last frame per task until removal, which is what task deletion calls', () => {
        const store = new SandboxNetworkStore();
        expect(store.get('t1')).toBeNull();
        store.set('t1', netStats({ rx_total: 5 }));
        expect(store.get('t1')?.rx_total).toBe(5);
        store.remove('t1');
        expect(store.get('t1')).toBeNull();
        store.remove('t1'); // removing what is already gone changes nothing
    });
});
