import { test, expect } from '@playwright/test';
import * as net from 'node:net';
import * as dgram from 'node:dgram';
import * as os from 'node:os';
import { execFileSync } from 'node:child_process';
import {
  apiGetJson, clearTasksAfterEach, createTaskViaApi, csrfFetch, isolatedProject, navigateToTask,
  ownProjectId, requireSandbox, sendTurn, waitForTurnAnswered, waitForWorktree,
  writeFileInWorktree,
} from './helpers';

// This file starts turns, so it owns its project: see helpers.ts.
isolatedProject();
clearTasksAfterEach();
requireSandbox();

// The relay lane's end-to-end claim (docs/sandbox-runtime.md → A container's network record): a
// sandboxed container's traffic is carried, metered, and refused by MIKE's relay. A bash probe in
// the container dials a host echo peer over TCP and UDP for exact byte counts, and one TEST-NET
// destination the enforced list must stop. The relay dials the peer from the host, so the peer
// binds the host's routable address.
//
// Labels are asserted nowhere here: the spec dials addresses on purpose, and labelling is
// `pkg/netrelay`'s unit territory.

const TEST_NET_DEST = '203.0.113.9';
const TEST_NET_PORT = 81;
// The peer address the guest dials. The relay lane's guest copies the host's primary address into its
// sandbox, so the host's own subnet routes inside the guest and never reaches the relay — a host-local
// peer therefore needs an off-subnet address that the host's netfilter redirects to the listener.
// The DNAT rules exist only for this test's duration and name themselves with the marker.
const PEER_IP = '203.0.113.5';
const DNAT_MARKER = 'mike-e2e-netrelay';

function sudoIptables(args: string[]): void {
  execFileSync('sudo', ['-n', 'iptables', '-t', 'nat', ...args], { stdio: 'pipe' });
}

/** Adds the two OUTPUT DNATs (TCP and UDP) that land guest dials on the host listeners. */
function installDnat(peerTcpPort: number, peerUdpPort: number, hostIP: string): void {
  for (const spec of dnatSpecs(peerTcpPort, peerUdpPort, hostIP)) {
    try {
      sudoIptables(['-D', 'OUTPUT', ...spec]); // idempotent against an earlier crashed run
    } catch {
      // absent, which is the usual case
    }
    sudoIptables(['-A', 'OUTPUT', ...spec]);
  }
}

function removeDnat(peerTcpPort: number, peerUdpPort: number, hostIP: string): void {
  for (const spec of dnatSpecs(peerTcpPort, peerUdpPort, hostIP)) {
    try {
      sudoIptables(['-D', 'OUTPUT', ...spec]);
    } catch {
      // already gone
    }
  }
}

function dnatSpecs(peerTcpPort: number, peerUdpPort: number, hostIP: string): string[][] {
  return (['tcp', 'udp'] as const).map((proto) => {
    const port = proto === 'tcp' ? peerTcpPort : peerUdpPort;
    return ['-d', PEER_IP, '-p', proto, '--dport', String(port), '-m', 'comment', '--comment', DNAT_MARKER,
      '-j', 'DNAT', '--to-destination', `${hostIP}:${port}`];
  });
}

function hostRoutableIPv4(): string {
  for (const addrs of Object.values(os.networkInterfaces())) {
    for (const a of addrs ?? []) {
      if (a.family === 'IPv4' && !a.internal) return a.address;
    }
  }
  return '';
}

/**
 * Echo peers on the routable host address: TCP echoes every byte back until the client is done,
 * UDP answers each datagram from the address the guest dialed. Returns the bound ports.
 */
function startPeers(hostIP: string): Promise<{ tcpPort: number; udpPort: number; close: () => void }> {
  return new Promise((resolve, reject) => {
    const tcp = net.createServer((sock) => {
      sock.on('data', (chunk) => sock.write(chunk));
    });
    const udp = dgram.createSocket('udp4');
    udp.on('message', (msg, rinfo) => udp.send(msg, rinfo.port, rinfo.address));
    tcp.once('error', reject);
    tcp.listen(0, hostIP, () => {
      udp.bind(0, hostIP, () => {
        resolve({
          tcpPort: (tcp.address() as net.AddressInfo).port,
          udpPort: (udp.address() as net.AddressInfo).port,
          close: () => { tcp.close(); udp.close(); },
        });
      });
    });
  });
}

/** The probe the agent's bash runs inside the container: TCP and UDP echoes plus the refused dial. */
function probeScript(tcpPort: number, udpPort: number): string {
  return [
    '#!/bin/bash',
    'set -u',
    'exec 3<>/dev/tcp/' + PEER_IP + '/' + tcpPort + ' || { echo PROBE-TCP-FAIL; exit 1; }',
    'head -c 1024 /dev/zero >&3',
    'got=$(timeout 10 head -c 1024 <&3 | wc -c)',
    'exec 3<&-',
    'exec 4<>/dev/udp/' + PEER_IP + '/' + udpPort + ' || { echo PROBE-UDP-FAIL; exit 1; }',
    'head -c 4096 /dev/zero >&4',
    'ugot=$(timeout 10 head -c 4096 <&4 | wc -c)',
    'exec 4<&-',
    '(exec 5<>/dev/tcp/' + TEST_NET_DEST + '/' + TEST_NET_PORT + ') 2>/dev/null && echo PROBE-BLOCK-UNEXPECTED',
    'echo "SANDBOX-NET-PROBE-DONE tcp=$got udp=$ugot"',
  ].join('\n');
}

let peers: { tcpPort: number; udpPort: number; close: () => void } | null = null;
let hostIP = '';
let dnatInstalled = false;

test.beforeAll(async () => {
  hostIP = hostRoutableIPv4();
  if (!hostIP) return;
  try {
    sudoIptables(['-L', 'OUTPUT', '-n']);
  } catch {
    return; // no passwordless sudo netfilter: the test skips with the named prerequisite below
  }
  peers = await startPeers(hostIP);
  installDnat(peers.tcpPort, peers.udpPort, hostIP);
  dnatInstalled = true;
});

test.afterAll(async () => {
  if (dnatInstalled && peers) removeDnat(peers.tcpPort, peers.udpPort, hostIP);
  dnatInstalled = false;
  peers?.close();
  peers = null;
});

test('the relay carries and meters a container session, and the enforced list refuses what it must', async ({ page }) => {
  test.skip(!hostIP || !dnatInstalled, 'the relay peer needs a routable host address and passwordless sudo for its netfilter redirect — neither is available here');
  if (!peers) {
    throw new Error('the echo peers did not start although the host has a routable address');
  }

  const projectId = ownProjectId();
  const configured = await csrfFetch(page, `/api/projects/${projectId}`, {
    method: 'PUT',
    body: {
      sandbox_enabled: true,
      sandbox_network_allowlist: [PEER_IP],
      sandbox_network_enforce: true,
    },
  });
  expect(configured.ok, `enforced allow-list refused on the project this file owns (${configured.status} ${JSON.stringify(configured.data)})`).toBe(true);

  // A plain first turn brings the container up and answers the prompt; the probe itself runs only
  // once its script is certainly in the worktree, which is why the turn is split.
  const taskId = await createTaskViaApi(page, projectId, 'network relay baseline llm-fixture:text');
  // The start is what brings the container up: the creation itself parks the task until then.
  const started = await csrfFetch(page, `/api/projects/${projectId}/tasks/${taskId}/start`, { method: 'POST' });
  expect(started.ok, `start task: ${JSON.stringify(started.data)}`).toBe(true);
  await waitForWorktree(projectId, taskId);
  await waitForTurnAnswered(page, projectId, taskId);
  writeFileInWorktree(projectId, taskId, 'net_probe.sh', probeScript(peers.tcpPort, peers.udpPort), { stage: false });

  // Pre-flight: the relay's host dials are ordinary host sockets, so a listener this process
  // cannot reach, the relay cannot reach either.
  await new Promise<void>((resolve, reject) => {
    const probe = net.connect(peers.tcpPort, hostIP, () => { probe.destroy(); resolve(); });
    probe.once('error', (e) => reject(new Error(`the spec's own TCP echo peer at ${hostIP}:${peers.tcpPort} refuses even the spec: ${e.message}`)));
  });

  await sendTurn(page, projectId, taskId, `sandbox-net-relay-probe ${Date.now()} llm-fixture:tool_call_sandbox_net`, 120_000);

  const dump = await page.evaluate(async (p) => {
    const res = await fetch(p);
    return { status: res.status, body: await res.text() };
  }, `/api/projects/${projectId}/tasks/${taskId}/messages?limit=25`);
  const rows = dump.status === 200 ? JSON.parse(dump.body) : [];
  const probed = (rows ?? []).find(
    (r) => r.role === 'tool_call' && (r.tool_result || '').includes('SANDBOX-NET-PROBE-DONE'),
  );
  expect(probed, 'the container probe never reported').toBeDefined();
  const out = probed!.tool_result || '';
  expect(out, 'the TCP echo did not cross the relay intact').toContain('tcp=1024');
  expect(out, 'the UDP echo did not cross the relay intact').toContain('udp=4096');
  expect(out, 'a destination off the enforced list was reachable').not.toContain('PROBE-BLOCK-UNEXPECTED');

  // The panel: the relay's ledger, not the container's say. Frames arrive over the task's socket,
  // so open the task view before the button.
  await navigateToTask(page, taskId, projectId);
  await page.locator('.sandbox-btn').click();
  const panel = page.locator('[role="dialog"]').filter({ has: page.locator('.network-section') });
  await expect(panel).toBeVisible();

  // L3 frames are metered whole: 1024 payload + 20 IP + 20 TCP, and 4096 + 20 IP + 8 UDP.
  await expect(panel.locator('.net-closed-title').first()).toBeVisible();
  const closed = panel.locator('.net-closed-flows tbody tr');
  // The UDP flow closes on the relay's 60s idle sweep, not on the guest's word — the wait covers it.
  await expect(closed).toHaveCount(2, { timeout: 90_000 });
  const rowTexts = await closed.allTextContents();
  const tcpRow = rowTexts.find((t) => t.includes(`${PEER_IP}:${peers.tcpPort}`)) ?? '';
  const udpRow = rowTexts.find((t) => t.includes(`${PEER_IP}:${peers.udpPort}`)) ?? '';
  expect(tcpRow, 'the TCP session row').not.toBe('');
  expect(udpRow, 'the UDP flow row').not.toBe('');
  // One datagram each way: 4096 payload + 8 UDP + 20 IP, exact in both directions.
  expect(udpRow).toContain('↓ 4.0 KB');
  expect(udpRow).toContain('↑ 4.0 KB');
  // TCP carries 1024 payload bytes each way on top of the relay's segments; how many segments
  // gVisor and the host stack chose is not the contract, so the total is bounded, not fixed.
  expect(tcpRow).toMatch(/↓ 1\.[01] KB/);
  expect(tcpRow).toMatch(/↑ 1\.[01] KB/);
  const totals = panel.locator('.network-section .memory-value').last();
  const totalsText = (await totals.textContent()) ?? '';
  // Run totals are the ledger summed: the UDP 4.0 KB plus the TCP session, both directions.
  expect(totalsText).toMatch(/↓ 5\.[0-3] KB/);
  expect(totalsText).toMatch(/↑ 5\.[0-3] KB/);

  // The refused destination is a row of the blocked table and of no flow table: it never reached the host.
  const blocked = panel.locator('.net-blocked-flows tbody tr');
  await expect(blocked).toHaveCount(1);
  expect(await blocked.textContent()).toContain(`${TEST_NET_DEST}:${TEST_NET_PORT}`);
  await expect(panel.locator('.net-live-flows tbody tr, .net-closed-flows tbody tr', { hasText: `${TEST_NET_DEST}:${TEST_NET_PORT}` })).toHaveCount(0);

  // Leave the project as the file found it: unsandboxed.
  const left = await csrfFetch(page, `/api/projects/${projectId}`, {
    method: 'PUT',
    body: { sandbox_enabled: false, sandbox_network_allowlist: [], sandbox_network_enforce: false },
  });
  expect(left.ok, `could not return the project to unsandboxed (${JSON.stringify(left.data)})`).toBe(true);
});
