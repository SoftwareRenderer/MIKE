<script lang="ts">

    import type { Task, Project, SandboxMemoryStats, SandboxNetworkBlocked, SandboxNetworkStats } from '$lib/types';
    import { getProject } from '$lib/api';
    import Icon from '$lib/components/Icon.svelte';
    import shieldIcon from '$lib/assets/icons/shield.svg?raw';
    import { isNearMemoryLimit, isMemoryLimitReached, formatSandboxMemory, formatMemoryLimitMB, memoryAlertAction, memoryAlertSentences, projectMemoryLimitMB, taskSandboxMemoryFallback } from '$lib/utils/memory-stats';
    import { dnsBadgeTone, groupFlowsByPeer, sandboxNetworkTotals, taskSandboxNetFallback, type DNSBadgeTone, type FlowPeerGroup } from '$lib/utils/network-stats';
    import { formatBytes } from '$lib/utils/format';
    import { useMemoryAlert } from '$lib/composables/use-memory-alert.svelte';
    import { formatAssignedHost } from '$lib/utils/sandbox-ports';
import BaseModal from './BaseModal.svelte';
import SandboxSettingLists from './SandboxSettingLists.svelte';
import { t } from '$lib/i18n';
import { appStore } from '$lib/stores';
import { formatNetworkedExtensions, serverToolExtensions, serverToolMCPServers } from '$lib/utils/server-tool-network';

    let { task, stats, netStats, onClose }: {
        task: Task;
        stats: SandboxMemoryStats | null;
        netStats: SandboxNetworkStats | null;
        onClose: () => void;
    } = $props();

    function memoryPct(s: SandboxMemoryStats): number {
        if (!s.running || s.memory_limit_mb <= 0 || s.memory_current_mb <= 0) return 0;
        return Math.min(100, Math.round((s.memory_current_mb / s.memory_limit_mb) * 100));
    }

    // Position of the peak tick on the bar, clamped to the track.
    function peakPct(s: SandboxMemoryStats): number {
        if (s.memory_limit_mb <= 0 || s.memory_peak_mb <= 0) return 0;
        return Math.min(100, Math.round((s.memory_peak_mb / s.memory_limit_mb) * 100));
    }

    let project = $state.raw<Project | null>(null);
    const serverToolNotice = $derived(
        serverToolExtensions(appStore.config, project?.sandbox_enabled ?? false, project?.sandbox_network_isolation ?? false)
    );
    const mcpNotice = $derived(
        serverToolMCPServers(appStore.config, project, project?.sandbox_enabled ?? false, project?.sandbox_network_isolation ?? false)
    );
    let loading = $state(true);
    let error = $state('');

    // The limit the settings row states and the peak is drawn against are one number.
    const limitMB = $derived(projectMemoryLimitMB(project));
    // Live usage while the container runs; afterwards, the peak recorded on the task row.
    const shownStats = $derived(stats ?? (project && limitMB !== null ? taskSandboxMemoryFallback(task, limitMB) : null));
    // The same alert the dot and the board card show; the OOM line below it stays once acknowledged.
    const memory = useMemoryAlert(() => task, () => limitMB, () => stats);
    const alert = $derived(memory.alert);
    const alertAction = $derived(alert ? memoryAlertAction(alert.alert) : null);

    // Live ledger while the relay runs; after it (and after a restart) the totals the stop sink
    // banked on the task row — the network sibling of the memory fallback above.
    const shownNet = $derived(netStats ?? taskSandboxNetFallback(task));
    const liveGroups = $derived(shownNet ? groupFlowsByPeer(shownNet.flows ?? []) : []);
    const closedGroups = $derived(shownNet ? groupFlowsByPeer(shownNet.closed ?? []) : []);
    const hasNetRows = $derived(liveGroups.length > 0 || closedGroups.length > 0 || (shownNet?.blocked?.length ?? 0) > 0);

    // Label historical runs; the current live run needs no label.
    function rowRunID(stats: SandboxNetworkStats | null, runID: number | undefined): number | undefined {
        if (runID === undefined || (stats?.running && runID === stats.run_id)) return undefined;
        return runID;
    }

    // ICMP has no ports; persisted runs may still carry ip:0, so strip the port.
    function peerDest(dest: string, proto: number | undefined): string {
        return proto === 1 ? dest.replace(/:\d+$/, '') : dest;
    }

    $effect(() => {
        async function load() {
            try {
                project = await getProject(task.project_id);
            } catch (e) {
                error = String(e);
            } finally {
                loading = false;
            }
        }
        load();
    });
</script>

<!-- The three activity lists are the same table. The column set and the peer cell are written once here
     so a list cannot drift out of the others' shape. -->
{#snippet netHead()}
    <tr><th>{t('sandbox.net.peer')}</th><th>{t('sandbox.net.state')}</th><th></th><th></th></tr>
{/snippet}

{#snippet peerCell(host: string | undefined, dest: string, proto: number | undefined, tone: DNSBadgeTone, runId: number | undefined)}
    {#if host}<span class="net-peer-host">{host}</span> <span class="net-peer-addr">{peerDest(dest, proto)}</span>{:else}{peerDest(dest, proto)}{/if}{#if runId}<span class="net-run">{t('sandbox.net.run', { id: runId })}</span>{/if}{#if tone}<span class={["net-dns-pill", tone]}>{t('sandbox.net.dns')}</span>{/if}{#if proto === 1}<span class="net-icmp-pill">{t('sandbox.net.icmp')}</span>{/if}
{/snippet}

{#snippet flowTable(groups: FlowPeerGroup[], tone: 'live' | 'closed')}
    <table class={["net-flows", (tone === 'live') && 'net-live-flows', (tone === 'closed') && 'net-closed-flows']}>
        <thead>{@render netHead()}</thead>
        <tbody>
            {#each groups as group (`${group.state}:${group.proto ?? ''}:${group.remote}:${group.runId ?? ''}`)}
                <tr>
                    <td class="net-peer">{@render peerCell(group.host, group.remote, group.proto, dnsBadgeTone(group.remote, group.proto, shownNet?.dns_servers), rowRunID(shownNet, group.runId))}</td>
                    <td>{group.state}</td>
                    <td class="net-bytes">↓ {formatBytes(group.rxBytes)}</td>
                    <td class="net-bytes">↑ {formatBytes(group.txBytes)}</td>
                </tr>
            {/each}
        </tbody>
    </table>
{/snippet}

<!-- A refusal reached no state and moved no bytes: its trailing cells stay blank instead of showing a
     measurement the relay never took. -->
{#snippet blockedTable(blocked: SandboxNetworkBlocked[])}
    <table class="net-flows net-blocked-flows">
        <thead>{@render netHead()}</thead>
        <tbody>
            {#each blocked as row (`${row.proto ?? ''}:${row.dest}:${row.run_id ?? ''}`)}
                <tr>
                    <td class="net-peer">{@render peerCell(row.host, row.dest, row.proto, dnsBadgeTone(row.dest, row.proto, shownNet?.dns_servers), rowRunID(shownNet, row.run_id))}</td>
                    <td></td>
                    <td class="net-bytes"></td>
                    <td class="net-bytes"></td>
                </tr>
            {/each}
        </tbody>
    </table>
{/snippet}

<BaseModal title={t('sandbox.infoTitle')} width="480px" onClose={onClose}>
        {#snippet header()}
            <div class="panel-title">
                <Icon src={shieldIcon} width={16} height={16} />
                <span>{t('sandbox.sandboxedTask')}</span>
            </div>
        {/snippet}

        <div class="panel-body">
            <div class="status-notice">
{t('sandbox.isolationEnabled')}
            </div>

            {#if shownStats}
                <div class="memory-section">
                    <div class="memory-row">
                        <span class="memory-label">{t('sandbox.memoryUsage')}</span>
                        <span class="memory-value">{formatSandboxMemory(shownStats)}</span>
                    </div>
                    {#if shownStats.memory_limit_mb > 0}
                        <!-- Stays visible when not running: empty track + peak tick -->
                        <div class="memory-bar">
                            <div class={["memory-bar-fill", (isNearMemoryLimit(shownStats)) && 'warn']} style="width: {memoryPct(shownStats)}%"></div>
                            {#if shownStats.memory_peak_mb > 0}
                                <div class="memory-bar-peak" style="left: {peakPct(shownStats)}%" title={t('sandbox.peakMemory', { mb: shownStats.memory_peak_mb })}></div>
                            {/if}
                        </div>
                    {/if}
                    {#if shownStats.memory_peak_mb > 0}
                        <div class={["memory-peak", (isMemoryLimitReached(shownStats)) && 'reached']}>{t('sandbox.peakMemory', { mb: shownStats.memory_peak_mb })}</div>
                    {/if}
                    {#if alert}
                        <div class="memory-alert" role="alert">
                            <div class="memory-alert-title">{t('memory.alert.title')}</div>
                            {#each memoryAlertSentences(alert.alert) as line}
                                <div class="memory-alert-line">{line}</div>
                            {/each}
                            {#if alertAction}
                                <div class="memory-alert-line">{alertAction}</div>
                            {/if}
                            <button class="memory-alert-dismiss" onclick={() => { void memory.dismiss(); }}>{t('memory.alert.dismiss')}</button>
                        </div>
                    {:else if shownStats.oom_kills > 0}
                        <div class="oom-warning" role="alert">
                            <span class="oom-warning-count">{shownStats.oom_kills}</span> {t('sandbox.oomKilled', { count: shownStats.oom_kills })}
                        </div>
                    {/if}
                </div>
            {/if}

            {#if shownNet}
                <div class="network-section">
                    <div class="memory-row">
                        <span class="memory-label">{t('sandbox.networkUsage')}</span>
                        <span class="memory-value">{sandboxNetworkTotals(shownNet)}</span>
                    </div>
                    <div class="net-activity">
                        {#if liveGroups.length}
                            {@render flowTable(liveGroups, 'live')}
                        {:else if !hasNetRows}
                            <div class="net-none">{t('sandbox.networkNone')}</div>
                        {/if}
                        {#if closedGroups.length}
                            <div class="net-closed-title">{t('sandbox.net.closed', { count: shownNet.closed?.length ?? 0 })}</div>
                            {@render flowTable(closedGroups, 'closed')}
                        {/if}
                        {#if shownNet.blocked?.length}
                            <div class="net-closed-title net-blocked-title">{t('sandbox.net.blocked', { count: shownNet.blocked.length })}</div>
                            {@render blockedTable(shownNet.blocked)}
                        {/if}
                    </div>
                </div>
            {/if}

            {#if loading}
                <div class="loading">{t('sandbox.loadingSettings')}</div>
            {:else if error}
                <div class="error">{error}</div>
            {:else if project}
                <div class="sandbox-settings">
                    <div class="sandbox-row">
                        <span class="sandbox-label">{t('sandbox.networkIsolation')}</span>
                        <span class="sandbox-value">{project.sandbox_network_isolation ? t('sandbox.enabled') : t('sandbox.disabled')}</span>
                    </div>

                    {#if serverToolNotice.length > 0}
                        <div class="server-tool-notice">{t('sandbox.networkIsolationServerToolsShort', { extensions: formatNetworkedExtensions(serverToolNotice) })}</div>
                    {/if}

                    {#if mcpNotice.length > 0}
                        <div class="server-tool-notice">{t('sandbox.networkIsolationMCPServersShort', { servers: mcpNotice.join(', ') })}</div>
                    {/if}

                    <div class="sandbox-row">
                        <span class="sandbox-label">{t('sandbox.memoryLimit')}</span>
                        <span class="sandbox-value">{formatMemoryLimitMB(limitMB ?? undefined)}</span>
                    </div>

                    <div class="sandbox-row">
                        <span class="sandbox-label">{t('sandbox.image')}</span>
                        <span class="sandbox-value sandbox-value-mono">{project.sandbox_dockerfile_path || project.sandbox_image || t('sandbox.default')}</span>
                    </div>

                    {#if project.forward_ports && project.forward_ports.length > 0}
                    <div class="sandbox-row sandbox-row-flat">
                        <span class="sandbox-label">{t('sandbox.forwardedPorts')}</span>
                        <span class="sandbox-value">{project.forward_ports.map(p => p.container_port).join(', ')}</span>
                    </div>

                    <div class="sandbox-section sandbox-section-bounded">
                        <span class="sandbox-section-label">{t('sandbox.activePortMappings')}</span>
                        {#if task.assigned_ports && task.assigned_ports.length > 0}
                        <div class="sandbox-list">
                            {#each task.assigned_ports as port (port.container_port)}
                            <div class="sandbox-item sandbox-item-pair">
                                <span class="sandbox-item-key" title={t('sandbox.hostAddress')}>{formatAssignedHost(port.host_port, port.host_ip)}</span>
                                <span>:</span>
                                <span class="sandbox-item-text" title={t('sandbox.containerPort')}>{port.container_port}</span>
                            </div>
                            {/each}
                        </div>
                        {:else}
                        <div class="sandbox-note assigned-empty">{t('sandbox.portsIdle')}</div>
                        {/if}
                    </div>
                    {/if}

                    <SandboxSettingLists mounts={project.sandbox_mounts} envs={project.sandbox_envs} capabilities={project.sandbox_capabilities} />
                </div>
            {/if}
        </div>
</BaseModal>

<style>
    @import '$lib/styles/sandbox-settings.css';

    .panel-title {
        display: flex;
        align-items: center;
        gap: 8px;
        font-size: var(--text-base);
        font-weight: 600;
        color: var(--color-text-primary);
    }

    .panel-body {
        display: flex;
        flex-direction: column;
        gap: 12px;
    }

    .status-notice {
        padding: 10px 14px;
        background: rgb(from var(--color-status-blue) r g b / 0.08);
        border: 1px solid rgb(from var(--color-status-blue) r g b / 0.2);
        border-radius: var(--radius-md);
        color: var(--color-accent);
        font-size: var(--text-sm);
        line-height: 1.4;
    }

    .server-tool-notice {
        padding: 6px 10px;
        background: rgb(from var(--color-warning) r g b / 0.08);
        border: 1px solid rgb(from var(--color-warning) r g b / 0.3);
        border-radius: var(--radius-sm);
        color: var(--color-text-secondary);
        font-size: var(--text-xs);
        line-height: 1.4;
    }

    .memory-section,
    .network-section {
        display: flex;
        flex-direction: column;
        gap: 6px;
        padding: 10px 12px;
        background: var(--color-surface-2);
        border-radius: var(--radius-md);
    }

    .net-flows {
        width: 100%;
        border-collapse: collapse;
        font-size: var(--text-xs);
        color: var(--color-text-secondary);
        table-layout: fixed;
    }

    /* The column grid is fixed and sits on the header cells, which is the row fixed layout measures, so
       every list lays its columns out at the same x whatever its own text needs. */
    .net-flows th:nth-child(1) {
        width: 46%;
    }

    .net-flows th:nth-child(2),
    .net-flows th:nth-child(3),
    .net-flows th:nth-child(4) {
        width: 18%;
    }

    .net-flows th {
        text-align: left;
        font-weight: normal;
        color: var(--color-text-tertiary);
        padding: 2px 6px 2px 0;
    }

    .net-flows td {
        padding: 2px 6px 2px 0;
    }

    .net-peer {
        overflow-wrap: anywhere;
    }

    /* A name the container resolved itself is the label; the address stays visible beside it —
       the address, never the name, is what blocked rows and triage work against. */
    .net-peer-addr {
        opacity: 0.65;
        font-size: 0.9em;
    }

    .net-run {
        margin-left: 6px;
        color: var(--color-text-tertiary);
        font-size: 0.9em;
        white-space: nowrap;
    }

    .net-bytes {
        text-align: right;
        white-space: nowrap;
        font-variant-numeric: tabular-nums;
    }

    .net-none {
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
    }

    .net-closed-title {
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
        margin-top: 4px;
    }

    /* One scroll region for the whole activity block. contain stops a wheel at the end of this list
       from scrolling the modal body behind it. */
    .net-activity {
        display: flex;
        flex-direction: column;
        gap: 2px;
        max-height: 240px;
        overflow-y: auto;
        overscroll-behavior: contain;
    }

    /* A margin, not a space: Svelte keeps no space in front of a pill that follows a block boundary. */
    .net-dns-pill,
    .net-icmp-pill {
        margin-left: 6px;
        padding: 0 6px;
        border-radius: var(--radius-pill);
        font-size: 0.9em;
        white-space: nowrap;
    }

    .net-dns-pill.configured {
        background: rgb(from var(--color-status-green) r g b / 0.15);
        color: var(--color-status-green);
    }

    .net-dns-pill.other {
        background: rgb(from var(--color-status-orange) r g b / 0.15);
        color: var(--color-status-orange);
    }

    .net-icmp-pill {
        background: rgb(from var(--color-status-blue) r g b / 0.15);
        color: var(--color-status-blue);
    }

    .net-closed-flows {
        color: var(--color-text-tertiary);
    }

    .net-blocked-title {
        color: var(--color-warning);
    }

    .net-blocked-flows {
        color: var(--color-warning);
    }

    .memory-row {
        display: flex;
        justify-content: space-between;
        align-items: center;
        gap: 8px;
    }

    .memory-label {
        font-size: var(--text-sm);
        color: var(--color-text-secondary);
    }

    .memory-value {
        font-size: var(--text-sm);
        color: var(--color-text-primary);
        font-family: var(--font-mono, monospace);
    }

    .memory-bar {
        position: relative;
        height: 6px;
        border-radius: var(--radius-sm);
        background: var(--color-surface-3);
    }

    .memory-bar-fill {
        height: 100%;
        border-radius: var(--radius-sm);
        background: var(--color-accent);
        transition: width var(--dur-slow) ease;
    }

    .memory-bar-fill.warn {
        background: var(--color-status-red);
    }

    /* Red tick at the historical peak (drawn over the fill). */
    .memory-bar-peak {
        position: absolute;
        top: -3px;
        bottom: -3px;
        width: 2px;
        margin-left: -1px;
        border-radius: var(--radius-xs);
        background: var(--color-status-red);
        transition: left var(--dur-slow) ease;
    }

    .memory-peak {
        font-size: var(--text-xs);
        color: var(--color-text-tertiary);
    }

    .memory-peak.reached {
        color: var(--color-status-red);
    }

    .oom-warning {
        padding: 8px 10px;
        background: rgb(from var(--color-status-red) r g b / 0.1);
        border: 1px solid rgb(from var(--color-status-red) r g b / 0.3);
        border-radius: var(--radius-md);
        color: var(--color-status-red);
        font-size: var(--text-sm);
    }

    .oom-warning-count {
        font-weight: 700;
    }

    .memory-alert {
        display: flex;
        flex-direction: column;
        gap: 4px;
        padding: 10px 12px;
        background: rgb(from var(--color-status-red) r g b / 0.1);
        border: 1px solid rgb(from var(--color-status-red) r g b / 0.3);
        border-radius: var(--radius-md);
    }

    .memory-alert-title {
        color: var(--color-status-red);
        font-size: var(--text-sm);
        font-weight: 600;
    }

    .memory-alert-line {
        color: var(--color-text-secondary);
        font-size: var(--text-xs);
        line-height: 1.4;
    }

    .memory-alert-dismiss {
        align-self: flex-start;
        margin-top: 4px;
        padding: 4px 10px;
        font-size: var(--text-xs);
        color: var(--color-text-primary);
        background: var(--color-surface-3);
        border: 1px solid var(--color-border);
        border-radius: var(--radius-sm);
        cursor: pointer;
    }

    .memory-alert-dismiss:hover {
        border-color: var(--color-text-tertiary);
    }

    .loading {
        color: var(--color-text-secondary);
        font-size: var(--text-sm);
        font-style: italic;
    }

    .error {
        padding: 8px 12px;
        background: rgb(from var(--color-status-red) r g b / 0.1);
        border: 1px solid rgb(from var(--color-status-red) r g b / 0.3);
        border-radius: var(--radius-md);
        color: var(--color-status-red);
        font-size: var(--text-sm);
    }

    /* The list's inset; the muted italic line itself is .sandbox-note. */
    .assigned-empty {
        padding: 4px 8px;
    }

</style>
