// Package sandbox owns the containers a task runs in: podman with the gVisor runsc runtime, the
// container environment, host-bound port forwarding, interactive shells, and the sandbox-bridge
// client.
//
// The bridge has no listener and no port: one connection is one podman exec, and its lifetime is
// its consumer's. A sandbox is created only where gVisor is verified, with no fallback to the host.
package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"mike/pkg/bridge"
	"mike/pkg/logging"
	"mike/pkg/netrelay"
	"mike/pkg/sandboxruntime"
)

const (
	// ContainerNamePrefix is the prefix for sandbox container names.
	ContainerNamePrefix = "kanban-sandbox"
	// projectImagePrefix is the prefix of the name a project's own build is tagged with. The
	// cross-package contract is ProjectImageName(), which is the only reader.
	projectImagePrefix = "sandbox"
	// BaseImage is the image a project with no image of its own runs on.
	BaseImage = "docker.io/library/ubuntu:latest"
	// SkillsMount is where the prompts/skills/ directory is bind-mounted read-only.
	SkillsMount = "/mnt/skills"
	// ProjectSkillsMount is where one project's .agents/skills/ directory is bind-mounted read-only.
	// Nothing else mounts that directory, so the paths the prompt names are unreadable in the container
	// without this bind.
	ProjectSkillsMount = "/mnt/project-skills"
	// defaultMountRoot is where a project's worktree is bind-mounted inside its container. Ask with
	// MountRootPath(); nothing else reads this one, because the bind that creates the mount and the fs
	// API's containment check that judges a request against it must be given one answer.
	defaultMountRoot = "/home/sandbox"
	// livenessTTL is how long a confirmed container liveness answer is reused. One entry spares every
	// FS operation a podman inspect.
	livenessTTL = 5 * time.Minute
)

// projectKeyPrefix marks the container and terminal session a project owns directly, which has no
// task to be keyed by.
const projectKeyPrefix = "proj:"

// ProjectKey is the key a project's own container and its project terminal are held under, because
// neither has a task ID. A key of any other shape is a task's.
func ProjectKey(projectID string) string { return projectKeyPrefix + projectID }

// IsProjectKey reports whether a key names a project's own container or terminal rather than a task's.
func IsProjectKey(key string) bool { return strings.HasPrefix(key, projectKeyPrefix) }

// SandboxManager manages gVisor sandbox containers for tasks.
type SandboxManager struct {
	mu            sync.Mutex
	rt            *sandboxruntime.Runtime
	active        map[string]string          // taskID -> containerName
	mountPaths    map[string]string          // taskID -> mount path inside container
	agents        map[string]*agentConn      // taskID -> agent pipes + process
	clients       map[string]*bridge.Client  // taskID -> agent client (cached)
	livenessCache map[string]time.Time       // taskID -> last time running was confirmed
	mem           sandboxruntime.MemoryUsage // taskID -> container memory, via containerName
	netRunID      map[string]int64           // run generation, so the panel can tell one container's ledger from the next
	// netRelays is one relay child per networked container, and netSnap the newest ledger each
	// child pushed. The host's socket table is read nowhere: the relay is the only network path, so
	// it is also the only meter (docs/sandbox-runtime.md).
	netRelays map[string]*netRelayProc
	netSnap   map[string]netrelay.Event
	// exePath is this server's own binary: netrelay is a mode of it. relayStart is the
	// test seam of startNetRelay.
	exePath    string
	relayStart func(exe, socketPath, policyPath, runscPath string, forwards []netrelay.ForwardSpec) (*exec.Cmd, error)
	// podmanRun is the test seam of podmanExec, for the decisions a build makes about the host's image
	// store. Unset everywhere except a test.
	podmanRun func(args ...string) ([]byte, error)
	// capsMB is each live container's limit in MB as it was created, or 0 when it is unlimited. It is
	// recorded here because the project's configured limit can change while the container is running.
	capsMB map[string]int64
	// Set under mu; never called with mu held — the sink writes to SQLite.
	peakSink func(taskID string, peakMB int64, oomKills int64)
	// netTotalsSink receives a relayed run's final byte totals, beside the peak sink: the ledger is
	// live, these outlive the server.
	netTotalsSink func(taskID string, rxTotal, txTotal uint64)
	// imageOps holds in-flight image builds/pulls by image ref, so concurrent sandbox starts share
	// one build. imageOpsMu is separate from mu: a build runs for minutes and must not block the
	// container maps.
	imageOpsMu sync.Mutex
	imageOps   map[string]*imageOp
	available  bool
	// gvisorVersion is the runsc release the availability probe read, recorded with `available` so the
	// About row and the sandboxing decision come from one probe.
	gvisorVersion string
}

// NewSandboxManager builds a manager and asks the shared probe whether this host runs gVisor.
func NewSandboxManager(boot sandboxruntime.Boot) *SandboxManager {
	rt := sandboxruntime.NewRuntimeWithBoot(boot)
	exe, _ := os.Executable()
	sm := &SandboxManager{
		rt:            rt,
		active:        make(map[string]string),
		mountPaths:    make(map[string]string),
		agents:        make(map[string]*agentConn),
		clients:       make(map[string]*bridge.Client),
		livenessCache: make(map[string]time.Time),
		mem:           sandboxruntime.NewMemoryTracker(rt),
		netRunID:      make(map[string]int64),
		imageOps:      make(map[string]*imageOp),
	}
	sm.exePath = exe
	sm.relayStart = defaultRelayStart
	sm.available = sm.checkAvailable()
	sm.gvisorVersion = sm.rt.RunscVersion()
	if sm.available {
		logging.For(logging.Sandbox).Info("gVisor available, sandboxing enabled")
		// The sweep is a host-wide delete, so it happens only when this process claimed that
		// authority at startup (server.NewServer does; a test binary's zero Boot does not).
		if boot.SweepStaleContainersAtBoot {
			sm.cleanupStaleContainers()
		}
	} else {
		logging.For(logging.Sandbox).Info("gVisor not available (runsc not found), sandboxing disabled")
	}
	return sm
}

// IsAvailable reports whether this host can run a gVisor container, as the one shared probe answered
// when this manager was built.
func (sm *SandboxManager) IsAvailable() bool {
	return sm.available
}

// GVisorVersion returns the installed runsc release, or "" when this host has none that answers. See
// sandboxruntime.Runtime.RunscVersion().
func (sm *SandboxManager) GVisorVersion() string {
	return sm.gvisorVersion
}

// checkAvailable asks the one gVisor probe. The extension sandbox manager calls the same probe, so
// the two cannot disagree about this host — see sandboxruntime.Runtime.GVisorAvailable().
func (sm *SandboxManager) checkAvailable() bool {
	return sm.rt.GVisorAvailable("sandbox")
}

// Client answers the bridge client for a task, built over the agent's pipes when no live client
// is cached. The client speaks to the bridge over those pipes and opens no socket.
func (sm *SandboxManager) Client(taskID string) (*bridge.Client, error) {
	sm.mu.Lock()
	if c, ok := sm.clients[taskID]; ok {
		if c.IsAlive() {
			sm.mu.Unlock()
			return c, nil
		}
		delete(sm.clients, taskID)
	}
	ac, ok := sm.agents[taskID]
	sm.mu.Unlock()

	if !ok {
		return nil, fmt.Errorf("no agent process for task %s", taskID)
	}

	client := bridge.NewClient(ac.stdin, ac.stdout)

	sm.mu.Lock()
	sm.clients[taskID] = client
	sm.mu.Unlock()
	return client, nil
}

// mountRoot holds an injected mount root, empty in every build but a test's. main never sets it, so the
// root a person's file request is judged against is the one createContainerArgs mounted.
var mountRoot string

// MountRootPath is the root a project's worktree is mounted at inside its container. MountPath() builds
// a path under it; this is what a caller comparing a request's spelling against the mount asks.
func MountRootPath() string {
	if mountRoot != "" {
		return mountRoot
	}
	return defaultMountRoot
}

// SetMountRoot aims the mount at root for this process and answers the function that puts it back.
// Only a test sets it: a test that needs a checkout at the path its own container mounts at — the
// collision docs/confinement.md names — cannot stage one under a directory a test user does not own.
// Production reads no such value from anywhere.
func SetMountRoot(root string) func() {
	previous := mountRoot
	mountRoot = strings.TrimSpace(root)
	return func() { mountRoot = previous }
}
