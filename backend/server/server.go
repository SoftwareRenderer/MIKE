// Package server is the HTTP boundary: routing, session/CSRF middleware, host pinning, the
// WebSocket hub, static serving of the built frontend, preview and file endpoints.
// Handlers stay thin and delegate to backend/api, backend/exec and backend/extensions.
package server

import (
	"context"
	stdtls "crypto/tls"
	"encoding/json/v2"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"mike/backend/agent"
	"mike/backend/api"
	"mike/backend/auth"
	"mike/backend/config"
	"mike/backend/crypto"
	kanbanexec "mike/backend/exec"
	"mike/backend/extensions"
	"mike/backend/fsutil"
	"mike/backend/git"
	"mike/backend/httputil"
	"mike/backend/llmadapter"
	"mike/backend/lsp"
	"mike/backend/mcp"
	"mike/backend/prompts"
	"mike/backend/sandbox"
	"mike/backend/startup"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/term"
	"mike/backend/tls"
	"mike/backend/types"
	"mike/backend/updates"
	"mike/pkg/keylock"
	"mike/pkg/logging"
	"mike/pkg/sandboxruntime"
)

type Server struct {
	// base is the parent of every detached operation: work a person started that leaves server state
	// behind and must not end because a browser tab closed. The first shutdown stage cancels it and
	// nothing else does. A request that goes away cancels its own context, never this one.
	base context.Context
	// baseCancel is the detached-work stage's step, beside the context so a caller takes both or neither.
	baseCancel context.CancelFunc

	// shutdown holds the step registered for each stage, in the order Shutdown walks them. A component
	// registers where it is built (lifecycle.go); a stage with no registered step runs nothing.
	shutdown [stageCount]func()

	store               *store.Store
	configStore         *config.ConfigStore
	sessionMgr          *auth.SessionManager
	apiTokens           *auth.APITokenManager
	projectHandler      *api.ProjectHandler
	scaffoldHandler     *api.ExtensionScaffoldHandler
	taskHandler         *api.TaskHandler
	boardHandler        *api.BoardHandler
	appStreamMgr        *stream.AppStreamManager
	gitHandler          *api.GitHandler
	executor            *kanbanexec.TaskExecutor
	terminalMgr         *term.TerminalManager
	sandboxMgr          *sandbox.SandboxManager
	updatesService      *updates.Service
	restart             chan struct{}
	sandboxStatsSampler *stream.SandboxStatsSampler
	agentRegistry       *agent.AgentRegistry
	extStore            *extensions.ExtensionStore
	// projectSecrets is the accessor for the project text a read never hands back — the GitHub token a
	// draft-PR request spends. It is built once, beside the other holders of the process's one key.
	projectSecrets *store.ProjectSecrets
	extensionsDir  string              // where extension files live on disk (prompt overlay, llm mappings)
	llmAdapter     *llmadapter.Adapter // provider request adaptation (llm extensions)
	extSandboxMgr  *extensions.ExtensionSandboxManager
	extHandler     *extensions.ExtensionHandler
	extLSPMgr      *lsp.ExtensionLSPManager
	// Read per turn and per config request, so it holds nothing that can fall behind the store.
	extToolRegistry *extensions.ToolRegistry
	// mcpRegistry is the per-project MCP offer; see backend/mcp.
	mcpRegistry  *mcp.Registry
	lspHandler   *lsp.LSPHandler
	loginLimiter *RateLimiter
	// pairing holds the outstanding pairing codes — in memory, because a code exists for the length of
	// one ceremony and a restart dropping it is the correct expiry (docs/passkeys.md).
	pairing *auth.PairingCodes
	// passkeys runs the two WebAuthn ceremonies against the credential table.
	passkeys     *auth.Passkeys
	previewStore *previewStore
	mux          *http.ServeMux
	// router is what every request enters: the mux, then the SPA behind it.
	router http.Handler
	addr   string
	// assets is the built SPA, rooted at its document directory. The static routes read nothing else.
	assets    fs.FS
	tlsConfig *tls.Config
	// settings is read instead of the environment: no request can observe a different process than
	// the one that started.
	settings startup.Config

	// hostRoot jails the no-project file endpoints (picker, mkdir, git init, add-project path).
	// Built once and shared with the project handler so the two cannot disagree.
	hostRoot *fsutil.HostRoot

	// gitProject holds the lock table for project-level git work from a browser tab: stash, checkout, pull
	// and push. Every task shares the project's .git/refs/stash, so two of them at once overwrite each
	// other's entry. A named type keeps a task ID out of a project's table: the two ID alphabets are the same.
	//
	// A task's own worktree has no table here: that lock belongs to the executor, and this package reaches
	// it only through (*Server).lockWorktree and (*Server).lockWorktreeWatched.
	gitProject gitProjectLocks
}

type gitProjectLocks struct{ keylock.Table }

// requestLockSlowWait is the threshold for a wait a person is watching. It is not a deadline: a push to
// a slow remote holds the project lock for as long as that push takes, and answering "busy" then would
// be worse than waiting.
const requestLockSlowWait = 5 * time.Second

func requestWaitReporter() keylock.WaitReport {
	return func(id string, waited time.Duration) {
		logging.For(logging.Git).With(logging.ProjectID, id).Warnf(
			"waited %s for the project's git operations - another one is still running", waited.Round(time.Second))
	}
}

// meminfoMB parses the host's total and available RAM from /proc/meminfo, in MB. ok is false when a
// line is missing or unparsable, so a caller never receives a 0 and reads it as an empty host.
func meminfoMB(contents string) (totalMB, availableMB int64, ok bool) {
	wanted := map[string]*int64{"MemTotal:": &totalMB, "MemAvailable:": &availableMB}
	found := map[string]bool{}
	for _, line := range strings.Split(contents, "\n") {
		for prefix, dst := range wanted {
			if found[prefix] || !strings.HasPrefix(line, prefix) {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				continue
			}
			if kb, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				*dst = kb / 1024 // the file reports kB
				found[prefix] = true
			}
		}
	}
	if len(found) != len(wanted) {
		return 0, 0, false
	}
	return totalMB, availableMB, true
}

// readMeminfoMB is the only reader of /proc/meminfo in this process.
func readMeminfoMB() (totalMB, availableMB int64, ok bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		logging.For(logging.Startup).Warnf("reading /proc/meminfo: %v", err)
		return 0, 0, false
	}
	return meminfoMB(string(data))
}

// readTotalMemMB returns the host's total RAM in MB, or 0 when /proc/meminfo cannot be read.
func readTotalMemMB() int64 {
	totalMB, _, ok := readMeminfoMB()
	if !ok {
		logging.For(logging.Startup).Warn("reading /proc/meminfo: MemTotal unavailable — memory gate disabled")
		return 0
	}
	return totalMB
}

// selfRSSMB lifts VmRSS out of a /proc/self/status body. The parse sits apart from the read for the
// same reason `meminfoMB()` does: a test can settle the budget without a procfs.
func selfRSSMB(contents string) (int64, bool) {
	for _, line := range strings.Split(contents, "\n") {
		rest, ok := strings.CutPrefix(line, "VmRSS:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return 0, false
		}
		return kb / 1024, true
	}
	return 0, false
}

// readSelfRSSMB is this process's resident set in MB, and the only /proc/self read in the tree. A
// value that cannot be read answers false rather than zero, because "no reading" and "MIKE holds
// nothing" are different claims.
func readSelfRSSMB() (int64, bool) {
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, false
	}
	return selfRSSMB(string(data))
}

// selfProcessAccountant is MIKE's own process inside the memory budget: the server's resident set is
// RAM MIKE started and holds, with no cgroup and no limit, so held and charge are the same number.
// Host-side agent CLIs are not here — they book their own reservation through the gate.
type selfProcessAccountant struct {
	read func() (int64, bool)
	warn sync.Once
}

func (a *selfProcessAccountant) MemoryAccounting() (heldMB, chargeMB int64) {
	read := a.read
	if read == nil {
		read = readSelfRSSMB
	}
	rss, ok := read()
	if !ok {
		a.warn.Do(func() {
			logging.For(logging.Exec).Warn("reading /proc/self/status: VmRSS unavailable — MIKE's own process is left out of the memory budget")
		})
		return 0, 0
	}
	return rss, rss
}

// memoryBudget answers the exec memory budget from a single instant: how much of the host's RAM is
// in use and how much is free, and how much MIKE's containers hold and could still take. Every
// container belongs to exactly one of the two managers, so none of them is counted twice; the third
// accountant is the server process, which is no one's container.
type memoryBudget struct {
	accountants []memoryAccountant
	// meminfo overrides the host memory read; nil reads the real /proc/meminfo.
	meminfo func() (totalMB, availableMB int64, ok bool)
}

// memoryAccountant is the part of a container manager that the memory budget calls.
type memoryAccountant interface {
	MemoryAccounting() (heldMB, chargeMB int64)
}

// Measure implements stream.BudgetMeasure: what MIKE costs the ceiling, what it holds, and the two host
// figures the pause floor needs. What the rest of the host holds is in no sum the budget decides with, so
// it is not computed here.
func (b *memoryBudget) Measure() (mikeMB, heldMB, availableMB, totalMB int64, ok bool) {
	read := b.meminfo
	if read == nil {
		read = readMeminfoMB
	}
	total, available, memOK := read()
	if !memOK {
		return 0, 0, 0, 0, false
	}
	for _, a := range b.accountants {
		held, charge := a.MemoryAccounting()
		heldMB += held
		mikeMB += charge
	}
	return mikeMB, heldMB, available, total, true
}

// workspaceStorageProbe reads the filesystem holding the worktrees root. The root is a setting, so it
// is resolved per call. The failure is logged once: nothing else reports it.
func workspaceStorageProbe(root func() string) func() (fsutil.DiskUsage, bool) {
	var warned sync.Once
	return func() (fsutil.DiskUsage, bool) {
		usage, err := fsutil.DiskUsageFor(root())
		if err != nil {
			warned.Do(func() {
				logging.For(logging.Host).Warnf("reading the worktrees filesystem: the Done count will report no storage usage (%v)", err)
			})
			return fsutil.DiskUsage{}, false
		}
		return usage, true
	}
}

// The task row is the only thing that outlives the cgroup these numbers were read from.
func sandboxMemoryPeakSink(st *store.Store) func(taskID string, peakMB int64, oomKills int64) {
	return func(taskID string, peakMB int64, oomKills int64) {
		if err := st.RecordTaskSandboxMemory(taskID, peakMB, oomKills); err != nil {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("recording peak sandbox memory %d MB with %d OOM kills: %v", peakMB, oomKills, err)
		}
	}
}

// sandboxNetTotalsSink accumulates stopped-run totals for the restart fallback.
func sandboxNetTotalsSink(st *store.Store) func(taskID string, rxTotal, txTotal uint64) {
	return func(taskID string, rxTotal, txTotal uint64) {
		if err := st.RecordTaskSandboxNetTotals(taskID, rxTotal, txTotal); err != nil {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("recording relayed run totals %d/%d bytes: %v", rxTotal, txTotal, err)
		}
	}
}

// wireSandboxNetworkPersistence connects durable network history and stopped-run refreshes to the store.
func (s *Server) wireSandboxNetworkPersistence(st *store.Store) {
	s.sandboxMgr.SetNetworkRunsLoader(st.NetworkRuns)
	s.sandboxMgr.SetNetworkSnapshotSink(func(taskID string, stats types.SandboxNetworkStats) {
		if sandbox.IsProjectKey(taskID) {
			// A project terminal has no task row; only task network history is durable.
			return
		}
		if err := st.RecordNetworkRun(taskID, stats); err != nil {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("recording durable network run: %v", err)
		}
	})
	totalsSink := sandboxNetTotalsSink(st)
	s.sandboxMgr.SetNetworkTotalsSink(func(taskID string, rxTotal, txTotal uint64) {
		totalsSink(taskID, rxTotal, txTotal)
		s.sandboxStatsSampler.RefreshNetwork(taskID)
	})
}

// reg attaches a shutdown step and rejects invalid, nil, or duplicate registrations.
func (s *Server) reg(st stage, name string, run func()) error {
	if st < 0 || st >= stageCount {
		return fmt.Errorf("server: shutdown stage %d is outside the declared sequence", int(st))
	}
	if run == nil {
		// A nil method value would panic later during Shutdown.
		return fmt.Errorf("server: shutdown stage %s (%d) was registered with no step", stageNames[st], int(st))
	}
	if s.shutdown[st] != nil {
		return fmt.Errorf("server: shutdown stage %s (%d) registered twice", stageNames[st], int(st))
	}
	s.shutdown[st] = func() {
		logging.For(logging.HTTP).Infof("shutdown: %s", name)
		run()
	}
	return nil
}

// register stops the new component if registration fails.
func (s *Server) register(st stage, name string, run func()) error {
	if err := s.reg(st, name, run); err != nil {
		if run != nil {
			run()
		}
		return fmt.Errorf("register %s: %w", name, err)
	}
	return nil
}

func (s *Server) initLifecycle(settings startup.Config, closeStore func()) error {
	httputil.SetMessageBodyBytes(httputil.MessageBodyBytes(settings.FileSizeLimitBytes()))
	s.configStore.SetFileSizeLimitMB(settings.FileSizeLimitMegabytes())

	// Keep TLS CA availability process-wide so advertised links match the listener.
	s.configStore.SetTLSCAAvailable(s.localCAvailable())
	if err := s.register(stageLoginRateLimiter, "login rate limiter", s.loginLimiter.Stop); err != nil {
		return err
	}
	// Cancel detached work before closing resources it may use.
	if err := s.register(stageDetachedWork, "detached work", s.baseCancel); err != nil {
		return err
	}

	// The database is built first and closed last; pool waits are diagnostic.
	if err := s.register(stageDatabase, "database", func() {
		stats := s.store.DBStats()
		logging.For(logging.HTTP).Infof("database pool over this run: %d connection waits totalling %s (open=%d, inUse=%d, maxOpen=%d)", stats.WaitCount, stats.WaitDuration.Round(time.Millisecond), stats.OpenConnections, stats.InUse, stats.MaxOpenConnections)
		closeStore()
	}); err != nil {
		return err
	}
	s.store.StartVacuumSweep(s.base)
	return nil
}

// cleanupFailedConstruction shuts down registered steps before closing the store.
func cleanupFailedConstruction(s *Server, closeStore func()) {
	if s != nil {
		_ = s.Shutdown()
	}
	closeStore()
}

// adoptProviderFile reads the operator's provider list once and grafts it onto the store, before the first
// config read. A file the operator named that cannot be read returns the error: a deployment whose named
// file is a missing mount must not come up with the provider settings open.
func adoptProviderFile(cfgStore *config.ConfigStore, settings startup.Config, secretBox *crypto.Box) error {
	providerFile, err := config.LoadProviderFile(settings.ProvidersFile, settings.ProvidersFileExplicit, secretBox, settings.ProviderKeys)
	if err != nil {
		return err
	}
	cfgStore.SetProviderFile(providerFile)
	if providerFile != nil {
		logging.For(logging.Startup).Infof("the operator's provider file is in force: its providers are the only ones a run may dial, and Settings writes no provider")
	}
	reportStoredKeys(cfgStore)
	return nil
}

// reportStoredKeys says once at boot which stored API keys a run cannot spend, so a provider with no key is
// not silent about it.
func reportStoredKeys(cfgStore *config.ConfigStore) {
	for _, name := range cfgStore.ProvidersWithUnreadableKeys() {
		logging.For(logging.Startup).Warnf("provider %q has a stored API key this version cannot read; re-enter it under Settings", name)
	}
	for _, name := range cfgStore.ProvidersWithKeysTheFileIgnores() {
		logging.For(logging.Startup).Warnf("provider %q has a stored API key the operator's provider file does not use; a file row takes its key from the environment variable its api_key_env names", name)
	}
}

// sandboxBootDecisions resolves the sandbox boot once, where every MIKE_* the sandbox family
// reads lands in config.go — the runtime consumes the decision, never a variable.
func sandboxBootDecisions(settings startup.Config) sandboxruntime.Boot {
	return sandboxruntime.Boot{
		SweepStaleContainersAtBoot: settings.SweepStaleContainersAtBoot,
		AgentPath:                  settings.AgentPath,
		RunscPath:                  settings.RunscPath,
		BuildRunscPath:             settings.BuildRunscPath,
		RelayExePath:               settings.NetrelayPath,
	}
}

// installImageBuildLimits hands the resolved build limits to the package that enforces them. A bound on how
// many builds run at once logs itself; its absence is a default, not a state change worth a boot line.
func installImageBuildLimits(settings startup.Config) {
	sandbox.SetBuildOutputLimitMB(settings.BuildOutputLimitMB)
	logging.For(logging.Sandbox).Infof("one image build may write %d MB into its scratch directory (%s)",
		settings.BuildOutputLimitMB, startup.EnvBuildOutputLimitMB)
	sandbox.SetMaxConcurrentBuilds(settings.BuildMaxConcurrent)
	if settings.BuildMaxConcurrent > 0 {
		logging.For(logging.Sandbox).Infof("%d sandbox image builds may run at once (%s)",
			settings.BuildMaxConcurrent, startup.EnvBuildMaxConcurrent)
	}
}

type resolvedServerConfig struct {
	configStore  *config.ConfigStore
	secretBox    *crypto.Box
	config       *types.Config
	worktreesDir string
}

func resolveServerConfig(settings startup.Config, st *store.Store) (*resolvedServerConfig, error) {
	// The one key derivation this process performs: hundreds of milliseconds, so never on a request path.
	salt, err := st.InstallationSalt()
	if err != nil {
		return nil, fmt.Errorf("installation salt: %w", err)
	}
	secretBox, err := crypto.New(settings.EncryptionKey, salt)
	if err != nil {
		return nil, fmt.Errorf("derive secret key: %w", err)
	}

	cfgStore := config.NewConfigStore(st, settings.DBPath, Version, secretBox, config.Restrictions{MCP: settings.RestrictMCP, StatReset: settings.RestrictStatReset})
	cfgStore.SetRegistryURL(settings.RegistryURL)
	if err := adoptProviderFile(cfgStore, settings, secretBox); err != nil {
		return nil, err
	}
	cfg, err := cfgStore.Config()
	if err != nil {
		return nil, fmt.Errorf("get config: %w", err)
	}

	worktreesDir := settings.WorktreesOverride
	if worktreesDir == "" {
		worktreesDir = config.DefaultWorkspaceDir
	}
	cfgStore.SetWorkspaceDirOverride(worktreesDir)
	cfg.WorkspaceDir = worktreesDir
	if err := os.MkdirAll(cfg.WorkspaceDir, 0o755); err != nil {
		return nil, fmt.Errorf("create worktrees dir: %w", err)
	}
	return &resolvedServerConfig{
		configStore:  cfgStore,
		secretBox:    secretBox,
		config:       cfg,
		worktreesDir: worktreesDir,
	}, nil
}

// NewServer opens the database and wires components with their teardown steps.
// authoring is an optional extension scaffold bundle; nil declines scaffolding.
func NewServer(settings startup.Config, tlsCfg *tls.Config, assets fs.FS, authoring fs.FS) (result *Server, retErr error) {
	if assets == nil {
		return nil, fmt.Errorf("create server: no frontend assets")
	}
	// TLS is always required.
	if tlsCfg == nil {
		return nil, fmt.Errorf("create server: no TLS configuration")
	}
	dbPath, addr := settings.DBPath, settings.Addr
	store, err := store.NewStore(dbPath)
	if err != nil {
		return nil, fmt.Errorf("create store: %w", err)
	}
	var s *Server
	var closeStoreOnce sync.Once
	closeStore := func() {
		closeStoreOnce.Do(func() {
			if err := store.Close(); err != nil {
				logging.For(logging.HTTP).Infof("shutdown: closing database: %v", err)
			}
		})
	}
	defer func() {
		if retErr != nil {
			cleanupFailedConstruction(s, closeStore)
		}
	}()

	resolved, err := resolveServerConfig(settings, store)
	if err != nil {
		return nil, err
	}
	cfgStore := resolved.configStore
	secretBox := resolved.secretBox
	cfg := resolved.config
	worktreesDir := resolved.worktreesDir

	s = &Server{
		store:        store,
		configStore:  cfgStore,
		settings:     settings,
		addr:         addr,
		assets:       assets,
		tlsConfig:    tlsCfg,
		loginLimiter: newLoginRateLimiter(settings.LoginRateLimit),
	}
	// Built before any step can reference it: a registration reads the method value now, so a component
	// assigned later would register a nil step, which `reg()` refuses.
	s.base, s.baseCancel = context.WithCancel(context.Background())
	if err := s.initLifecycle(settings, closeStore); err != nil {
		return nil, err
	}
	s.gitProject.Configure(requestLockSlowWait, requestWaitReporter())
	s.previewStore = newPreviewStore()
	if err := s.register(stagePreviewSweeper, "preview sweeper", s.previewStore.stopSweeper); err != nil {
		return nil, err
	}
	s.previewStore.startSweeper()

	// The ceremony ticket seal is one use of this install's secret rather than the secret itself, so a
	// ticket copied out of a database is unreadable by another install.
	tickets, err := auth.NewTickets(settings.EncryptionKey)
	if err != nil {
		return nil, fmt.Errorf("ceremony tickets: %w", err)
	}
	s.pairing = auth.NewPairingCodes()
	s.passkeys = auth.NewPasskeys(store, tickets, s.pairing)
	sessionMgr, err := auth.NewSessionManager(s.base, store)
	if err != nil {
		return nil, fmt.Errorf("create session manager: %w", err)
	}
	s.sessionMgr = sessionMgr
	// Bearer tokens for headless clients. Issuance and revocation live behind the session-authed
	// /api/tokens routes; this manager is what authenticates them (token_auth.go).
	s.apiTokens = auth.NewAPITokenManager(store)

	worktreeMgr := git.NewWorktreeManager(store, cfgStore)
	s.appStreamMgr = stream.NewAppStreamManager(store, worktreeMgr)
	// Close websocket watchers before the resources they use.
	if err := s.register(stageWebsocketWatchers, "websocket watchers", s.appStreamMgr.Close); err != nil {
		return nil, err
	}
	s.appStreamMgr.SetStorageProbe(workspaceStorageProbe(cfgStore.WorkspaceDir))
	// The worktree walk a project's task figure is built from. The stream caches it per project and runs
	// it on its own goroutine, so nothing here waits for a checkout, and a project no board has open is
	// never walked at all.
	s.appStreamMgr.SetTaskSpaceProbe(worktreeMgr.MeasureProjectTaskSpace)
	// The boot decisions both sandbox managers share: whether this process claimed the host's
	// container namespace, and where the bridge binary lives.
	boot := sandboxBootDecisions(settings)
	s.restart = make(chan struct{}, 1)
	// The one place the update decisions are assembled: the URL and override from the resolved startup
	// config, the preference from the store, and the two paths only this server knows.
	updatesService, err := updates.New(updates.Options{
		ManifestURL:    settings.UpdateManifestURL,
		Version:        Version,
		Store:          updateStateStore{store},
		Bridge:         sandboxruntime.NewRuntimeWithBoot(boot).AgentBinaryPath,
		DisableUpdates: settings.DisableUpdates,
		Restart: func() error {
			select {
			case s.restart <- struct{}{}:
				return nil
			default:
				// A request is already waiting to restart; asking twice changes nothing.
				return nil
			}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create update service: %w", err)
	}
	s.updatesService = updatesService
	// The posture is announced once per boot so the operator's log, not the UI, is the record of why this
	// process will never ask about a release.
	switch install := updatesService.InstallShape(); {
	case settings.DisableUpdates:
		logging.For(logging.Updates).Infof("release updates are disabled by %s: this server will not check for, download, install or restart onto a release", updates.EnvDisableUpdates)
	case !install.CanStage:
		logging.For(logging.Updates).Infof("release updates are managed by your administrator: %s", install.Reason)
	default:
		manifestURL := settings.UpdateManifestURL
		if manifestURL == "" {
			manifestURL = updates.DefaultManifestURL
		}
		logging.For(logging.Updates).Infof("release updates are enabled against %s: the daily check and the download of a newer release run once this deployment opts in under Settings \u2192 About", manifestURL)
	}

	s.sandboxMgr = sandbox.NewSandboxManager(boot)
	if err := s.register(stageSandboxContainers, "sandbox containers", s.sandboxMgr.Cleanup); err != nil {
		return nil, err
	}
	// About states the release that same probe read, so the row and the sandboxing decision describe one
	// host.
	cfgStore.SetGVisorVersion(s.sandboxMgr.GVisorVersion())
	// A build's scratch root sits under the workspace root, outside every checkout and never the data directory.
	// Sweeping before anything starts means every entry here belongs to the previous process.
	sandbox.SetScratchRoot(worktreesDir)
	installImageBuildLimits(settings)
	sandbox.SweepScratch()
	if err := s.register(stageImageBuilds, "image builds", sandbox.CancelBuilds); err != nil {
		return nil, err
	}
	// Emits a sandbox_stats task event only when usage changes, and a sandbox_network_stats event when
	// a task's flow table or run totals change.
	s.sandboxStatsSampler = stream.NewSandboxStatsSampler(s.sandboxMgr, store, s.appStreamMgr,
		stream.DefaultSandboxSampleInterval, stream.DefaultSandboxStatsInterval, stream.DefaultSandboxNetworkSampleInterval)
	if err := s.register(stageSandboxStatsSampler, "sandbox stats sampler", s.sandboxStatsSampler.Stop); err != nil {
		return nil, err
	}
	s.appStreamMgr.SetSandboxStatsProvider(s.sandboxStatsSampler.LatestStatsProvider())
	s.appStreamMgr.SetSandboxNetworkStatsProvider(s.sandboxStatsSampler.LatestNetworkStatsProvider())
	s.sandboxMgr.SetMemoryPeakSink(sandboxMemoryPeakSink(store))
	s.wireSandboxNetworkPersistence(store)
	s.sandboxStatsSampler.Start()
	s.boardHandler = api.NewBoardHandler(store, cfgStore, s.sandboxMgr)
	s.terminalMgr = term.NewTerminalManager(store, cfgStore, s.sandboxMgr, nil, sandbox.DangerZone(settings.DangerZone)) // agentRegistry wired after creation
	// Before the sandbox containers: killing a session's shell after its container is gone leaves the
	// shell running.
	if err := s.register(stageTerminalSessions, "terminal sessions", s.terminalMgr.Close); err != nil {
		return nil, err
	}
	s.terminalMgr.SetOnPortsAssigned(func(taskID, projectID string, ports []types.AssignedPort) {
		// Column-only write: a full-row write from a row read a moment ago could
		// undo a concurrent status or execution_state change.
		if err := store.SetTaskAssignedPorts(taskID, projectID, ports); err != nil {
			logging.For(logging.Terminal).Warnf("failed to store port assignment for task %s: %v", taskID, err)
			return
		}
		task, err := store.TaskByID(taskID)
		if err != nil {
			logging.For(logging.Terminal).Warnf("failed to get task %s for port assignment: %v", taskID, err)
			return
		}
		s.appStreamMgr.BroadcastTaskUpdated(projectID, task)
	})
	s.terminalMgr.SetOnProjectPortsAssigned(func(projectID string, ports []types.AssignedPort) {
		s.appStreamMgr.BroadcastProjectPorts(projectID, ports)
	})
	commitQueue := kanbanexec.NewCommitQueue()

	s.extStore = extensions.NewExtensionStore(store, secretBox)
	if err := s.extStore.InitSchema(); err != nil {
		return nil, fmt.Errorf("init extension schema: %w", err)
	}

	// agent:// URLs are providers; the registry maps them to enabled agent extensions, and configStore
	// merges them into the /api/config response.
	agentRegistry := agent.NewAgentRegistry(s.extStore, cfgStore)
	s.agentRegistry = agentRegistry
	cfgStore.SetAgentRegistry(agentRegistry)

	extRegistry := extensions.NewRegistryClient()
	s.extSandboxMgr = extensions.NewExtensionSandboxManager(extRegistry, s.extStore, boot)
	if err := s.register(stageExtensionSandboxManager, "extension sandbox manager", s.extSandboxMgr.Close); err != nil {
		return nil, err
	}
	s.extSandboxMgr.SetExtraMountRoots(settings.ExtMountRoots)
	s.extLSPMgr = lsp.NewExtensionLSPManager(s.extStore, s.extSandboxMgr, store, settings.FileSizeLimitBytes())
	if err := s.register(stageExtensionLSPManager, "extension lsp manager", s.extLSPMgr.Close); err != nil {
		return nil, err
	}
	s.extToolRegistry = extensions.NewToolRegistry(s.extStore)
	cfgStore.SetServerToolLister(s.extToolRegistry)
	// The MCP registry joins the config's server list to each project's opt-in list. It holds no
	// connection: a listing is taken per server and reused, and a call dials when the model asks.
	s.mcpRegistry = mcp.NewRegistry(cfgStore, store, mcp.Identity{Name: "mike", Version: Version})
	// The posture is announced once per boot, the way the release-update switch is: the log, not the UI,
	// is the record of which switch this process booted on.
	if settings.RestrictMCP {
		logging.For(logging.MCP).Infof("the MCP registry is frozen by %s: no server can be added, edited, removed or tested from Settings, and a project still opts in per server", config.EnvRestrictMCP)
	}
	if settings.RestrictStatReset {
		logging.For(logging.Startup).Infof("token stats cannot be reset because of %s: usage keeps being recorded, and deleting a task or project still removes its own rows", config.EnvRestrictStatReset)
	}

	// Enabled `llm` extensions rewrite MIKE's provider requests; their mappings files are
	// re-collected on every extension change below.
	extCfg := &extensions.ExtensionConfig{RegistryURL: cfg.RegistryURL}
	s.extensionsDir = extCfg.ExtensionsDirOrDefault()
	// The no-project jail: home plus the directories declared at startup, which no request can
	// carry. The data directory is deliberately absent — it holds kanban.db and the TLS keys.
	s.hostRoot = fsutil.NewHostRoot(settings.AllowRootFS, cfg.WorkspaceDir, extCfg.ExtensionsDirOrDefault())
	s.extSandboxMgr.SetWorkspaceDir(cfg.WorkspaceDir)
	s.extSandboxMgr.SetExtensionsDir(extCfg.ExtensionsDirOrDefault())
	s.llmAdapter = llmadapter.NewAdapter()
	refreshLLMAdapters := func() {
		ms, err := extensions.CollectLLMMappings(s.extStore, extCfg.ExtensionsDirOrDefault())
		if err != nil {
			logging.For(logging.HTTP).Infof("collect llm mappings: %v", err)
			return
		}
		s.llmAdapter.SetMappings(ms)
	}
	refreshLLMAdapters()
	cfgStore.SetLLMAdapter(s.llmAdapter)

	s.refreshPromptLocale()

	s.projectSecrets = store.NewProjectSecrets(secretBox)
	s.executor = kanbanexec.NewTaskExecutor(kanbanexec.Deps{
		Store:              store,
		ConfigStore:        cfgStore,
		AppStreamMgr:       s.appStreamMgr,
		WorktreeMgr:        worktreeMgr,
		SandboxMgr:         s.sandboxMgr,
		AgentRegistry:      agentRegistry,
		LSPMgr:             s.extLSPMgr,
		CommitQueue:        commitQueue,
		ExtensionTools:     s.extToolRegistry,
		MCP:                s.mcpRegistry,
		RewindConversation: s.rewindConversationForRow,
		Secrets:            s.projectSecrets,

		AllowPrivateSubmoduleHosts: settings.AllowPrivateSubmoduleHosts,
		FileSizeLimitBytes:         settings.FileSizeLimitBytes(),
		Detached:                   s.Detached,
	})
	s.executor.SetLLMAdapter(s.llmAdapter)
	// The budget is measured on the same tick that samples the containers it counts, and reports
	// straight to the gate: MIKE's own cost, what it holds, and the host figures its pause floor needs.
	s.sandboxStatsSampler.SetBudget(
		&memoryBudget{accountants: []memoryAccountant{s.sandboxMgr, s.extSandboxMgr, &selfProcessAccountant{}}},
		s.executor.MemGate().SetMeasurements)
	s.executor.RecoverStaleTasks()
	// The gate capacity is MIKE_MEMORY_BUDGET_PCT of total physical memory; a total of 0 disables the
	// gate.
	if totalMB := readTotalMemMB(); totalMB > 0 {
		memPct := settings.MemoryBudgetPct
		capacityMB := totalMB * int64(memPct) / 100
		s.executor.MemGate().SetCapacity(capacityMB)
		// About states a ceiling only where one was resolved. A hand-built startup.Config leaves the
		// percentage at 0, and publishing "0 % of this machine's RAM" would print a figure no operator
		// chose — and one that differs on every host.
		if memPct > 0 {
			cfgStore.SetMemoryBudget(capacityMB, totalMB, memPct)
		}
		memSup := kanbanexec.NewMemorySupervisor(store, s.executor.MemGate(), s.sandboxMgr, s.executor,
			kanbanexec.DefaultMemSupervisorInterval,
			// The stored preference and the terminal hold; see `kanbanexec.SandboxReclaim()`.
			kanbanexec.SandboxReclaim{
				Enabled: cfgStore.ReclaimIdleSandbox,
				Holds:   s.terminalMgr.HasSession,
			})
		if err := s.register(stageMemorySupervisor, "memory supervisor", memSup.Stop); err != nil {
			return nil, err
		}
		memSup.Start()
		logging.For(logging.Startup).Infof("memory supervisor: gate capacity %d MB (%d%% of %d MB total, %s)",
			capacityMB, memPct, totalMB, startup.EnvMemoryBudgetPct)
	}
	// A build belongs to no task, so the supervisor that charges live containers never sees one; it books its
	// container's limit through this same gate. A gate with capacity 0 grants immediately, which is the disabled
	// case.
	memGate := s.executor.MemGate()
	sandbox.SetMemoryAdmission(func(ctx context.Context, amountMB int64, waiting func()) (func(), error) {
		if err := memGate.AcquireNoticed(ctx, amountMB, waiting); err != nil {
			return nil, err
		}
		return func() { memGate.Release(amountMB) }, nil
	})
	s.terminalMgr.SetAgentRegistry(agentRegistry)

	s.taskHandler = api.NewTaskHandler(api.TaskDeps{
		Store:       store,
		BoardStream: s.appStreamMgr,
		ConfigStore: cfgStore,
		TerminalMgr: s.terminalMgr,
		Executor:    s.executor,
		WorktreeMgr: worktreeMgr,
		CommitQueue: commitQueue,
		SandboxMgr:  s.sandboxMgr,
	})
	s.projectHandler = api.NewProjectHandler(api.ProjectDeps{
		Store:       store,
		ConfigStore: cfgStore,
		WorktreeMgr: worktreeMgr,
		TerminalMgr: s.terminalMgr,
		SandboxMgr:  s.sandboxMgr,
		Executor:    s.executor,
		Tasks:       s.taskHandler,
		HostRoot:    s.hostRoot,
		DangerZone:  sandbox.DangerZone(settings.DangerZone),
		Secrets:     s.projectSecrets,
		// The same operator decision the executor carries: the button fetches over one address screen.
		SubmoduleFetch: git.SubmoduleFetch{AllowPrivateHosts: settings.AllowPrivateSubmoduleHosts},
	})
	s.gitHandler = api.NewGitHandler(store, s.executor.WorktreeMgr())
	s.gitHandler.SetWorktreeMutex(s.lockWorktree)

	// Extensions are entirely registry-driven — there is no built-in bootstrap step.
	s.extHandler = extensions.NewExtensionHandler(s.extStore, s.extSandboxMgr, extRegistry, extCfg)
	extLSPRegistry := lsp.NewExtensionRegistry(s.extStore)
	s.lspHandler = lsp.NewLSPHandler(extLSPRegistry, s.extLSPMgr)
	if err := s.register(stageLSPHandler, "lsp handler", s.lspHandler.Close); err != nil {
		return nil, err
	}
	// The LSP workspace becomes the bind-mount source of the language server's container, so it
	// answers to the same jail as every other host path the server opens. See lspWorkspaceAllowed.
	s.lspHandler.SetWorkspaceValidator(s.lspWorkspaceAllowed)
	s.extHandler.SetOnExtensionChanged(func() {
		agentRegistry.Reload()
		refreshLLMAdapters()
		// Enabling or disabling a pack is a language change; the prompts follow it live,
		// the same as the UI's catalog does on the same broadcast.
		s.refreshPromptLocale()
		s.appStreamMgr.BroadcastExtensionChange()
	})
	// The load path reads a repository from the project table and a task's uncommitted bytes from the
	// worktree layout; nothing about a development extension reaches the server through a path in a
	// request.
	s.extHandler.SetAuthoringBundle(authoring)
	s.scaffoldHandler = api.NewExtensionScaffoldHandler(api.ExtensionScaffoldDeps{
		Store:       store,
		Projects:    s.projectHandler,
		Tasks:       s.taskHandler,
		Extensions:  s.extHandler,
		ConfigStore: s.configStore,
	})
	s.extHandler.SetDevSources(devSources{store: store, worktrees: worktreeMgr})
	s.taskHandler.SetDevStagingPrune(s.extHandler.PruneDevStaging)
	// Deleting a development project removes its rows; the extensions package decides what a row may take.
	s.projectHandler.SetDevCleanup(s.extHandler.DeleteDevRows)
	s.extHandler.SetOnImageUpdated(func(extID string) {
		s.lspHandler.BroadcastLSPReset()
	})
	s.gitHandler.SetProjectMutex(s.lockProject)
	// On-demand file fetches read through the watcher's diff cache.
	s.appStreamMgr.SetDiffCacheUpdate(s.gitHandler.UpdateDiffCache)
	// A diff computed out of the middle of a worktree rewrite describes half of it.
	s.appStreamMgr.SetWorktreeBusy(s.executor.WorktreeHeld)

	dryRun := settings.GCDryRun
	if removed, err := s.executor.WorktreeMgr().GarbageCollect(dryRun); err != nil {
		logging.For(logging.Worktree).Warnf("startup error: %v", err)
	} else if removed > 0 {
		logging.For(logging.Worktree).Infof("startup: %d orphaned worktrees cleaned", removed)
	}

	if err := store.ClearStaleTitleGenerating(); err != nil {
		logging.For(logging.Generate).Warnf("startup: failed to clear stale flags: %v", err)
	}
	// The rename a crash cut short, for the same reason the two flags around it are cleared here.
	s.executor.SweepBranchNames()
	if err := store.ClearStaleSummarizing(); err != nil {
		logging.For(logging.Summarize).Warnf("startup: failed to clear stale flags: %v", err)
	}

	s.setupRoutes()

	return s, nil
}

// refreshPromptLocale derives the prompt language from the enabled i18n pack and installs it as the
// template overlay, at startup and on every extension change (docs/i18n.md). A list that cannot be read
// leaves the current language in place rather than resetting to English.
func (s *Server) refreshPromptLocale() {
	ov, err := extensions.ActivePromptOverlay(s.extStore, s.extensionsDir)
	if err != nil {
		logging.For(logging.Prompts).Infof("cannot read the active pack: %v — keeping the current prompt language", err)
		return
	}
	prompts.SetOverlay(ov.Dir, ov.Locale)
	switch {
	case ov.Locale == "":
		logging.For(logging.Prompts).Infof("locale=en (no translation pack enabled)")
	case ov.Dir == "":
		logging.For(logging.Prompts).Infof("locale=%s (pack ships no prompt templates — core's English prompt renders)", ov.Locale)
	default:
		logging.For(logging.Prompts).Infof("locale=%s templates=%s", ov.Locale, ov.Dir)
	}
}

func (s *Server) handleFetchModels(w http.ResponseWriter, r *http.Request) {

	var req config.FetchModelsRequest
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	if req.LlamaServerURL == "" {
		httputil.JSONError(w, http.StatusBadRequest, "llama_server_url is required")
		return
	}

	// The frozen list owns this probe; an agent URL stays open because the chat model selector reads its
	// models through this route.
	if err := s.configStore.ProviderAllowed(req.LlamaServerURL); err != nil {
		httputil.JSONError(w, http.StatusForbidden, err.Error())
		return
	}

	if types.IsAgentURL(req.LlamaServerURL) {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()

		agentName, ok := types.ParseAgentURL(req.LlamaServerURL)
		if !ok {
			httputil.JSONError(w, http.StatusBadRequest, "agent URL must name exactly one extension: "+req.LlamaServerURL)
			return
		}
		ext := s.agentRegistry.LookupByName(agentName)
		if ext == nil {
			httputil.JSONError(w, http.StatusNotFound, fmt.Sprintf("Agent %q not found", agentName))
			return
		}

		adapter, err := agent.LoadAdapter(ext)
		if err != nil {
			httputil.Fault(w, "load agent adapter", err)
			return
		}
		defer adapter.Close()

		// Only enough config for the adapter's SubprocessConfig — no worktree, no sandbox.
		initCfg, _ := json.Marshal(map[string]any{
			"extension_name": ext.Name,
			"session_name":   "fetch-models-probe",
			"worktree_path":  os.TempDir(),
			"sandbox":        false,
			"config":         ext.Config,
		})
		if err := adapter.Init(ctx, initCfg); err != nil {
			httputil.Fault(w, "initialize agent adapter", err)
			return
		}

		agentModels := adapter.ListModels(ctx)
		var fetchedModels []config.FetchedModel
		for _, m := range agentModels {
			fetchedModels = append(fetchedModels, config.FetchedModel{
				Name:          m.Name,
				ContextWindow: m.ContextWindow,
			})
		}

		httputil.JSONResponse(w, http.StatusOK, config.FetchModelsResponse{Models: fetchedModels})
		return
	}

	req.APIKey = s.configStore.ResolveAPIKey(req.LlamaServerURL, req.APIKey)
	req.Interface = s.configStore.ProbeInterface(req.LlamaServerURL, req.Interface)
	result := s.configStore.FetchModels(req)
	httputil.JSONResponse(w, http.StatusOK, result)
}

func (s *Server) RedirectHTTPSMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only trust X-Forwarded-Proto when explicitly behind a trusted proxy.
		// Otherwise an attacker can set it to "https" to bypass the redirect.
		if requestIsHTTPS(r, s.settings.TrustProxy) {
			next.ServeHTTP(w, r)
			return
		}
		target := fmt.Sprintf("https://%s%s", r.Host, r.URL.RequestURI())
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})
}

// withNonce serves the application document with a request-specific CSP nonce; everything else
// passes through to the file server.
func (s *Server) withNonce(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isDocumentPath(r.URL.Path) {
			content, err := fs.ReadFile(s.assets, "index.html")
			if err != nil {
				http.Error(w, "failed to read index.html", http.StatusInternalServerError)
				return
			}

			nonce, ok := r.Context().Value(nonceKey).(string)
			if !ok || nonce == "" {
				// A constant nonce is a published CSP bypass.
				logging.For(logging.HTTP).Errorf("serving / refused: no CSP nonce (entropy source failed)")
				http.Error(w, "unable to serve application", http.StatusInternalServerError)
				return
			}

			updatedContent := strings.Replace(string(content), "nonce=\"{{.Nonce}}\"", fmt.Sprintf("nonce=\"%s\"", nonce), 1)

			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write([]byte(updatedContent))
			return
		}

		next.ServeHTTP(w, r)
	})
}

type Middleware func(http.Handler) http.Handler

// defaultSniffTimeout is how long a connection gets to send the byte that identifies
// it. Real clients send it immediately; it only bounds a peer that connected and went
// silent (lost first packet, cancelled preconnect, health check, scan).
const defaultSniffTimeout = 10 * time.Second

// readyQueue paces sniffed connections against net/http's accept loop. No client
// waits behind it: a connection lands in it only once it can be served.
const readyQueue = 8

// tlsRecordTypeHandshake is the first byte of a TLS record, which is how TLS is told
// apart from plain HTTP before a request line exists.
const tlsRecordTypeHandshake = 0x16

// hybridListener handles both TLS and plain HTTP on the same port.
type hybridListener struct {
	net.Listener
	stdTLSConfig *stdtls.Config
	// Zero means defaultSniffTimeout.
	sniffTimeout time.Duration
	drops        *sniffDropLogger

	ready chan net.Conn // connections whose protocol is known
	done  chan struct{} // closed once the listener is finished
	once  sync.Once
	mu    sync.Mutex
	last  error // why the accept loop stopped, if a real failure caused it
}

// Accept hands net/http a connection whose protocol is already known. The first byte decides TLS or
// plain HTTP, and net/http inspects only the type Accept returns, so that read cannot be deferred. It
// must not happen inside Accept: net/http accepts one connection at a time, so a peer that connects and
// sends nothing would stall every handshake queued behind it and read as a dead server.
func (l *hybridListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ready:
		return conn, nil
	case <-l.done:
		if err := l.stopErr(); err != nil {
			return nil, err
		}
		// net/http turns this into http.ErrServerClosed while shutting down.
		return nil, net.ErrClosed
	}
}

func (l *hybridListener) Close() error {
	err := l.Listener.Close()
	l.shutdown(err)
	return err
}

// acceptLoop is the only caller of the underlying Accept, and it never reads from a
// connection, so no client can block it.
func (l *hybridListener) acceptLoop() {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			// Listener gone (Close on shutdown, or a real failure): release Accept
			// with the reason, since nothing more can be accepted.
			l.shutdown(err)
			return
		}
		// One goroutine per accepted connection; it ends when the sniff answers or its deadline fires.
		go l.identify(conn)
	}
}

// identify reads the first byte under a deadline and queues the connection wrapped for
// the protocol it announced. A peer that stalled, hung up or reset is logged and closed
// here: it says nothing about the listener and must not reach net/http.
func (l *hybridListener) identify(raw net.Conn) {
	timeout := l.sniffTimeout
	if timeout <= 0 {
		timeout = defaultSniffTimeout
	}
	conn := raw
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		l.drops.note(conn.RemoteAddr(), err)
		conn.Close()
		return
	}

	buf := make([]byte, 1)
	if _, err := conn.Read(buf); err != nil {
		l.drops.note(conn.RemoteAddr(), err)
		conn.Close()
		return
	}
	// The deadline was for the sniff alone. net/http sets its own (ReadHeaderTimeout),
	// and a tls.Conn wrapping this socket would inherit the stale one.
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		l.drops.note(conn.RemoteAddr(), err)
		conn.Close()
		return
	}

	if buf[0] == tlsRecordTypeHandshake {
		conn = stdtls.Server(newPeekConn(conn, buf), l.stdTLSConfig)
	} else {
		conn = newPeekConn(conn, buf)
	}

	select {
	case l.ready <- conn:
	case <-l.done:
		conn.Close()
	}
}

// shutdown records why the listener stopped, releases Accept, and closes any queued
// connection nobody will serve. The first reason wins, so Close cannot mask a failure.
func (l *hybridListener) shutdown(reason error) {
	l.mu.Lock()
	if l.last == nil {
		l.last = reason
	}
	l.mu.Unlock()

	l.once.Do(func() {
		close(l.done)
		for {
			select {
			case conn := <-l.ready:
				conn.Close()
			default:
				return
			}
		}
	})
}

// stopErr returns why the accept loop stopped, if a real failure caused it.
func (l *hybridListener) stopErr() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last
}

// sniffLogInterval is how often one host may be reported for dropped connections;
// a scanner or a device retrying on a dead network drops one per attempt.
const sniffLogInterval = time.Minute

// maxSniffHosts bounds the rate-limit map. Past it, a new host is not logged.
const maxSniffHosts = 256

// sniffDropLogger rate-limits drop logging per remote host.
type sniffDropLogger struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (l *sniffDropLogger) note(addr net.Addr, cause error) {
	if l == nil || addr == nil || !l.allowed(addr) {
		return
	}
	logging.For(logging.Startup).Infof("dropped connection from %s before its first byte: %v (further drops from this host are suppressed for %s)", addr, cause, sniffLogInterval)
}

func (l *sniffDropLogger) allowed(addr net.Addr) bool {
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		host = addr.String()
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	if at, ok := l.last[host]; ok && time.Since(at) < sniffLogInterval {
		return false
	}
	if _, ok := l.last[host]; !ok && len(l.last) >= maxSniffHosts {
		return false
	}
	l.last[host] = time.Now()
	return true
}

type peekConn struct {
	net.Conn
	buf []byte
	pos int
}

func newPeekConn(conn net.Conn, buf []byte) *peekConn {
	return &peekConn{Conn: conn, buf: buf}
}

func (p *peekConn) Read(b []byte) (n int, err error) {
	if p.pos < len(p.buf) {
		n = copy(b, p.buf[p.pos:])
		p.pos += n
		return n, nil
	}
	return p.Conn.Read(b)
}

// addMiddleware wraps h in each middleware, the last entry innermost, so the first entry is the
// outermost handler a request meets.
func addMiddleware(h http.Handler, middleware ...Middleware) http.Handler {
	for _, m := range slices.Backward(middleware) {
		h = m(h)
	}

	return h
}

// middlewareChain is the middleware Serve installs, in order. It is a method so a test
// can drive the chain that runs: an entry missing here protects nothing.
func (s *Server) middlewareChain(h http.Handler) http.Handler {
	return addMiddleware(h,
		// Outermost: every request — including the /api/stream, /api/lsp and
		// terminal WebSocket upgrades and the HTTPS redirect — is origin-checked
		// before it reaches a route.
		s.HostPinMiddleware,
		s.RedirectHTTPSMiddleware,
		PanicRecoveryMiddleware,
		s.StatusLogMiddleware,
		// Before anything that reads a body. The cap is the widest body any route may legitimately carry, so
		// a message with four attached images is not refused on its way in.
		MaxBodyMiddleware(httputil.MessageBodyLimit()),
		NonceMiddleware,
		s.CORSMiddleware,
		// Before CSRF and the session: a bearer credential carries no cookie to forge, and its
		// absence must leave the cookie path untouched.
		s.APITokenMiddleware,
		s.CSRFMiddleware,
		s.SessionMiddleware,
		CompressMiddleware,
	)
}

// localCAvailable answers whether this server has its own CA to hand out — the one question behind the
// download route and the login gate's pairing notice. The `/api/config` row is set from it once, when the
// server is built, because a certificate the operator brought has no CA this server can advertise.
func (s *Server) localCAvailable() bool {
	return s.tlsConfig.CAFile != ""
}

// tlsConfigToStd is the one place the served pair becomes a listener configuration, and it fails
// closed: a pair that will not load ends Serve.
func (s *Server) tlsConfigToStd() (*stdtls.Config, error) {
	cert, err := stdtls.LoadX509KeyPair(s.tlsConfig.CertFile, s.tlsConfig.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("tls: %s and %s cannot serve: %w", s.tlsConfig.CertFile, s.tlsConfig.KeyFile, err)
	}
	return &stdtls.Config{Certificates: []stdtls.Certificate{cert}}, nil
}

// RepairExtensionFiles restores installed extensions whose files are gone, each from the commit its own
// record pins. A missing directory is not a disabled extension: it is an enabled one that runs nothing
// while the API still reports it installed.
func (s *Server) RepairExtensionFiles(ctx context.Context) {
	if _, _, err := s.extHandler.RepairMissingFiles(ctx); err != nil {
		logging.For(logging.Extensions).Warnf("repair: could not check installed extension files: %v", err)
	}
}

func (s *Server) Serve() error {
	// Before the port is bound and the pairing banner printed: a server that cannot complete a
	// handshake must not announce itself.
	stdTLS, err := s.tlsConfigToStd()
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr: s.addr,
		// Silences repeated "client does not trust the local CA" handshake noise;
		// see tls_error_log.go.
		ErrorLog:          httpErrorLog(s.tlsConfig.CAFile),
		Handler:           s.middlewareChain(s.router),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Echo the Host allowlist extras: a 421 through a reverse proxy is almost
	// always a missing entry here, so make the effective value visible at startup.
	if extra := s.effectiveAllowedHosts(); extra != "" {
		logging.For(logging.Host).Infof("accepting extra Host header values: %s", extra)
	}
	s.logHostRootPolicy()

	logging.For(logging.HTTP).Infof("Server starting on https://%s (TLS: %s, %s)", s.addr, s.tlsConfig.CertFile, s.tlsConfig.KeyFile)
	if s.tlsConfig.CAFile != "" {
		logging.For(logging.HTTP).Infof("TLS: import %s into a device's trust store to trust this certificate", s.tlsConfig.CAFile)
	}
	// Printed once the address the pairing URL names is the address this process is about to bind.
	s.pairAtBoot(s.base)
	l, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	return srv.Serve(newHybridListener(l, stdTLS, 0))
}

// logHostRootPolicy echoes the host-directory jail, otherwise invisible until it refuses something.
// A set-but-not-1 variable is already reported at boot by startup's warnings.
func (s *Server) logHostRootPolicy() {
	if s.hostRoot.Unrestricted() {
		logging.For(logging.Host).Warnf("%s=1: the file endpoints, project creation and clone may reach any host path",
			fsutil.AllowRootFSEnv)
		return
	}
	if s.hostRoot.HasUniversalRoot() {
		logging.For(logging.Host).Warnf("the host directory jail includes the filesystem root (roots: %s), which constrains nothing: "+
			"every host path is reachable without the widening variable", strings.Join(s.hostRoot.Roots(), ", "))
	}
}

// lspWorkspaceAllowed answers "may an LSP client open a language server at this directory?". The
// workspace string arrives in a browser message and becomes the `-v` source of the container, so it
// goes through fsutil.Contained rather than a prefix comparison: a symlink planted in a worktree a task
// can write to resolves against the host, and a lexical check reads straight through it.
func (s *Server) lspWorkspaceAllowed(workspace string) bool {
	cfg, err := s.configStore.Config()
	if err != nil {
		return false
	}
	// Projects may live anywhere on the host; the workspace dir holds every project's task
	// worktrees, which is where an open file usually is.
	roots := []string{filepath.Clean(cfg.WorkspaceDir)}
	projects, err := s.store.ListProjects()
	if err != nil {
		return false
	}
	for _, p := range projects {
		roots = append(roots, filepath.Clean(p.Path))
	}
	_, err = fsutil.Contained(workspace, roots)
	return err == nil
}

func newHybridListener(l net.Listener, stdCfg *stdtls.Config, sniffTimeout time.Duration) *hybridListener {
	h := &hybridListener{
		Listener:     l,
		stdTLSConfig: stdCfg,
		sniffTimeout: sniffTimeout, // zero means defaultSniffTimeout
		drops:        &sniffDropLogger{},
		ready:        make(chan net.Conn, readyQueue),
		done:         make(chan struct{}),
	}
	// A sniff still running when the listener closes lingers for at most sniffTimeout
	// and costs one parked goroutine: closing done has already released Accept, Serve
	// and every queued connection, so there is nothing to wait for.
	go h.acceptLoop()
	return h
}

// The steps registered here are walked in order by (*Server).Shutdown in lifecycle.go.

// devSources answers where a development extension's bytes live: the repository is a project's stored
// path, and a task's uncommitted work is its worktree. Both come from rows this server wrote.
type devSources struct {
	store     *store.Store
	worktrees *git.WorktreeManager
}

func (d devSources) Project(id string) (*types.Project, error) { return d.store.Project(id) }
func (d devSources) ListProjects() ([]types.Project, error)    { return d.store.ListProjects() }
func (d devSources) Task(id string) (*types.Task, error)       { return d.store.TaskByID(id) }

func (d devSources) WorktreePath(taskID string) (string, error) {
	if d.worktrees == nil {
		return "", fmt.Errorf("this server has no worktree layout")
	}
	return d.worktrees.WorktreePath(taskID)
}
