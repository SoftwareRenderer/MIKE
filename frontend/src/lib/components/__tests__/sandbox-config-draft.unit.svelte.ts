import { describe, it, expect, vi, beforeEach } from 'vitest';

// The owner reaches the API for the active-port read and the image build only.
const { getProject, getBoard, updateProject, buildSandboxImageStream } = vi.hoisted(() => ({
    getProject: vi.fn(),
    getBoard: vi.fn(),
    updateProject: vi.fn(),
    buildSandboxImageStream: vi.fn(),
}));
vi.mock('$lib/api', async (importOriginal) => {
    const actual = await importOriginal<typeof import('$lib/api')>();
    return { ...actual, getProject, getBoard, updateProject, buildSandboxImageStream };
});

import { SandboxDraftOwner } from '$lib/components/SandboxConfigModal/draft.svelte';
import { DOCKER_DEFAULT_CAPABILITIES } from '$lib/components/SandboxConfigModal/capabilities';
import { projectChanges } from '$lib/components/SandboxConfigModal/drafts';
import type { Project } from '$lib/types';
import { t } from '$lib/i18n';

/**
 * The draft the Sandbox Configuration edits. Every section writes this one holder, so the rules that
 * decide what a Save will carry live here rather than in any section: the auto-answer isolation gets
 * when sandboxing is switched on, and the refusal of a row that cannot be added. What a refused or an
 * accepted row then looks like on the wire is `sandbox-config-payload.unit.svelte.ts`.
 */

function storedRow(overrides: Partial<Project> = {}): Project {
    return {
        id: 'p1',
        name: 'Test Project',
        path: '/tmp/p1',
        sandbox_enabled: true,
        sandbox_network_isolation: false,
        sandbox_memory_limit: 1024,
        ...overrides,
    } as Project;
}

function draftOf(row: Project): SandboxDraftOwner {
    const draft = new SandboxDraftOwner();
    draft.reseed(row);
    return draft;
}

function keydown(key: string, init: KeyboardEventInit = {}): KeyboardEvent {
    return new window.KeyboardEvent('keydown', { key, cancelable: true, ...init });
}

describe('the sandbox draft', () => {
    beforeEach(() => {
        getProject.mockReset().mockResolvedValue({ id: 'p1', active_terminal_ports: [] });
        getBoard.mockReset().mockResolvedValue({ tasks: [] });
        updateProject.mockReset().mockResolvedValue({});
        buildSandboxImageStream.mockReset().mockResolvedValue({});
    });

    it('starts as the stored row and offers nothing to write', () => {
        const row = storedRow({
            sandbox_envs: [{ key: 'A', value: '1' }],
            sandbox_mounts: [{ host_path: '/host', container_path: '/mnt', mode: 'ro' }],
            sandbox_capabilities: ['CAP_NET_RAW'],
            forward_ports: [{ container_port: 8080 }],
        });
        const draft = draftOf(row);

        expect(draft.memoryLimitMB).toBe(1024);
        expect(draft.envsExpanded).toBe(true);
        expect(draft.hasActivePorts).toBe(false);
        expect(projectChanges(row, draft.snapshot()).changes).toEqual({});
    });

    it('shows a blank memory field for a project with no limit', () => {
        const draft = draftOf(storedRow({ sandbox_memory_limit: 0 }));
        expect(draft.memoryLimitMB).toBeNull();
    });

    describe('the isolation switch', () => {
        it('answers isolation itself when sandboxing is switched on', () => {
            const row = storedRow({ sandbox_enabled: false, sandbox_network_isolation: false });
            const draft = draftOf(row);

            draft.sandboxEnabled = true;
            draft.onSandboxEnabledChanged();

            expect(draft.networkIsolation).toBe(true);
            // The auto-answer is not the person's own, so a Save does not write it.
            expect(projectChanges(row, draft.snapshot()).changes).toEqual({ sandbox_enabled: true });
        });

        it('leaves isolation alone once the person has moved that switch', () => {
            const row = storedRow({ sandbox_enabled: false, sandbox_network_isolation: false });
            const draft = draftOf(row);

            draft.markNetworkTouched();
            draft.networkIsolation = true;
            draft.onSandboxEnabledChanged();
            expect(projectChanges(row, draft.snapshot()).changes).toEqual({ sandbox_network_isolation: true });

            draft.networkIsolation = false;
            draft.onSandboxEnabledChanged();
            expect(draft.networkIsolation).toBe(false);
        });

        it('keeps the row\'s answer when the person declines to disable sandboxing', () => {
            const row = storedRow({ sandbox_enabled: true });
            const draft = draftOf(row);

            draft.sandboxEnabled = false;
            draft.onSandboxEnabledChanged();
            expect(projectChanges(row, draft.snapshot()).changes).toEqual({ sandbox_enabled: false });

            draft.restoreSandboxEnabled(row);
            expect(draft.sandboxEnabled).toBe(true);
            expect(projectChanges(row, draft.snapshot()).changes).toEqual({});
        });
    });

    describe('environment variables', () => {

        it('replaces the declaration being edited and nothing else', () => {
            const draft = draftOf(storedRow({ sandbox_envs: [{ key: 'A', value: '1' }, { key: 'B', value: '2' }] }));

            draft.editEnv(0);
            draft.newEnvKey = 'A2';
            draft.newEnvValue = '9';
            draft.addEnv();

            expect(draft.envs).toEqual([{ key: 'A2', value: '9' }, { key: 'B', value: '2' }]);
            expect(draft.editingEnvIndex).toBeNull();
        });
    });

    describe('bind mounts', () => {
        it('refuses a path that is missing, and never writes one', () => {
            const row = storedRow({ sandbox_mounts: [] });
            const draft = draftOf(row);

            draft.addMount();
            expect(draft.mountError).toBe(t('sandbox.mountHostPathError'));
            draft.newMountHostPath = '/host';
            draft.addMount();
            expect(draft.mountError).toBe(t('sandbox.mountContainerPathError'));
            expect(draft.mounts).toEqual([]);
        });

        it('trims what was typed and keeps the chosen mode', () => {
            const draft = draftOf(storedRow({ sandbox_mounts: [] }));
            draft.newMountHostPath = ' /host ';
            draft.newMountContainerPath = ' /mnt ';
            draft.newMountMode = 'ro';
            draft.addMount();

            expect(draft.mounts).toEqual([{ host_path: '/host', container_path: '/mnt', mode: 'ro' }]);
            // The next row starts empty and read-write again.
            expect(draft.newMountMode).toBe('rw');
            expect(draft.hasPendingMount).toBe(false);
        });
    });

    describe('forwarded ports', () => {
        it('refuses a port out of range or an interface that is not an address', () => {
            const draft = draftOf(storedRow({ forward_ports: [] }));

            draft.newContainerPort = '70000';
            draft.addPortForward();
            expect(draft.portError).toBe(t('sandbox.portRangeError'));

            draft.newContainerPort = '80';
            draft.newHostIP = 'saturn.lan';
            draft.addPortForward();
            expect(draft.portError).toContain('IP address');
            expect(draft.forwardPorts).toEqual([]);
        });

        it('opens an existing row on the interface it is published on', () => {
            const draft = draftOf(storedRow({ forward_ports: [{ container_port: 80 }] }));
            draft.editPort(0);

            expect(draft.newHostIP).toBe('0.0.0.0');
            draft.newHostIP = '192.168.1.100';
            draft.addPortForward();
            expect(draft.forwardPorts).toEqual([{ container_port: 80, host_ip: '192.168.1.100' }]);
        });

        it('merges the project terminal with what running tasks publish', async () => {
            getProject.mockResolvedValue({ id: 'p1', active_terminal_ports: [{ container_port: 9000, host_port: 31000 }] });
            getBoard.mockResolvedValue({
                tasks: [
                    { id: 't1', execution_state: 'running', assigned_ports: [{ container_port: 3000, host_port: 32000 }], status: 'in_progress' },
                    { id: 't2', execution_state: 'paused', assigned_ports: [{ container_port: 4000, host_port: 33000 }], status: 'in_progress' },
                ],
            });
            const draft = draftOf(storedRow());

            const tasks = await draft.loadActivePorts('p1');

            expect([...draft.activeHostPorts.entries()]).toEqual([[9000, 31000], [3000, 32000]]);
            expect(draft.hasActivePorts).toBe(true);
            expect(tasks?.filter(t => t.status === 'in_progress')).toHaveLength(2);
        });

        it('says nothing about what is running when the board cannot be read', async () => {
            getBoard.mockRejectedValue(new Error('offline'));
            const draft = draftOf(storedRow());

            expect(await draft.loadActivePorts('p1')).toBeNull();
        });
    });

    describe('network allow-list', () => {
        it('writes the enforce switch only when the person moves it, never from the list alone', () => {
            const row = storedRow({ sandbox_network_allowlist: ['example.org'] });
            const draft = draftOf(row);

            // A staged list without the switch is not a change, and neither is the stored switch.
            expect(projectChanges(row, draft.snapshot()).changes).toEqual({});
            draft.networkEnforce = true;
            expect(projectChanges(row, draft.snapshot()).changes).toEqual({ sandbox_network_enforce: true });
            draft.networkEnforce = false;
            expect(projectChanges(row, draft.snapshot()).changes).toEqual({});
        });

        it('refuses the shapes the editor knows are wrong, and accepts a bare IPv6', () => {
            const draft = draftOf(storedRow({ sandbox_network_allowlist: [] }));

            draft.newNetworkRule = '   ';
            draft.addNetworkRule();
            expect(draft.networkRuleError).toBe(t('sandbox.netRuleEmpty'));

            draft.newNetworkRule = '*';
            draft.addNetworkRule();
            expect(draft.networkRuleError).toBe(t('sandbox.netRuleStar'));

            draft.newNetworkRule = 'a b.com';
            draft.addNetworkRule();
            expect(draft.networkRuleError).toBe(t('sandbox.netRuleSpaces'));

            draft.newNetworkRule = 'example.org:http';
            draft.addNetworkRule();
            expect(draft.networkRuleError).toBe(t('sandbox.netRulePort'));

            draft.newNetworkRule = '2001:db8::1';
            draft.addNetworkRule();
            expect(draft.networkRuleError).toBe('');
            expect(draft.networkAllowlist).toEqual(['2001:db8::1']);
        });

        it('folds the typed case and refuses a second entry naming the same address', () => {
            const draft = draftOf(storedRow({ sandbox_network_allowlist: ['Example.ORG'] }));

            draft.newNetworkRule = ' example.org ';
            draft.addNetworkRule();
            expect(draft.networkRuleError).toBe(t('sandbox.netRuleDuplicate'));
            expect(draft.networkAllowlist).toEqual(['Example.ORG']);
        });

        it('edits a row in place rather than appending a second one', () => {
            const draft = draftOf(storedRow({ sandbox_network_allowlist: ['old.example.org'] }));

            draft.editNetworkRule(0);
            expect(draft.newNetworkRule).toBe('old.example.org');
            draft.newNetworkRule = 'api.example.org:443';
            draft.addNetworkRule();

            expect(draft.networkAllowlist).toEqual(['api.example.org:443']);
            expect(draft.editingRuleIndex).toBeNull();
        });

        it('writes the list into the PUT only when it changed, and writes the cleared list when emptied', () => {
            const row = storedRow({ sandbox_network_allowlist: ['example.org'] });
            const draft = draftOf(row);

            expect(projectChanges(row, draft.snapshot()).changes.sandbox_network_allowlist).toBeUndefined();

            draft.removeNetworkRule(0);
            expect(projectChanges(row, draft.snapshot()).changes.sandbox_network_allowlist).toEqual([]);

            draft.newNetworkRule = '10.0.0.0/8';
            draft.addNetworkRule();
            expect(projectChanges(row, draft.snapshot()).changes.sandbox_network_allowlist).toEqual(['10.0.0.0/8']);
        });

        it('counts an unadded rule as a row a save would drop', () => {
            const draft = draftOf(storedRow({ sandbox_network_allowlist: [] }));
            expect(draft.hasPendingRow).toBe(false);
            draft.newNetworkRule = 'example.org';
            expect(draft.hasPendingRow).toBe(true);
        });
    });

    describe('capabilities', () => {
        it('adds a name whatever case it was typed in, once', () => {
            const draft = draftOf(storedRow({ sandbox_capabilities: [] }));
            draft.addCapability(' cap_net_raw ');
            draft.addCapability('CAP_NET_RAW');

            expect(draft.capabilities).toEqual(['CAP_NET_RAW']);
        });

        it('walks the suggestions into the field and adds what is selected', () => {
            const draft = draftOf(storedRow({ sandbox_capabilities: [] }));
            draft.capInputValue = 'CAP_NET';
            const offered = draft.capSuggestions;
            expect(offered.length).toBeGreaterThan(1);

            draft.handleCapInputKeydown(keydown('Tab'));
            expect(draft.capInputValue).toBe(offered[0]);
            draft.handleCapInputKeydown(keydown('Enter'));

            expect(draft.capabilities).toEqual([offered[0]]);
            expect(draft.capInputValue).toBe('');
        });

        it('starts the walk at the end on a shifted Tab, and adds a typed name on its own', () => {
            const draft = draftOf(storedRow({ sandbox_capabilities: [] }));
            draft.capInputValue = 'CAP_NET';
            const offered = draft.capSuggestions;

            draft.handleCapInputKeydown(keydown('Tab', { shiftKey: true }));
            expect(draft.capInputValue).toBe(offered[offered.length - 1]);

            // A name the list does not carry is still a name the person may type; the server rules
            // on it, the field only normalizes it.
            draft.capInputValue = 'cap_unassigned_9';
            draft.handleCapInputKeydown(keydown('Enter'));
            expect(draft.capabilities).toContain('CAP_UNASSIGNED_9');
        });

        it('closes the dropdown on Escape without changing what is granted', () => {
            const draft = draftOf(storedRow({ sandbox_capabilities: ['CAP_KILL'] }));
            draft.capDropdownOpen = true;

            draft.handleCapInputKeydown(keydown('Escape'));

            expect(draft.capDropdownOpen).toBe(false);
            expect(draft.capabilities).toEqual(['CAP_KILL']);
        });

        it('drops the last name on backspace only when the field is empty', () => {
            const draft = draftOf(storedRow({ sandbox_capabilities: ['CAP_CHOWN', 'CAP_KILL'] }));

            draft.capInputValue = 'x';
            draft.handleCapInputKeydown(keydown('Backspace'));
            expect(draft.capabilities).toHaveLength(2);

            draft.capInputValue = '';
            draft.handleCapInputKeydown(keydown('Backspace'));
            expect(draft.capabilities).toEqual(['CAP_CHOWN']);
        });

        it("adds the defaults beside what was granted by hand, each name once", () => {
            const draft = draftOf(storedRow({ sandbox_capabilities: ['CAP_SYS_ADMIN', 'CAP_KILL'] }));
            draft.addDefaultCapabilities();

            expect(draft.capabilities).toEqual([
                'CAP_SYS_ADMIN', 'CAP_KILL',
                ...DOCKER_DEFAULT_CAPABILITIES.filter(cap => cap !== 'CAP_KILL'),
            ]);
        });

        it('offers the defaults only while one of them is missing', () => {
            const draft = draftOf(storedRow({ sandbox_capabilities: [] }));
            expect(draft.missingDefaultCapabilities).toEqual([...DOCKER_DEFAULT_CAPABILITIES]);

            draft.addDefaultCapabilities();
            expect(draft.missingDefaultCapabilities).toEqual([]);

            // A second click is a no-op.
            draft.addDefaultCapabilities();
            expect(draft.capabilities).toEqual([...DOCKER_DEFAULT_CAPABILITIES]);
        });
    });

    describe('the image build', () => {
        it('starts a build of the stored Dockerfile without writing anything first', async () => {
            const row = storedRow({ sandbox_dockerfile_path: '/tmp/p1/Dockerfile' });
            const draft = draftOf(row);

            await draft.rebuild(row);

            expect(updateProject).not.toHaveBeenCalled();
            expect(buildSandboxImageStream).toHaveBeenCalledWith('p1', expect.any(Function));
        });

        it('saves a Dockerfile the row does not know about before building it', async () => {
            const row = storedRow({ sandbox_dockerfile_path: '/tmp/p1/Dockerfile.old' });
            const draft = draftOf(row);
            draft.selectDockerfile('/tmp/p1/Dockerfile');

            await draft.rebuild(row);

            expect(updateProject).toHaveBeenCalledWith('p1', { sandbox_dockerfile_path: '/tmp/p1/Dockerfile' });
            expect(buildSandboxImageStream).toHaveBeenCalledTimes(1);
            expect(draft.building).toBe(false);
        });

        it('keeps a build line out of the error line and an error out of the log', async () => {
            const row = storedRow({ sandbox_dockerfile_path: '/tmp/p1/Dockerfile' });
            const draft = draftOf(row);
            buildSandboxImageStream.mockImplementation(async (_id: string, onLine: (line: string) => void) => {
                onLine('STEP 1/2');
                onLine('error: boom');
            });

            await draft.rebuild(row);

            expect(draft.buildLog).toEqual(['STEP 1/2']);
            expect(draft.buildError).toBe('boom');
        });

        it('declines to build twice at once and to build with no Dockerfile', async () => {
            const draft = draftOf(storedRow({ sandbox_dockerfile_path: '' }));
            await draft.rebuild(storedRow());
            expect(buildSandboxImageStream).not.toHaveBeenCalled();

            const row = storedRow({ sandbox_dockerfile_path: '/tmp/p1/Dockerfile' });
            const picked = draftOf(row);
            picked.dockerfilePath = row.sandbox_dockerfile_path ?? '';
            picked.building = true;
            await picked.rebuild(row);
            expect(buildSandboxImageStream).not.toHaveBeenCalled();
        });
    });

    describe('what a snapshot holds', () => {
        it('keeps its own rows when the draft is edited afterwards', () => {
            const draft = draftOf(storedRow({
                forward_ports: [{ container_port: 8080, host_ip: '127.0.0.1' }],
                sandbox_mounts: [{ host_path: '/host', container_path: '/mnt', mode: 'ro' }],
                sandbox_envs: [{ key: 'A', value: '1' }],
                sandbox_network_allowlist: ['example.org'],
                sandbox_capabilities: ['CAP_NET_RAW'],
            }));
            // What a Save puts on the wire, read before the next edit of the same draft.
            const sent = draft.snapshot();

            draft.forwardPorts[0].container_port = 9999;
            draft.mounts[0].container_path = '/moved';
            draft.envs[0].value = '2';
            draft.networkAllowlist.push('other.com');
            draft.capabilities.push('CAP_SYS_ADMIN');

            expect(sent.forwardPorts).toEqual([{ container_port: 8080, host_ip: '127.0.0.1' }]);
            expect(sent.mounts).toEqual([{ host_path: '/host', container_path: '/mnt', mode: 'ro' }]);
            expect(sent.envs).toEqual([{ key: 'A', value: '1' }]);
            expect(sent.networkAllowlist).toEqual(['example.org']);
            expect(sent.capabilities).toEqual(['CAP_NET_RAW']);
        });
    });
});
