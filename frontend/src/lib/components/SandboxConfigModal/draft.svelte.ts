import { getBoard, getProject, updateProject, buildSandboxImageStream, watchSandboxImageBuild, cancelSandboxImageBuild, type SandboxImageStatus } from '$lib/api';
import { t } from '$lib/i18n';
import type { AssignedPort, PortForward, Project, SandboxEnv, SandboxMount, Task } from '$lib/types';
import { bindForInput, normalizeBind, portRowError } from '$lib/utils/sandbox-ports';
import { networkRuleRowError } from '$lib/utils/network-stats';
import { capSuggestionsFor, capabilitiesToAdd, normalizeCapability } from './capabilities';
import { dockerfileSourceChanges, draftFromProject, type ImageSource, type SandboxDraft } from './drafts';

/**
 * The add row commits either onto the row it opened from or onto a new last row. A new array either
 * way: `$state` compares by identity.
 */
function putRow<T>(list: T[], index: number | null, entry: T): T[] {
    return index === null ? [...list, entry] : list.map((row, i) => (i === index ? entry : row));
}

/**
 * The one reactive holder of a project's unsaved sandbox configuration. The modal constructs it when
 * the screen opens, every section reads and edits it, and nothing else holds sandbox configuration
 * state — one Save turns it into one `PUT` (`drafts.ts` owns that comparison).
 *
 * It writes no rule the server does not also enforce: the field checks here are pre-validation of
 * what `types.ValidateSandboxAdditions` decides on `PUT` and `sandbox.Create` refuses again at
 * container creation, so a refusal here is a courtesy and never the only check.
 */
export class SandboxDraftOwner {
    // ── The edited values ────────────────────────────────────────────────────
    sandboxEnabled = $state(false);
    networkIsolation = $state(false);
    /** What the isolation switch is measured against — see `SandboxDraft.networkIsolationBaseline`. */
    networkIsolationBaseline = $state(false);
    memoryLimitMB = $state<number | null>(null);
    image = $state('');
    dockerfilePath = $state('');
    buildContext = $state('');
    imageSource = $state<ImageSource>('image');
    forwardPorts = $state<PortForward[]>([]);
    networkAllowlist = $state<string[]>([]);
    networkEnforce = $state(false);
    mounts = $state<SandboxMount[]>([]);
    envs = $state<SandboxEnv[]>([]);
    capabilities = $state<string[]>([]);

    // ── Which sections are open ──────────────────────────────────────────────
    portsExpanded = $state(false);
    allowlistExpanded = $state(false);
    mountsExpanded = $state(false);
    envsExpanded = $state(false);
    capsExpanded = $state(false);

    // ── The row each section is currently adding or editing ──────────────────
    editingPortIndex = $state<number | null>(null);
    newContainerPort = $state('');
    newHostIP = $state('');
    portError = $state('');
    editingRuleIndex = $state<number | null>(null);
    newNetworkRule = $state('');
    networkRuleError = $state('');
    editingMountIndex = $state<number | null>(null);
    newMountHostPath = $state('');
    newMountContainerPath = $state('');
    newMountMode = $state<'rw' | 'ro'>('rw');
    mountError = $state('');
    editingEnvIndex = $state<number | null>(null);
    newEnvKey = $state('');
    newEnvValue = $state('');
    envError = $state('');

    // ── The capability input ─────────────────────────────────────────────────
    capInputValue = $state('');
    capDropdownOpen = $state(false);
    capSelectedIndex = $state(-1);

    /** Something is typed in an add field but not added: saving would drop it. */
    saveWarning = $state('');

    // ── What the container is publishing right now ───────────────────────────
    /** container_port → host_port, across the project's terminal and every running task. */
    activeHostPorts: Map<number, number> = $state.raw(new Map());
    terminalPorts = $state<AssignedPort[]>([]);
    hasActivePorts = $derived(this.activeHostPorts.size > 0);

    // ── The image build this screen reads and can start ──────────────────────
    /** A build or pull of this project's image is running. It may have been started here, or by a task, a
     *  terminal, or this dialog a minute ago. */
    building = $state(false);
    buildError = $state('');
    buildLog = $state<string[]>([]);
    /** A Cancel click is waiting for its answer. */
    cancelling = $state(false);
    /** This screen stopped the build, so its stream ending is the expected answer and not a fault. */
    buildCancelled = $state(false);

    /** True while this screen reads the build it started. Watching that build as well would print every line
     *  twice. */
    private ownBuild = false;
    /** The watch this screen opened on a build it did not start. */
    private watch: AbortController | null = null;

    /** The toggle's previous answer, so only a real off→on flip auto-answers isolation. */
    private prevSandboxEnabled = false;
    /** The first seed reads the row rather than flipping anything: an opening is not a toggle. */
    private unreadRow = true;
    /** Whether the person has touched the isolation switch at all. */
    private userToggledNetwork = false;

    /** Start over from the stored row: on open, and whenever the row changes underneath the screen. */
    reseed(project: Project): void {
        const draft = draftFromProject(project);
        this.sandboxEnabled = draft.sandboxEnabled;
        this.networkIsolation = draft.networkIsolation;
        this.networkIsolationBaseline = draft.networkIsolationBaseline;
        this.memoryLimitMB = draft.memoryLimitMB;
        this.image = draft.image;
        this.dockerfilePath = draft.dockerfilePath;
        this.buildContext = draft.buildContext;
        this.imageSource = draft.imageSource;
        this.forwardPorts = draft.forwardPorts;
        this.networkAllowlist = draft.networkAllowlist;
        this.networkEnforce = draft.networkEnforce;
        this.mounts = draft.mounts;
        this.envs = draft.envs;
        this.capabilities = draft.capabilities;
        this.portsExpanded = !!project.forward_ports && project.forward_ports.length > 0;
        this.allowlistExpanded = !!project.sandbox_network_allowlist && project.sandbox_network_allowlist.length > 0;
        this.mountsExpanded = !!project.sandbox_mounts && project.sandbox_mounts.length > 0;
        this.envsExpanded = !!project.sandbox_envs && project.sandbox_envs.length > 0;
        this.capsExpanded = !!project.sandbox_capabilities && project.sandbox_capabilities.length > 0;
        if (this.unreadRow) {
            this.unreadRow = false;
            this.prevSandboxEnabled = draft.sandboxEnabled;
        } else {
            this.autoAnswerIsolation(draft.sandboxEnabled);
        }
    }

    /**
     * The draft as plain data, for the comparison that writes it.
     *
     * The five row lists are `$state`, so they are read into copies. Handing back the live array would
     * give the caller the modal's own rows: `projectChanges` puts its result straight into the PUT
     * body, so a later edit of the draft would be a change to a request already being sent.
     */
    snapshot(): SandboxDraft {
        return {
            sandboxEnabled: this.sandboxEnabled,
            networkIsolation: this.networkIsolation,
            networkIsolationBaseline: this.networkIsolationBaseline,
            memoryLimitMB: this.memoryLimitMB,
            image: this.image,
            dockerfilePath: this.dockerfilePath,
            buildContext: this.buildContext,
            imageSource: this.imageSource,
            forwardPorts: this.forwardPorts.map((port) => ({ ...port })),
            networkAllowlist: [...this.networkAllowlist],
            networkEnforce: this.networkEnforce,
            mounts: this.mounts.map((mount) => ({ ...mount })),
            envs: this.envs.map((env) => ({ ...env })),
            capabilities: [...this.capabilities],
        };
    }

    /**
     * Turning sandboxing on answers the isolation switch yes, because a sandbox with the network
     * open is not what a person who just enabled isolation asked for — unless they have moved that
     * switch themselves, in which case their answer stands. Call it after every change of the
     * sandbox switch, whoever made the change.
     */
    onSandboxEnabledChanged(): void {
        this.autoAnswerIsolation(this.sandboxEnabled);
    }

    /** The rule, read against the switch's new answer rather than the field that holds it. */
    private autoAnswerIsolation(enabled: boolean): void {
        if (enabled && this.prevSandboxEnabled === false && !this.userToggledNetwork) {
            this.networkIsolation = true;
            this.networkIsolationBaseline = true;
        }
        this.prevSandboxEnabled = enabled;
    }

    /** The isolation row saw a click, so the switch now holds the person's own answer. */
    markNetworkTouched(): void {
        this.userToggledNetwork = true;
    }

    /** The person declined to disable sandboxing: put the row's answer back. */
    restoreSandboxEnabled(project: Project): void {
        this.sandboxEnabled = project.sandbox_enabled ?? false;
        this.onSandboxEnabledChanged();
    }

    /** The Dockerfile this draft picked differs from the one the row names. */
    dockerfileChanged(project: Project): boolean {
        return this.dockerfilePath !== (project.sandbox_dockerfile_path ?? '');
    }

    /** Choose the Dockerfile the project builds its image from. */
    selectDockerfile(path: string): void {
        this.dockerfilePath = path;
        this.imageSource = 'dockerfile';
    }

    chooseImageSource(source: ImageSource): void {
        this.imageSource = source;
        this.buildError = '';
    }

    get hasPendingPort(): boolean { return String(this.newContainerPort).trim() !== ''; }

    get hasPendingRule(): boolean { return this.newNetworkRule.trim() !== ''; }

    get hasPendingMount(): boolean {
        return this.newMountHostPath.trim() !== '' || this.newMountContainerPath.trim() !== '';
    }

    get hasPendingEnv(): boolean { return this.newEnvKey.trim() !== ''; }

    /** Anything typed but not added, which a save would silently drop. */
    get hasPendingRow(): boolean {
        return this.hasPendingPort || this.hasPendingMount || this.hasPendingEnv || this.hasPendingRule;
    }

    // ── Forwarded ports ──────────────────────────────────────────────────────

    /**
     * Read the ports the container is publishing now: the project's own terminal plus every running
     * task. Answers with the board's tasks so the caller can count what is in progress, or null when
     * the board could not be read — which is not the answer "nothing is running".
     */
    async loadActivePorts(projectId: string): Promise<Task[] | null> {
        try {
            const proj = await getProject(projectId);
            this.terminalPorts = proj.active_terminal_ports || [];
        } catch {
            // Ignore fetch errors
        }
        try {
            const board = await getBoard(projectId);
            const map = new Map<number, number>();
            for (const ap of this.terminalPorts) {
                map.set(ap.container_port, ap.host_port);
            }
            for (const task of board.tasks) {
                if (task.execution_state === 'running' && task.assigned_ports) {
                    for (const ap of task.assigned_ports) {
                        map.set(ap.container_port, ap.host_port);
                    }
                }
            }
            this.activeHostPorts = map;
            return board.tasks;
        } catch {
            // Ignore fetch errors
            return null;
        }
    }

    editPort(index: number): void {
        this.editingPortIndex = index;
        this.newContainerPort = String(this.forwardPorts[index].container_port);
        this.newHostIP = bindForInput(this.forwardPorts[index].host_ip);
        this.portError = '';
    }

    cancelPortEdit(): void {
        this.editingPortIndex = null;
        this.newContainerPort = '';
        this.newHostIP = '';
        this.portError = '';
    }

    addPortForward(): void {
        this.portError = '';
        this.saveWarning = '';
        const message = portRowError(this.newContainerPort, this.newHostIP);
        if (message) {
            this.portError = message;
            return;
        }
        const container = Number(this.newContainerPort);
        const hostIP = normalizeBind(this.newHostIP) ?? '';
        const entry: PortForward = hostIP ? { container_port: container, host_ip: hostIP } : { container_port: container };
        this.forwardPorts = putRow(this.forwardPorts, this.editingPortIndex, entry);
        this.editingPortIndex = null;
        this.newContainerPort = '';
        this.newHostIP = '';
    }

    removePortForward(index: number): void {
        this.forwardPorts = this.forwardPorts.filter((_, i) => i !== index);
    }

    // ── Network allow-list ───────────────────────────────────────────────

    editNetworkRule(index: number): void {
        this.editingRuleIndex = index;
        this.newNetworkRule = this.networkAllowlist[index];
        this.networkRuleError = '';
    }

    cancelRuleEdit(): void {
        this.editingRuleIndex = null;
        this.newNetworkRule = '';
        this.networkRuleError = '';
    }

    /**
     * The shape check here is a courtesy: the server canonicalizes each entry again on save and
     * refuses what it cannot use, and the container reads only the stored value.
     */
    addNetworkRule(): void {
        this.networkRuleError = '';
        this.saveWarning = '';
        const rule = this.newNetworkRule.trim().toLowerCase();
        const message = networkRuleRowError(rule);
        if (message) {
            this.networkRuleError = message;
            return;
        }
        if (this.editingRuleIndex === null && this.networkAllowlist.some((r) => r.toLowerCase() === rule)) {
            this.networkRuleError = t('sandbox.netRuleDuplicate');
            return;
        }
        this.networkAllowlist = putRow(this.networkAllowlist, this.editingRuleIndex, rule);
        this.editingRuleIndex = null;
        this.newNetworkRule = '';
    }

    removeNetworkRule(index: number): void {
        this.networkAllowlist = this.networkAllowlist.filter((_, i) => i !== index);
    }

    // ── Bind mounts ──────────────────────────────────────────────────────────

    editMount(index: number): void {
        this.editingMountIndex = index;
        this.newMountHostPath = this.mounts[index].host_path;
        this.newMountContainerPath = this.mounts[index].container_path;
        this.newMountMode = this.mounts[index].mode;
        this.mountError = '';
    }

    cancelMountEdit(): void {
        this.editingMountIndex = null;
        this.newMountHostPath = '';
        this.newMountContainerPath = '';
        this.newMountMode = 'rw';
        this.mountError = '';
    }

    addMount(): void {
        this.mountError = '';
        this.saveWarning = '';
        if (!this.newMountHostPath.trim()) {
            this.mountError = t('sandbox.mountHostPathError');
            return;
        }
        if (!this.newMountContainerPath.trim()) {
            this.mountError = t('sandbox.mountContainerPathError');
            return;
        }
        const mount = {
            host_path: this.newMountHostPath.trim(),
            container_path: this.newMountContainerPath.trim(),
            mode: this.newMountMode,
        };
        this.mounts = putRow(this.mounts, this.editingMountIndex, mount);
        this.editingMountIndex = null;
        this.newMountHostPath = '';
        this.newMountContainerPath = '';
        this.newMountMode = 'rw';
    }

    removeMount(index: number): void {
        this.mounts = this.mounts.filter((_, i) => i !== index);
    }

    // ── Environment variables ────────────────────────────────────────────────

    editEnv(index: number): void {
        this.editingEnvIndex = index;
        this.newEnvKey = this.envs[index].key;
        this.newEnvValue = this.envs[index].value;
        this.envError = '';
    }

    cancelEnvEdit(): void {
        this.editingEnvIndex = null;
        this.newEnvKey = '';
        this.newEnvValue = '';
        this.envError = '';
    }

    /**
     * A declaration is always a `KEY=VALUE` pair: the container is given only what was configured,
     * so a name with no value is refused here rather than becoming a bare `-e NAME` that inherits
     * whatever the server happens to hold.
     */
    addEnv(): void {
        this.envError = '';
        this.saveWarning = '';
        if (!this.newEnvKey.trim()) {
            this.envError = t('sandbox.envNameError');
            return;
        }
        const isDuplicate = this.envs.some((e, i) =>
            i !== this.editingEnvIndex && e.key === this.newEnvKey.trim()
        );
        if (isDuplicate) {
            this.envError = t('sandbox.envDuplicateError', { name: this.newEnvKey.trim() });
            return;
        }
        const env = {
            key: this.newEnvKey.trim(),
            value: this.newEnvValue,
        };
        this.envs = putRow(this.envs, this.editingEnvIndex, env);
        this.editingEnvIndex = null;
        this.newEnvKey = '';
        this.newEnvValue = '';
    }

    removeEnv(index: number): void {
        this.envs = this.envs.filter((_, i) => i !== index);
    }

    // ── Capabilities ─────────────────────────────────────────────────────────

    capSuggestions = $derived(capSuggestionsFor(this.capInputValue, this.capabilities));

    missingDefaultCapabilities = $derived(capabilitiesToAdd(this.capabilities));

    /** Grants Docker's default set and keeps whatever is already on the list. */
    addDefaultCapabilities(): void {
        this.capabilities = [...this.capabilities, ...this.missingDefaultCapabilities];
    }

    addCapability(cap: string): void {
        const normalized = normalizeCapability(cap);
        if (!normalized || this.capabilities.includes(normalized)) return;
        this.capabilities = [...this.capabilities, normalized];
        this.capInputValue = '';
        this.capDropdownOpen = false;
        this.capSelectedIndex = -1;
    }

    removeCapability(cap: string): void {
        this.capabilities = this.capabilities.filter(c => c !== cap);
    }

    /** Tab and the arrows walk the suggestions into the field; Enter adds what the field holds. */
    handleCapInputKeydown(e: KeyboardEvent): void {
        const suggestions = this.capSuggestions;
        if (e.key === 'Tab') {
            e.preventDefault();
            if (suggestions.length > 0) {
                const shift = e.shiftKey;
                if (this.capSelectedIndex < 0) {
                    this.capSelectedIndex = shift ? suggestions.length - 1 : 0;
                } else {
                    this.capSelectedIndex = shift
                        ? (this.capSelectedIndex - 1 + suggestions.length) % suggestions.length
                        : (this.capSelectedIndex + 1) % suggestions.length;
                }
                this.capInputValue = suggestions[this.capSelectedIndex];
            }
        } else if (e.key === 'Enter' && this.capInputValue.trim()) {
            e.preventDefault();
            if (this.capSelectedIndex >= 0 && suggestions[this.capSelectedIndex]) {
                this.addCapability(suggestions[this.capSelectedIndex]);
            } else {
                this.addCapability(this.capInputValue);
            }
        } else if (e.key === 'ArrowDown' && suggestions.length > 0) {
            e.preventDefault();
            this.capSelectedIndex = this.capSelectedIndex < 0 ? 0 : (this.capSelectedIndex + 1) % suggestions.length;
            this.capInputValue = suggestions[this.capSelectedIndex];
        } else if (e.key === 'ArrowUp' && suggestions.length > 0) {
            e.preventDefault();
            this.capSelectedIndex = this.capSelectedIndex < 0
                ? suggestions.length - 1
                : (this.capSelectedIndex - 1 + suggestions.length) % suggestions.length;
            this.capInputValue = suggestions[this.capSelectedIndex];
        } else if (e.key === 'Backspace' && !this.capInputValue && this.capabilities.length > 0) {
            this.removeCapability(this.capabilities[this.capabilities.length - 1]);
        } else if (e.key === 'Escape') {
            this.capDropdownOpen = false;
            this.capSelectedIndex = -1;
        }
    }

    handleCapInputChange(): void {
        this.capSelectedIndex = -1;
        this.capDropdownOpen = true;
    }

    // ── The image build ──────────────────────────────────────────────────────

    /** Read the build or pull this project's image is already running, if there is one.
     *
     *  A screen that started the build reads its own stream, and a second reader would print every line twice.
     *  A screen already watching does not start a second watch. */
    async watchBuild(projectId: string): Promise<void> {
        if (this.ownBuild || this.watch) return;
        const watching = new AbortController();
        this.watch = watching;
        try {
            await watchSandboxImageBuild(projectId, (status) => this.onBuildStatus(status), watching.signal);
        } catch (e) {
            if (!watching.signal.aborted) this.buildError = String(e);
        } finally {
            if (this.watch === watching) this.watch = null;
            // The stream ended, either with the preparation or with this screen's reading of it. Nothing more
            // arrives, so nothing stays shown as running. A build this screen started is ended by `rebuild`,
            // which has its own answer.
            if (!this.ownBuild) this.building = false;
        }
    }

    /** The screen is closing. Stop reading, and leave the build to whoever started it. */
    stopWatching(): void {
        this.watch?.abort();
        this.watch = null;
    }

    /** One status from the build this screen is reading: either a line for the log, or a phase the build moved
     *  to. */
    private onBuildStatus(status: SandboxImageStatus): void {
        if (status.line) {
            this.buildLog.push(status.line);
            return;
        }
        switch (status.phase) {
            case 'building_image':
            case 'pulling_image':
                this.building = true;
                break;
            case 'cancelled':
                this.building = false;
                this.buildCancelled = true;
                break;
            case 'failed':
                this.building = false;
                this.buildError = status.error || t('sandbox.buildFailed');
                break;
            default:
                this.building = false;
        }
    }

    /** Stop the build this project's image is running. It may have been started by a task or a terminal, which
     *  is why the button is offered for a build this screen only watches. */
    async cancelBuild(project: Project): Promise<void> {
        if (this.cancelling) return;
        this.cancelling = true;
        try {
            if (await cancelSandboxImageBuild(project.id)) {
                // A build this screen started ends with one line of its own stream, and that line is the error
                // this button caused. Say it was cancelled instead.
                if (this.ownBuild) this.buildCancelled = true;
            }
        } catch (e) {
            this.buildError = String(e);
        } finally {
            this.cancelling = false;
        }
    }

    /** Record a fault from the build this screen started. A build that its own Cancel button stopped is not a
     *  fault: the screen says it was cancelled instead. */
    private noteBuildFault(fault: string): void {
        if (!this.buildCancelled) this.buildError = fault;
    }

    async rebuild(project: Project): Promise<void> {
        if (!this.dockerfilePath || this.building) return;
        this.building = true;
        this.ownBuild = true;
        this.buildError = '';
        this.buildCancelled = false;
        this.buildLog = [];

        try {
            // The build reads the row, so the Dockerfile section's unsaved fields go first.
            const pending = dockerfileSourceChanges(project, this.snapshot());
            if (Object.keys(pending).length > 0) {
                await updateProject(project.id, pending);
            }
            await buildSandboxImageStream(project.id, (line: string) => {
                if (line.startsWith('error: ')) {
                    this.noteBuildFault(line.slice(7));
                } else {
                    this.buildLog.push(line);
                }
            });
        } catch (e) {
            this.noteBuildFault(String(e));
        } finally {
            this.building = false;
            this.ownBuild = false;
        }
    }
}
