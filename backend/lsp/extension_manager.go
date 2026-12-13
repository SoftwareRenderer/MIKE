package lsp

import (
	"bytes"
	"container/list"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mike/backend/extensions"
	"mike/backend/fsutil"
	"mike/backend/sandbox"
	"mike/backend/startup"
	"mike/backend/types"
	"mike/pkg/bridge"
	"mike/pkg/logging"
)

// errStaleClient marks a bridge connection that outlived its process. The handler drops the workspace
// entry when it sees this, so the next request reconnects. Match it with errors.Is: matching the text
// lets a reword disable the recovery.
var errStaleClient = errors.New("stale")

// ServerConfig holds the configuration for a single language server. The argv is not part of it:
// the manifest is the only source of what gets executed.
type ServerConfig struct {
	Command string // binary to execute (e.g., "gopls")
	// FileTypes is what the extension declares it serves, and what its server calls each one —
	// the source of the didOpen languageId.
	FileTypes          []extensions.LSPFileType
	Language           string         // routing language, e.g., "go", "typescript"
	InitParamsOverride map[string]any // merged into initialize params sent to server
	// ChatDiagnostics is the owning extension's post-edit diagnostics gate, read once here so a
	// caller that already looked this file up needs no second read of the extension store.
	ChatDiagnostics bool
}

// LanguageIDFor returns the per-file id for document notifications, not the routing language.
// tsserver keeps the first verdict it hears for a URI.
func (c *ServerConfig) LanguageIDFor(name string) string {
	if c == nil {
		return ""
	}
	return (&extensions.LSPConfig{Language: c.Language, FileTypes: c.FileTypes}).LanguageIDFor(name)
}

// lspStartTimeout bounds `lsp_start`. The bridge answers once the server is spawned, so this waits only
// on a dead bridge; a cold sandbox starts in under a second.
const lspStartTimeout = 8 * time.Second

// lspRequestTimeout bounds one LSP tool request. It derives from the caller's context, so stopping a task
// releases the worktree lock.
const lspRequestTimeout = 15 * time.Second

// lspSendTimeout bounds one bridge round trip. It derives from the caller's context, so the caller's
// deadline wins. It matches maxLSPRoundTrip and stays below the bridge agent's session-reply ceiling:
// a slow call ends here, where a timeout keeps the server, not at the agent, where the refusal reads
// as a dead connection.
const lspSendTimeout = 60 * time.Second

// lspInitReplyTimeout bounds the initialize response. A server that never initializes must not appear
// merely slow.
const lspInitReplyTimeout = 5 * time.Second

// LSPIdleTTL is how long a language server is kept after its last holder leaves. Killing it at the door
// makes the next file open repay the whole cold load, and the container's build cache cannot shorten it for
// a process that no longer exists. The container already survives this long
// (extensions.ExtensionStopGracePeriod); the connection is what has to survive with it.
const LSPIdleTTL = 15 * time.Minute

// ExtensionLSPManager holds the LSP connections running in extension sandboxes, which the extension
// system discovers.
type ExtensionLSPManager struct {
	extStore   *extensions.ExtensionStore
	extSandbox *extensions.ExtensionSandboxManager
	projects   projectPaths
	mu         sync.Mutex
	clients    map[string]*sandboxClient // workspaceKey → client state
	// serverCh receives messages from every LSP server. A send waits for room rather than dropping an
	// answer a waiting browser needs.
	serverCh chan ServerMessage
	// done closes at Close to stop blocked deliverToRouter calls.
	done      chan struct{}
	closeOnce sync.Once
	// subscribers receive a copy of every LSP server message, for filtered listening.
	subscribers []chan ServerMessage
	subMu       sync.Mutex
	// idleTTL is LSPIdleTTL, held here so a test can watch a connection retire.
	idleTTL time.Duration
	// docSyncBytes is the largest document one sync reads and hands to a language server, decided once
	// at startup. Zero is "not given", not "unlimited": docSyncLimit() falls to the default ceiling.
	docSyncBytes int64
}

// sandboxClient holds the state of one LSP connection inside a sandbox.
type sandboxClient struct {
	bridgeClient *bridge.Client
	workspace    string // host workspace path
	language     string
	extensionID  string
	// projectMounts maps host project paths to container mount paths (/mnt/<project-dirname>) for URI
	// translation.
	projectMounts map[string]string
	// initMu serializes the handshake. `initialized` and `initReply` are shared by all callers, so
	// the handshake happens once and its answer — the only one the server ever gives — outlives every
	// channel that registers on this connection.
	initMu      sync.Mutex
	initialized bool
	initReply   jsontext.Value
	// docs is what the connection remembers of the documents it synced, so an on-disk change can go out
	// as didChange; a language server watches nothing. It is bounded because the connection outlives
	// every document an editor opened in it.
	docs docCache
	// refs counts the holders (the editor WebSocket, a diagnostics pass). A tool call is not counted,
	// because a tool call must not pin a server forever.
	refs int
	// idle is the retirement armed when the last holder leaves, or when a connection is published with
	// none; a holder coming back stops it. Guarded by the manager's mutex, which its callback takes like
	// any other caller's.
	idle *time.Timer
	// dead is set when the server exits. The bridge connection outlives the server, so this flag stops
	// the manager from handing out a dead connection.
	dead atomic.Bool
	// extension is the record used for this connection; its manifest declares which file changes trigger
	// a project re-read. The dependency directory is not here: it is a container-level `-e` (see
	// extensions.DependencyMount), never a per-connection setting.
	extension *extensions.Extension
}

// usable reports whether requests can go through: the bridge and the server are both alive.
func (sc *sandboxClient) usable() bool {
	return sc != nil && sc.bridgeClient != nil && sc.bridgeClient.IsAlive() && !sc.dead.Load()
}

// newSandboxClient builds a sandboxClient with its caches ready. A new client has no holders.
func newSandboxClient(bridgeClient *bridge.Client, workspace, language, extensionID string, projectMounts map[string]string) *sandboxClient {
	return &sandboxClient{
		bridgeClient:  bridgeClient,
		workspace:     workspace,
		language:      language,
		extensionID:   extensionID,
		projectMounts: projectMounts,
	}
}

// containerDeathError explains a language server that never came up. An out-of-memory kill leaves the bridge
// with a closed connection and nothing else, so the container's own record is asked what happened, and the
// operator is told which extension to open in Settings. Any other end keeps the caller's wording: this
// reports the kernel's verdict, never a guess.
func (m *ExtensionLSPManager) containerDeathError(ctx context.Context, extID string) error {
	if m.extSandbox == nil || extID == "" {
		return nil
	}
	death, found := m.proveDeath(ctx, extID)
	if !found {
		return nil
	}
	logging.For(logging.LSP).Errorf("ext=%s container=%s ended before it could serve: exit=%d oom_killed=%v limit_mb=%d finished=%s",
		extID, death.ContainerName, death.ExitCode, death.OOMKilled, death.LimitMB, death.FinishedAt.Format(time.RFC3339))
	m.extSandbox.ForgetLiveness(extID)
	if !death.OOMKilled {
		return nil
	}
	name := death.ExtensionName
	if name == "" {
		name = "language server"
	}
	if death.LimitMB > 0 {
		return fmt.Errorf("the %s exceeded its memory limit. Raise it under Settings → Extensions", name)
	}
	return fmt.Errorf("the %s ran out of memory", name)
}

// deathProofBudget bounds how long a failed start waits for the container record to show an end. The kill
// lands there a moment after the bridge connection drops, and a single read can answer "still running" and
// leave the operator with the message this exists to replace. Past the budget the caller keeps its own
// wording.
const deathProofBudget = 2 * time.Second

func (m *ExtensionLSPManager) proveDeath(ctx context.Context, extID string) (extensions.ExtensionDeath, bool) {
	deadline := time.Now().Add(deathProofBudget)
	for {
		if death, found := m.extSandbox.DeathCause(extID); found {
			return death, true
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return extensions.ExtensionDeath{}, false
		}
		select {
		case <-ctx.Done():
			return extensions.ExtensionDeath{}, false
		case <-time.After(min(remaining, 200*time.Millisecond)):
		}
	}
}

// swapPrefix replaces a path's leading root and reports whether it was found.
func swapPrefix(path, from, to string) (string, bool) {
	if rest, ok := strings.CutPrefix(path, from); ok {
		return to + rest, true
	}
	return "", false
}

// translateURIs recursively rewrites file URIs between host and container paths.
func translateURIs(val any, workspacePath string, projectMounts map[string]string, toContainer bool) any {
	switch v := val.(type) {
	case string:
		if !strings.HasPrefix(v, "file://") {
			return v
		}
		path := strings.TrimPrefix(v, "file://")
		absWorkspace, _ := filepath.Abs(workspacePath)

		if toContainer {
			if out, ok := swapPrefix(path, absWorkspace, "/mnt/"+filepath.Base(absWorkspace)); ok {
				return "file://" + out
			}
			for host, container := range projectMounts {
				if out, ok := swapPrefix(path, host, container); ok {
					return "file://" + out
				}
			}
		} else {
			for host, container := range projectMounts {
				if out, ok := swapPrefix(path, container, host); ok {
					return "file://" + out
				}
			}
			if out, ok := swapPrefix(path, "/mnt/"+filepath.Base(absWorkspace), absWorkspace); ok {
				return "file://" + out
			}
		}
		return v
	case map[string]any:
		for k, val := range v {
			v[k] = translateURIs(val, workspacePath, projectMounts, toContainer)
		}
		return v
	case []any:
		for i, val := range v {
			v[i] = translateURIs(val, workspacePath, projectMounts, toContainer)
		}
		return v
	default:
		return v
	}
}

// translateURIsMsg translates the file URIs in a JSON message. It returns the message unchanged when
// the JSON is invalid, the marshal fails, or the bytes hold no `file://` — most frames hold none, and
// decoding them to rewrite nothing is not free on the router's one goroutine.
func translateURIsMsg(msg jsontext.Value, workspacePath string, projectMounts map[string]string, toContainer bool) jsontext.Value {
	if !bytes.Contains(msg, []byte("file://")) {
		return msg
	}
	var data any
	if err := json.Unmarshal(msg, &data); err != nil {
		return msg
	}
	translated := translateURIs(data, workspacePath, projectMounts, toContainer)
	if b, err := json.Marshal(translated); err == nil {
		return b
	}
	return msg
}

// translateURIsToContainer translates file URIs from host paths to container paths.
func translateURIsToContainer(msg jsontext.Value, workspacePath string, projectMounts map[string]string) jsontext.Value {
	return translateURIsMsg(msg, workspacePath, projectMounts, true)
}

// translateURIsToHost translates file URIs from container paths back to host paths.
func translateURIsToHost(msg jsontext.Value, workspacePath string, projectMounts map[string]string) jsontext.Value {
	return translateURIsMsg(msg, workspacePath, projectMounts, false)
}

// projectPaths lists the registered projects, whose paths bound what a language server may mount.
type projectPaths interface {
	ListProjects() ([]types.Project, error)
}

// NewExtensionLSPManager returns a manager with no connections and its message channel ready.
// docSyncBytes is the largest document one sync reads, from the resolved file limit; zero is "not
// given", not "unlimited", and takes the default ceiling so a hand-built manager is never unlimited.
func NewExtensionLSPManager(extStore *extensions.ExtensionStore, extSandbox *extensions.ExtensionSandboxManager, projects projectPaths, docSyncBytes int64) *ExtensionLSPManager {
	if docSyncBytes <= 0 {
		docSyncBytes = startup.DefaultFileSizeLimitBytes
	}
	return &ExtensionLSPManager{
		extStore:     extStore,
		extSandbox:   extSandbox,
		projects:     projects,
		clients:      make(map[string]*sandboxClient),
		serverCh:     make(chan ServerMessage, 256),
		done:         make(chan struct{}),
		subscribers:  make([]chan ServerMessage, 0),
		idleTTL:      LSPIdleTTL,
		docSyncBytes: docSyncBytes,
	}
}

// ServerMessage is one frame from a language server, stamped with the ProcessKey of the connection that
// produced it. The stamp is what lets a receiver scope a delivery: a frame that crossed to another
// goroutine without it can only be shown to everyone, and a publishDiagnostics body quotes source text.
type ServerMessage struct {
	WorkspaceKey string
	Msg          jsontext.Value
}

// deliverToRouter hands a message to the router, waiting for room. That is safe because the router never
// blocks on a browser.
func (m *ExtensionLSPManager) deliverToRouter(workspaceKey string, msg jsontext.Value) {
	select {
	case m.serverCh <- ServerMessage{WorkspaceKey: workspaceKey, Msg: msg}:
	case <-m.done:
	}
}

// SandboxMemory returns the memory usage of the sandbox running the language server for a workspace and
// file. It returns zero stats when nothing is running.
func (m *ExtensionLSPManager) SandboxMemory(workspacePath, filePath string) *types.LSPSandboxMemory {
	cfg := m.GetRegistry().Lookup(filePath)
	if cfg == nil {
		cfg = m.GetRegistry().Lookup(workspacePath)
	}
	if cfg == nil {
		return &types.LSPSandboxMemory{}
	}

	m.mu.Lock()
	sc, ok := m.clients[ProcessKey(workspacePath, cfg.Language)]
	extensionID := ""
	if ok {
		extensionID = sc.extensionID
	}
	m.mu.Unlock()

	if !ok {
		return &types.LSPSandboxMemory{}
	}
	out := types.LSPSandboxMemory{SandboxMemoryStats: *m.extSandbox.GetMemoryStats(extensionID)}
	// Once the container is gone the cgroup is gone with it, so the container record is asked how it ended.
	if death, found := m.extSandbox.DeathCause(extensionID); found {
		out.Ended = true
		out.OOMKilled = death.OOMKilled
		out.ExtensionName = death.ExtensionName
		if out.LimitMB == 0 && death.LimitMB > 0 {
			out.LimitMB = int64(death.LimitMB)
		}
	}
	return &out
}

// Close retires every connection, so no process or sandbox reference is left stranded.
func (m *ExtensionLSPManager) Close() {
	m.closeOnce.Do(func() { close(m.done) })
	m.mu.Lock()
	pending := make(map[string]*sandboxClient, len(m.clients))
	for key, sc := range m.clients {
		delete(m.clients, key)
		m.stopIdleLocked(sc)
		pending[key] = sc
	}
	m.mu.Unlock()

	for key, sc := range pending {
		m.closeConnection(key, sc)
	}
}

// GetRegistry returns the registry backed by this manager's extension store.
func (m *ExtensionLSPManager) GetRegistry() *ExtensionRegistry {
	return &ExtensionRegistry{extStore: m.extStore}
}

// GetOrCreate returns the connection and takes a reference; Release hands it back. The connection dies
// with the last holder.
func (m *ExtensionLSPManager) GetOrCreate(ctx context.Context, workspacePath, language string) (*LSPProcess, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	workspaceKey := ProcessKey(workspacePath, language)

	if m.liveClient(workspaceKey, true) != nil {
		return &LSPProcess{
			Workspace: workspacePath,
			Language:  language,
		}, nil
	}

	ext, err := m.lookupExtension(language)
	if err != nil {
		return nil, fmt.Errorf("no LSP extension for language %q: %w", language, err)
	}
	if _, err := m.startSession(ctx, ext, workspacePath, language, 1); err != nil {
		return nil, err
	}
	return &LSPProcess{
		Workspace: workspacePath,
		Language:  language,
	}, nil
}

// startSession gives a workspace its own server on a dedicated bridge, because a server has one root. A
// cold attach that loses the race joins the winner.
func (m *ExtensionLSPManager) startSession(ctx context.Context, ext *extensions.Extension, workspacePath, language string, refs int) (*sandboxClient, error) {
	workspaceKey := ProcessKey(workspacePath, language)
	lspConfig := ext.Manifest.Capabilities.GetLSP()
	if lspConfig == nil {
		return nil, fmt.Errorf("extension %s has no LSP config", ext.Name)
	}

	projectMounts := m.collectProjectMounts(workspacePath)
	if err := m.ensureSandbox(ext, workspacePath, projectMounts); err != nil {
		return nil, err
	}
	bridgeClient, err := m.extSandbox.StartSession(ext.ID)
	if err != nil {
		return nil, fmt.Errorf("start bridge session: %w", err)
	}
	// Until it is installed, this attempt owns a bridge it must close: otherwise its `podman exec` and its
	// language server are left with no holder that can reach them.
	adopted := false
	defer func() {
		if !adopted {
			m.extSandbox.ReleaseSession(ext.ID, bridgeClient)
		}
	}()

	client := newSandboxClient(bridgeClient, workspacePath, language, ext.ID, projectMounts)
	client.extension = ext
	client.refs = refs

	startCtx, cancelStart := context.WithTimeout(ctx, lspStartTimeout)
	defer cancelStart()
	// No environment of its own: the container it runs in already carries the extension's declared envs
	// and, when the person granted one, the dependency directory assignment.
	if err := bridgeClient.LSPStart(startCtx, lspConfig.Command, lspConfig.Args); err != nil {
		if notice := m.containerDeathError(ctx, ext.ID); notice != nil {
			return nil, notice
		}
		return nil, fmt.Errorf("start LSP server in sandbox: %w", err)
	}

	// This goroutine relays the session's frames from the server, with host paths put back.
	go m.forwardServerMessages(workspaceKey, client)

	if client.dead.Load() {
		// It died between starting and installing; installing it would leave every later caller with a
		// connection that only answers `lsp server died`.
		if notice := m.containerDeathError(ctx, client.extensionID); notice != nil {
			return nil, notice
		}
		return nil, fmt.Errorf("start LSP server in sandbox: the language server exited before it was put to work")
	}
	stale, joined := m.installConnection(workspaceKey, client, refs)
	if joined != nil {
		logging.For(logging.LSP).Infof("workspace=%s lang=%s: another attach won the race, joining its connection", workspacePath, language)
		return joined, nil
	}
	adopted = true
	if stale != nil {
		// The displaced connection was unusable, and its own relay's retire matches on identity and
		// finds the key already taken over. Nothing else hands its bridge session — and the sandbox
		// reference that came with it — back.
		m.closeConnection(workspaceKey, stale)
	}

	logging.For(logging.LSP).Infof("started extension %s (lang=%s) in sandbox for workspace %s", ext.Name, language, workspacePath)
	return client, nil
}

// forwardServerMessages relays one connection's unsolicited server frames to the router with host
// paths put back. A request of the server's own is answered here, not handed to the browser: gopls
// blocks its workspace load on the answer to window/workDoneProgress/create, so a frame nobody answers
// leaves every editor of that workspace waiting. See serverRequestReply() and docs/lsp-transport.md
// invariant 10.
func (m *ExtensionLSPManager) forwardServerMessages(workspaceKey string, client *sandboxClient) {
	for notif := range client.bridgeClient.LSPNotificationCh() {
		translated := translateURIsToHost(notif, client.workspace, client.projectMounts)
		// answerServerRequest bounds its own write; the loop has no caller context to derive from.
		if m.answerServerRequest(context.Background(), client, translated) {
			continue
		}
		if !serverMessageInWorkspace(translated, client) {
			continue
		}
		m.deliverToRouter(workspaceKey, translated)
		m.broadcastToSubscribers(workspaceKey, translated)
	}
	// The channel closes only when this connection's language server is gone, so the connection is
	// retired rather than left in the map looking alive. retire() matches on identity, so a losing
	// racer whose own bridge closed is a no-op here.
	client.dead.Store(true)
	m.retire(workspaceKey, client)
}

// serverMessageInWorkspace reports whether a server message may reach this connection's handlers. Only
// publishDiagnostics is filtered: gopls publishes for files it has open, so a frame naming a document
// outside these roots is a late publish racing a workspace switch, and the router fan-out it would buy
// serves nobody. Anything the shape here cannot read is delivered.
func serverMessageInWorkspace(msg jsontext.Value, client *sandboxClient) bool {
	var p struct {
		Method string `json:"method"`
		Params struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		} `json:"params"`
	}
	if err := json.Unmarshal(msg, &p); err != nil || p.Method != "textDocument/publishDiagnostics" || p.Params.TextDocument.URI == "" {
		return true
	}
	if strings.HasPrefix(p.Params.TextDocument.URI, "file://"+client.workspace) {
		return true
	}
	for mount := range client.projectMounts {
		if strings.HasPrefix(p.Params.TextDocument.URI, "file://"+mount) {
			return true
		}
	}
	return false
}

// liveClient returns the usable connection or nil, and retires an unusable one at once. hold takes a
// reference so the connection is not retired during use.
func (m *ExtensionLSPManager) liveClient(workspaceKey string, hold bool) *sandboxClient {
	m.mu.Lock()
	sc := m.clients[workspaceKey]
	usable := sc.usable()
	if usable && hold {
		sc.refs++
		m.stopIdleLocked(sc)
	}
	m.mu.Unlock()
	if usable {
		return sc
	}
	if sc != nil {
		logging.For(logging.LSP).Infof("workspace=%s: connection is dead, reconnecting", workspaceKey)
		m.retire(workspaceKey, sc)
	}
	return nil
}

// installConnection publishes a fresh connection under its key. It joins — rather than replaces — a
// connection that is still usable, holding it only if this caller can hand the reference back: a tool
// call that never releases one would pin the connection and the sandbox forever. An unusable incumbent
// is returned as stale: its own relay's retire matches on identity, finds the key taken over, and
// releases nothing, so the caller must hand the displaced connection back.
func (m *ExtensionLSPManager) installConnection(workspaceKey string, client *sandboxClient, refs int) (stale, joined *sandboxClient) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing := m.clients[workspaceKey]
	if existing != nil && existing.usable() {
		if refs > 0 {
			existing.refs++
		}
		return nil, existing
	}
	m.clients[workspaceKey] = client
	if refs == 0 {
		// A connection published with no holder has no Release coming to arm its retirement, so its own
		// emptiness arms it. liveClient() cancels it when a holder arrives.
		m.armIdleLocked(workspaceKey, client)
	}
	return existing, nil
}

// retire drops an unusable connection and releases its sandbox reference. Every deletion goes through
// here, so no container leaks.
func (m *ExtensionLSPManager) retire(workspaceKey string, sc *sandboxClient) {
	if sc == nil {
		// Nothing to retire. The test below compares identity, so a nil would match the live connection
		// at this key, delete it, and hand back a reference the manager never held.
		return
	}
	m.mu.Lock()
	if m.clients[workspaceKey] != sc {
		m.mu.Unlock()
		return
	}
	delete(m.clients, workspaceKey)
	m.stopIdleLocked(sc)
	m.mu.Unlock()

	m.closeConnection(workspaceKey, sc)
}

// closeConnection ends one connection and hands back its sandbox reference without consulting the map, so
// it also works for an already-unregistered connection. See the orphan rule in
// ExtensionSandboxManager.ReleaseSession().
func (m *ExtensionLSPManager) closeConnection(workspaceKey string, sc *sandboxClient) {
	if m.extSandbox == nil || !m.extSandbox.ReleaseSession(sc.extensionID, sc.bridgeClient) {
		logging.For(logging.LSP).Infof("retired dead connection for %s (its sandbox is already gone)", workspaceKey)
		return
	}
	logging.For(logging.LSP).Infof("retired connection for %s and handed back sandbox %s", workspaceKey, sc.extensionID)
}

// reloadNeeded reports whether a changed file means the language server has to re-read the project. A
// declared entry matches itself (`go.mod`) or any file of that name below the workspace
// (`internal/foo/go.mod`), because a nested module changing is the same event for the server, and because
// a server watches nothing: it only learns what it is told.
func reloadNeeded(reloadFiles []string, changed string) bool {
	if len(reloadFiles) == 0 {
		return false
	}
	changed = filepath.Clean(strings.TrimSpace(changed))
	if changed == "" || changed == "." {
		return false
	}
	base := filepath.Base(changed)
	for _, declared := range reloadFiles {
		declared = filepath.Clean(strings.TrimSpace(declared))
		if declared == "." || declared == "" {
			continue
		}
		if changed == declared || base == filepath.Base(declared) {
			return true
		}
	}
	return false
}

// FilesChanged ends the workspace's LSP connection when a turn changed a file listed in reload_files.
func (m *ExtensionLSPManager) FilesChanged(workspacePath string, changed []string) bool {
	if len(changed) == 0 {
		return false
	}
	type victim struct {
		key string
		sc  *sandboxClient
	}
	var targets []victim
	m.mu.Lock()
	for key, sc := range m.clients {
		if sc.workspace != workspacePath || sc.extension == nil {
			continue
		}
		for _, f := range changed {
			if reloadNeeded(sc.extension.SandboxConfig.ReloadFiles, f) {
				targets = append(targets, victim{key, sc})
				break
			}
		}
	}
	m.mu.Unlock()

	for _, v := range targets {
		// Marked dead first: a holder still attached (the editor's WebSocket) must find the connection
		// unusable and re-attach, rather than write into a bridge on its way out.
		v.sc.dead.Store(true)
		m.retire(v.key, v.sc)
		logging.For(logging.LSP).Infof("recycled the language server for workspace=%s lang=%s (re-reads the project)", v.sc.workspace, v.sc.language)
	}
	return len(targets) > 0
}

// Release hands back one holder's reference. The last one out does not kill the server: the connection is
// kept for LSPIdleTTL so the next file open takes the server that already loaded the project, and retires
// itself if nobody comes back. GetOrCreate() within the TTL cancels the retirement.
func (m *ExtensionLSPManager) Release(workspacePath, language string) {
	workspaceKey := ProcessKey(workspacePath, language)

	m.mu.Lock()
	sc, ok := m.clients[workspaceKey]
	if !ok {
		m.mu.Unlock()
		return
	}
	if sc.refs > 1 {
		sc.refs--
		m.mu.Unlock()
		logging.For(logging.LSP).Infof("released one holder of workspace=%s lang=%s (%d still using it)", workspacePath, language, sc.refs)
		return
	}
	m.armIdleLocked(workspaceKey, sc)
	m.mu.Unlock()
	logging.For(logging.LSP).Infof("released the last holder of workspace=%s lang=%s (kept for %v)", workspacePath, language, m.idleTTLOrDefault())
}

// idleTTLOrDefault is the hold applied when the last holder leaves. A manager built without the
// constructor (a test) gets the production hold rather than an instant retirement.
func (m *ExtensionLSPManager) idleTTLOrDefault() time.Duration {
	if m.idleTTL > 0 {
		return m.idleTTL
	}
	return LSPIdleTTL
}

// armIdleLocked retires the connection when nobody has come back for it. Called with m.mu held; the timer's
// callback takes m.mu like any other caller's, so no lock is held across it.
func (m *ExtensionLSPManager) armIdleLocked(workspaceKey string, sc *sandboxClient) {
	m.stopIdleLocked(sc)
	sc.idle = time.AfterFunc(m.idleTTLOrDefault(), func() {
		m.mu.Lock()
		if m.clients[workspaceKey] != sc || sc.refs > 0 {
			// A holder came back, or another connection took this key.
			m.mu.Unlock()
			return
		}
		sc.idle = nil
		m.mu.Unlock()
		m.retire(workspaceKey, sc)
		logging.For(logging.LSP).Infof("retired the idle language server for workspace=%s lang=%s", sc.workspace, sc.language)
	})
}

// stopIdleLocked cancels a pending retirement. Called with m.mu held.
func (m *ExtensionLSPManager) stopIdleLocked(sc *sandboxClient) {
	if sc.idle == nil {
		return
	}
	sc.idle.Stop()
	sc.idle = nil
}

// ensureSandbox makes sure the extension's container exists with the mounts this workspace needs,
// recreating it when the mount set changed. It hands out no connection: consumers get their own from
// ExtensionSandboxManager.StartSession().
//
// A recreation costs more than a container: the language server's build cache lives in that container
// (GOCACHE and XDG_CACHE_HOME are container paths, never a host bind), so a needless recreation repays the
// whole cold load the idle hold exists to avoid. Hence the comparison against the exact set a create records.
func (m *ExtensionLSPManager) ensureSandbox(ext *extensions.Extension, workspacePath string, projectMounts map[string]string) error {
	// The mounts a create would use are built first, so an existing sandbox can be compared against them.
	wsContainer := containerWorkspacePath(workspacePath, projectMounts)
	createMounts, compareMounts, compareEnvs := m.sandboxMountPlan(ext, workspacePath, projectMounts, wsContainer)
	if m.extSandbox.IsRunning(ext.ID) {
		// The reason comes back because three causes share this one decision: the project set, the
		// mounts, and the extension's envs.
		if ok, why := m.extSandbox.MountsCompatible(ext.ID, projectMounts, compareMounts, compareEnvs); ok {
			logging.For(logging.LSP).Infof("reusing existing sandbox for extension %s", ext.ID)
			return nil
		} else {
			logging.For(logging.LSP).Infof("sandbox %s: %s — recreating", ext.ID, why)
			_ = m.extSandbox.Stop(ext.ID)
		}
		_ = m.extSandbox.Stop(ext.ID)
	}

	// The record is shared, so the computed mounts go onto a copy.
	logging.For(logging.LSP).Infof("creating sandbox for extension %s", ext.ID)
	extCopy := *ext
	extCopy.SandboxConfig.Mounts = createMounts
	if _, err := m.extSandbox.Create(&extCopy, projectMounts); err != nil {
		return fmt.Errorf("create extension sandbox: %w", err)
	}
	return nil
}

// sandboxMountPlan returns the two mount lists this workspace implies. They are two because Create
// appends the granted dependency directory itself: passing it in the create list would record it twice, a
// snapshot no comparison can ever match, and the sandbox would restart on every file the person opens.
//
//   - createMounts: what the container is created with, without the dependency directory.
//   - compareMounts/compareEnvs: the snapshot to compare against, with what Create will have recorded.
func (m *ExtensionLSPManager) sandboxMountPlan(ext *extensions.Extension, workspacePath string, projectMounts map[string]string, wsContainer string) (createMounts, compareMounts []types.SandboxMount, compareEnvs []types.SandboxEnv) {
	createMounts = resolveWorkspaceMounts(ext.SandboxConfig.Mounts, workspacePath, projectMounts)
	compareEnvs = ext.SandboxConfig.Envs

	// What a create would bind for the granted dependency directory, asked of the same derivation the
	// create uses, so the two can never disagree about what exists.
	var bind extensions.DependencyMount
	if m.extSandbox != nil {
		bind = m.extSandbox.DesiredDependencyMount(ext)
	}
	var reserved []types.SandboxMount
	if bind.OK {
		reserved = append(reserved, bind.Mount)
	} else if bind.Reason != "" {
		logging.For(logging.LSP).Infof("ext=%s no dependency directory will be bound: %s", ext.ID, bind.Reason)
	}

	// A borrowed project mount that wants the dependency directory's container path gives way: core's
	// mount is the declared one and cannot be moved.
	createMounts = append(createMounts, m.adaptProjectMounts(workspacePath, wsContainer, reserved)...)

	compareMounts = createMounts
	if bind.OK {
		compareMounts = append(append([]types.SandboxMount(nil), createMounts...), bind.Mount)
		compareEnvs = append(append([]types.SandboxEnv(nil), ext.SandboxConfig.Envs...), bind.Env)
	}
	return createMounts, compareMounts, compareEnvs
}

// SendToServer sends a JSON-RPC message to the server and waits for the answer, translating file URIs
// host → container. The caller's deadline always wins over lspSendTimeout.
func (m *ExtensionLSPManager) SendToServer(ctx context.Context, process *LSPProcess, msg jsontext.Value) error {
	workspaceKey := ProcessKey(process.Workspace, process.Language)

	sc := m.liveClient(workspaceKey, false)
	if sc == nil {
		// Stale or dead. liveClient() has retired it, giving the sandbox reference back, and the caller
		// reconnects through GetOrCreate().
		return fmt.Errorf("sandbox client %w for workspace=%s lang=%s", errStaleClient, process.Workspace, process.Language)
	}

	translated := translateURIsToContainer(msg, sc.workspace, sc.projectMounts)

	sendCtx, cancel := context.WithTimeout(ctx, lspSendTimeout)
	defer cancel()

	response, err := sc.bridgeClient.LSPSend(sendCtx, translated)
	if err != nil {
		// A call its own context ended is a slow server or a caller that left, not a connection that
		// died: the load that request triggered stands, and retiring here would make the next request
		// repay it. Anything the context did not end — dead pipes, a wedged write, an agent-side
		// refusal — retires, and the next call reconnects with a fresh sandbox reference.
		if sendCtx.Err() == nil {
			m.retire(workspaceKey, sc)
		}
		return fmt.Errorf("send to LSP server: %w", err)
	}

	if len(response) == 0 {
		return nil
	}

	if m.answerServerRequest(ctx, sc, response) {
		return nil
	}

	response = translateURIsToHost(response, sc.workspace, sc.projectMounts)

	m.deliverToRouter(workspaceKey, response)
	m.broadcastToSubscribers(workspaceKey, response)

	return nil
}

// serverRequestMethods are the requests a language server makes of its client. Each is answered
// `result: null` and nothing is done with it: answering is what LSP asks of a client, and a server left
// waiting reports nothing at all.
var serverRequestMethods = map[string]bool{
	"window/workDoneProgress/create": true,
	"client/registerCapability":      true,
	"client/unregisterCapability":    true,
}

// serverRequestReply is the answer a frame from the server owes, and whether it is a request at all. A
// message with an id and a method is the server asking something of its client; an answer carries an id
// and no method, so the two cannot be confused.
func serverRequestReply(msg jsontext.Value) (jsontext.Value, bool) {
	var req struct {
		ID     *jsontext.Value `json:"id,omitzero"`
		Method string          `json:"method,omitempty"`
	}
	if err := json.Unmarshal(msg, &req); err != nil || req.ID == nil || !serverRequestMethods[req.Method] {
		return nil, false
	}
	reply, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"result":  nil,
	})
	if err != nil {
		return nil, false
	}
	return reply, true
}

// answerServerRequest replies to a request the language server itself sent, and reports whether the
// frame was one it answers. Every consumer of a server's output calls it, so a server request is
// never handed to a caller as the answer it was waiting for.
func (m *ExtensionLSPManager) answerServerRequest(ctx context.Context, sc *sandboxClient, msg jsontext.Value) bool {
	reply, ok := serverRequestReply(msg)
	if !ok {
		return false
	}
	writeCtx, cancel := context.WithTimeout(ctx, lspSendTimeout)
	defer cancel()
	if err := sc.bridgeClient.LSPWrite(writeCtx, reply); err != nil {
		logging.For(logging.LSP).Warnf("workspace=%s: the language server's request was not answered: %v",
			sc.workspace, err)
		return true
	}
	logging.For(logging.LSP).Debugf("workspace=%s: answered the language server's request", sc.workspace)
	return true
}

// ServerMessageCh returns a channel that receives messages from LSP servers, each stamped with the
// workspace that produced it.
func (m *ExtensionLSPManager) ServerMessageCh() <-chan ServerMessage {
	return m.serverCh
}

// Subscribe returns a channel that receives a copy of every server message; call Unsubscribe when done.
// It is bidirectional so Unsubscribe can close it.
func (m *ExtensionLSPManager) Subscribe() chan ServerMessage {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	ch := make(chan ServerMessage, 64)
	m.subscribers = append(m.subscribers, ch)
	return ch
}

// Unsubscribe removes a subscriber channel and closes it.
func (m *ExtensionLSPManager) Unsubscribe(ch chan ServerMessage) {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	for i, s := range m.subscribers {
		if s == ch {
			m.subscribers = append(m.subscribers[:i], m.subscribers[i+1:]...)
			close(ch)
			break
		}
	}
}

// broadcastToSubscribers sends a copy of the message to all subscribers.
func (m *ExtensionLSPManager) broadcastToSubscribers(workspaceKey string, msg jsontext.Value) {
	m.subMu.Lock()
	defer m.subMu.Unlock()
	for _, sub := range m.subscribers {
		select {
		case sub <- ServerMessage{WorkspaceKey: workspaceKey, Msg: msg}:
		default:
			// A slow subscriber loses frames; it never blocks the publisher.
		}
	}
}

// collectProjectMounts maps every registered project's host path to its container mount path
// (/mnt/<project-dirname>), so one extension sandbox can serve any project.
func (m *ExtensionLSPManager) collectProjectMounts(workspacePath string) map[string]string {
	mounts := make(map[string]string)
	if m.projects == nil {
		return mounts
	}
	projects, err := m.projects.ListProjects()
	if err != nil {
		logging.For(logging.LSP).Warnf("failed to list projects for mount setup: %v", err)
		return mounts
	}
	for _, p := range projects {
		absPath, err := filepath.Abs(p.Path)
		if err != nil {
			continue
		}
		mounts[absPath] = "/mnt/" + filepath.Base(absPath)
	}
	absWorkspace, err := filepath.Abs(workspacePath)
	if err == nil {
		if _, ok := mounts[absWorkspace]; !ok {
			mounts[absWorkspace] = "/mnt/" + filepath.Base(absWorkspace)
		}
	}
	return mounts
}

// findProjectForWorkspace returns the registered project that owns a workspace path, a worktree or the
// main project directory.
func (m *ExtensionLSPManager) findProjectForWorkspace(workspacePath string) (*types.Project, error) {
	if m.projects == nil {
		return nil, fmt.Errorf("no project store")
	}
	projects, err := m.projects.ListProjects()
	if err != nil {
		return nil, err
	}
	absWorkspace, err := filepath.Abs(workspacePath)
	if err != nil {
		return nil, err
	}
	// The longest matching project path prefix wins. The separator is part of the test:
	// /home/u/proj-evil is not inside the project at /home/u/proj, and attributing it there would apply
	// that project's sandbox configuration to a directory it does not own.
	var bestPath string
	var bestProject *types.Project
	for i := range projects {
		absPath, err := filepath.Abs(projects[i].Path)
		if err != nil {
			continue
		}
		if (absWorkspace == absPath || strings.HasPrefix(absWorkspace, absPath+string(filepath.Separator))) &&
			(bestProject == nil || len(absPath) > len(bestPath)) {
			bestPath = absPath
			bestProject = &projects[i]
		}
	}
	if bestProject == nil {
		return nil, fmt.Errorf("no project found for workspace %s", workspacePath)
	}
	return bestProject, nil
}

// adaptProjectMounts rewrites the project's Sandbox Configuration mounts for the LSP sandbox: a path
// under the task project root is remapped onto the LSP workspace path, a global path passes through,
// everything is forced read-only, and anything shadowing the dependency mount or the server's own state is
// dropped, because two -v specs on one container path make podman refuse the create.
func (m *ExtensionLSPManager) adaptProjectMounts(workspacePath, wsContainerPath string, reserved []types.SandboxMount) []types.SandboxMount {
	project, err := m.findProjectForWorkspace(workspacePath)
	if err != nil {
		logging.For(logging.LSP).Infof("adaptProjectMounts: %v", err)
		return nil
	}
	if len(project.SandboxMounts) == 0 {
		return nil
	}
	taskRoot := sandbox.MountPath(project.Name)
	var adapted []types.SandboxMount
	for _, mo := range project.SandboxMounts {
		cp := mo.ContainerPath
		// A path under the task's root means the same place under the LSP workspace.
		if after, ok := strings.CutPrefix(cp, taskRoot+"/"); ok {
			rel := after
			cp = filepath.Join(wsContainerPath, rel)
		}
		if shadowsToolState(cp) {
			logging.For(logging.LSP).Infof("not borrowing project mount %s -> %s: the language server needs to write there", mo.HostPath, cp)
			continue
		}
		if isReservedContainerPath(cp, reserved) {
			logging.For(logging.LSP).Infof("not borrowing project mount %s -> %s: core mounts the extension's dependency directory there", mo.HostPath, cp)
			continue
		}
		lspMount := types.SandboxMount{
			HostPath:      mo.HostPath,
			ContainerPath: cp,
			Mode:          "ro",
		}
		logging.For(logging.LSP).Debugf("adapted project mount: %s -> %s (ro)", lspMount.HostPath, lspMount.ContainerPath)
		adapted = append(adapted, lspMount)
	}
	return adapted
}

// LSPRequest makes a synchronous JSON-RPC request to the server that handles a file and returns the raw
// JSON answer. ctx bounds every step: a stopped task must not keep talking to the server.
func (m *ExtensionLSPManager) LSPRequest(ctx context.Context, workspacePath, filePath, method string, params any) (jsontext.Value, error) {
	ext, err := m.lookupExtensionByFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("no LSP extension for file %q: %w", filePath, err)
	}
	lspCfg := ext.Manifest.Capabilities.GetLSP()
	if lspCfg == nil {
		return nil, fmt.Errorf("extension %s has no LSP config", ext.Name)
	}
	language := lspCfg.Language

	// One ServerConfig for the whole call: it is the shape the diagnostics pass gets too, so the
	// handshake and the process key cannot disagree about which server a file belongs to.
	cfg := m.GetRegistry().toServerConfig(ext)
	if cfg == nil {
		return nil, fmt.Errorf("no server config for language %q", language)
	}

	// Attach to this workspace's connection, starting one if nothing holds it yet. A tool call takes no
	// reference: it has no lifetime to release one at, and holding one would keep every workspace's
	// server alive forever. The connection a tool call publishes is retired by its own emptiness — see
	// installConnection().
	workspaceKey := ProcessKey(workspacePath, language)
	sc := m.liveClient(workspaceKey, false)
	if sc == nil {
		var err error
		sc, err = m.startSession(ctx, ext, workspacePath, language, 0)
		if err != nil {
			return nil, fmt.Errorf("create sandbox: %w", err)
		}
	}

	// One handshake per connection, not per request: initialize costs about a second of server time
	// (gopls, cold start).
	if err := m.EnsureInitialized(ctx, workspacePath, cfg); err != nil {
		return nil, err
	}

	if paramsMap, ok := params.(map[string]any); ok {
		if td, ok := paramsMap["textDocument"].(map[string]any); ok {
			if uri, ok := td["uri"].(string); ok {
				if _, err := m.ensureDocSync(ctx, sc, uri, workspacePath, filePath, cfg); err != nil {
					logging.For(logging.LSP).Warnf("doc sync failed for %s: %v", filePath, err)
					// A desynced document is not a reason to refuse the request.
				}
			}
		}
	}

	reqID := int64(time.Now().UnixNano())
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      reqID,
		"method":  method,
		"params":  params,
	}
	reqBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	translated := translateURIsToContainer(reqBytes, sc.workspace, sc.projectMounts)
	reqCtx, cancel := context.WithTimeout(ctx, lspRequestTimeout)
	defer cancel()

	response, err := sc.bridgeClient.LSPSend(reqCtx, translated)
	if err != nil {
		// As in SendToServer(): a slow server keeps its connection, anything else hands its sandbox
		// reference back.
		if reqCtx.Err() == nil {
			m.retire(workspaceKey, sc)
		}
		return nil, fmt.Errorf("LSP request failed: %w", err)
	}
	if len(response) == 0 {
		return nil, fmt.Errorf("empty LSP response")
	}
	// The bridge hands back one frame, and a frame of the server's own choosing is not this call's
	// answer. It is answered rather than swallowed, then reported: the caller's answer is gone.
	if m.answerServerRequest(ctx, sc, response) {
		return nil, fmt.Errorf("%s: the language server sent a request of its own instead of answering; ask again", method)
	}

	return translateURIsToHost(response, sc.workspace, sc.projectMounts), nil
}

// EnsureInitialized performs the initialize handshake on an existing connection, at most once: the flag
// lives on the connection, which is what every holder shares and what costs real work to initialize.
//
// The caller hands in the ServerConfig it resolved, not a language string: `language` is optional in a
// manifest, while the config names the connection and carries the init-params.
func (m *ExtensionLSPManager) EnsureInitialized(ctx context.Context, workspacePath string, cfg *ServerConfig) error {
	if cfg == nil {
		return fmt.Errorf("no server config for workspace=%s", workspacePath)
	}
	language := cfg.Language
	sc := m.liveClient(ProcessKey(workspacePath, language), false)
	if sc == nil {
		return fmt.Errorf("no live LSP connection for workspace=%s lang=%s", workspacePath, language)
	}

	sc.initMu.Lock()
	defer sc.initMu.Unlock()
	if sc.initialized {
		return nil
	}
	if err := m.lspInitialize(ctx, sc, cfg); err != nil {
		if notice := m.containerDeathError(ctx, sc.extensionID); notice != nil {
			return notice
		}
		return fmt.Errorf("LSP initialize failed: %w", err)
	}
	sc.initialized = true
	return nil
}

// InitReply returns the initialize answer the workspace's live connection already gave, and whether it
// has given one. A language server answers one initialize ever and refuses the next, so whoever
// registers a workspace on an already-initialized connection replays this instead of forwarding.
func (m *ExtensionLSPManager) InitReply(workspacePath, language string) (jsontext.Value, bool) {
	sc := m.liveClient(ProcessKey(workspacePath, language), false)
	if sc == nil {
		return nil, false
	}
	sc.initMu.Lock()
	defer sc.initMu.Unlock()
	if !sc.initialized || len(sc.initReply) == 0 {
		return nil, false
	}
	return sc.initReply, true
}

// RecordInitReply adopts an initialize answer for the connection: it marks the handshake done, so the
// agent's tools skip their own, and caches the answer, so a channel registering later replays it rather
// than initializing the server a second time.
func (m *ExtensionLSPManager) RecordInitReply(workspacePath, language string, reply jsontext.Value) {
	if len(reply) == 0 {
		return
	}
	sc := m.liveClient(ProcessKey(workspacePath, language), false)
	if sc == nil {
		return
	}
	sc.initMu.Lock()
	defer sc.initMu.Unlock()
	sc.initialized = true
	sc.initReply = reply
}

// SyncDocument brings the server's copy of a document in line with the file on disk — didOpen, didChange,
// or nothing — because tsserver and gopls do not watch the filesystem and the agent edits behind their
// backs.
//
// It returns the URI the server was told about (the string publishDiagnostics will name) and whether
// anything was sent, which is how a caller knows no notification is coming.
func (m *ExtensionLSPManager) SyncDocument(ctx context.Context, workspacePath, filePath string, cfg *ServerConfig) (string, bool, error) {
	if cfg == nil {
		return "", false, fmt.Errorf("no server config for workspace=%s", workspacePath)
	}
	language := cfg.Language
	sc := m.liveClient(ProcessKey(workspacePath, language), false)
	if sc == nil {
		return "", false, fmt.Errorf("no LSP connection for workspace=%s lang=%s", workspacePath, language)
	}

	uri := "file://" + filepath.Join(workspacePath, filePath)
	synced, err := m.ensureDocSync(ctx, sc, uri, workspacePath, filePath, cfg)
	return uri, synced, err
}

// lspInitialize sends an initialize request to the LSP server and waits for the response.
func (m *ExtensionLSPManager) lspInitialize(ctx context.Context, sc *sandboxClient, cfg *ServerConfig) error {
	absWorkspace, _ := filepath.Abs(sc.workspace)
	initParams := map[string]any{
		"rootUri": "file://" + absWorkspace,
		"capabilities": map[string]any{
			"textDocument": map[string]any{
				"publishDiagnostics": map[string]any{
					"relatedInformation": true,
				},
				"hover": map[string]any{
					"contentFormat": []string{"markdown", "plaintext"},
				},
			},
			"workspace": map[string]any{
				"workspaceFolders": true,
			},
		},
		"workspaceFolders": []map[string]any{
			{"uri": "file://" + absWorkspace, "name": filepath.Base(absWorkspace)},
		},
	}
	maps.Copy(initParams, cfg.InitParamsOverride)

	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  initParams,
	}
	reqBytes, _ := json.Marshal(req)
	translated := translateURIsToContainer(reqBytes, sc.workspace, sc.projectMounts)

	ctxTimeout, cancel := context.WithTimeout(ctx, lspInitReplyTimeout)
	defer cancel()
	response, err := sc.bridgeClient.LSPSend(ctxTimeout, translated)
	if err != nil {
		return err
	}

	// LSPSend reports only a transport failure. A refusal of these parameters arrives as an ordinary
	// payload holding a JSON-RPC error, which would otherwise read as a completed handshake.
	var reply struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if len(response) > 0 && json.Unmarshal(response, &reply) == nil && reply.Error != nil {
		return fmt.Errorf("initialize rejected by %s (code %d): %s", cfg.Command, reply.Error.Code, reply.Error.Message)
	}
	// The answer belongs to the connection: the editor's channels replay it instead of asking the
	// server a second time. Callers hold initMu, which guards this field with `initialized`.
	sc.initReply = response

	notify := map[string]any{
		"jsonrpc": "2.0",
		"method":  "initialized",
		"params":  map[string]any{},
	}
	notifyBytes, _ := json.Marshal(notify)
	_ = sc.bridgeClient.LSPWrite(ctx, notifyBytes)

	return nil
}

// docSyncAction says what ensureDocSync must send to keep the server's document copy in sync with the
// on-disk file.
type docSyncAction struct {
	kind    string // "" (no sync), "open" (didOpen), or "change" (didChange)
	version int    // LSP document version to send (for open/change)
}

// decideDocSync is the pure sync decision: didOpen when the server has never seen the file, didChange when
// the on-disk content diverged, nothing otherwise.
func decideDocSync(opened bool, lastSent, onDisk string, lastVersion int) docSyncAction {
	if !opened {
		return docSyncAction{kind: "open", version: 1}
	}
	if lastSent != onDisk {
		return docSyncAction{kind: "change", version: lastVersion + 1}
	}
	return docSyncAction{}
}

// docSyncPath resolves the file a document sync is about to read against its workspace. filePath is a tool
// argument joined to the workspace, and the read is the server's own: hostGuard refuses the sandboxed
// task's, which leaves this one.
func docSyncPath(workspacePath, filePath string) (string, error) {
	return fsutil.Contained(filepath.Join(workspacePath, filePath), []string{workspacePath})
}

// readDocForSync reads the file docSyncPath() jailed, opened as the file that jail looked at. The reader
// is a language server inside the task's own container, so the bytes cross to whoever can plant the name.
func readDocForSync(workspacePath, filePath string, limit int64) (string, error) {
	absPath, err := docSyncPath(workspacePath, filePath)
	if err != nil {
		return "", err
	}
	f, info, err := fsutil.OpenChecked(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	content, err := readCapped(f, info.Size(), limit, filePath)
	if err != nil {
		return "", err
	}
	return string(content), nil
}

// readCapped reads a body whose length was learned before the read — OpenChecked's stat — into one buffer
// of that size plus the one byte that catches a source longer than it promised. io.ReadAll cannot do this:
// it doubles a buffer up from nothing, so the read costs 2.3x the bytes it returns. A body its own size
// already called too large is refused before a byte of it is read.
func readCapped(r io.Reader, size, limit int64, name string) ([]byte, error) {
	if size < 0 || size > limit {
		return nil, fmt.Errorf("%s is %d bytes, over the %d byte limit for one document sync", name, size, limit)
	}
	buf := make([]byte, size+1)
	n, err := io.ReadFull(r, buf)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return buf[:n], nil
	}
	if err != nil {
		return nil, err
	}
	// The promised bytes plus one arrived, so the file grew since its size was taken. Read on to the byte
	// past the ceiling, which is what the check below refuses on.
	rest, err := io.ReadAll(io.LimitReader(r, limit-int64(n)+1))
	if err != nil {
		return nil, err
	}
	body := append(buf[:n], rest...)
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s grew past the %d byte limit for one document sync", name, limit)
	}
	return body, nil
}

// What one connection remembers of the documents it synced, in bytes rather than in documents: an entry
// costs a whole file body, and the connection lives as long as the workspace's server, which is longer
// than any one document was open. An entry that goes is re-`didOpen`ed, never answered from stale text —
// decideDocSync reads an unknown URI as "never opened", so correctness does not depend on this cache.
const (
	maxSyncedDocBytes  int64 = 1 << 20
	maxSyncedDocsBytes int64 = 8 << 20
)

// docEntry is one document the connection last synced.
type docEntry struct {
	uri     string
	content string
	version int
}

// docCache is the text a connection last sent per URI, least recently synced at the front. The three
// facts about a URI — that it was opened, what was sent, at which version — are one entry, so an eviction
// cannot leave the maps disagreeing about a document.
type docCache struct {
	mu    sync.Mutex
	nodes map[string]*list.Element // URI → its node in order
	order *list.List               // *docEntry, front = least recently synced
	bytes int64
}

// synced answers what this connection last sent for a URI and whether it ever opened it, and marks the
// document most recently synced.
func (d *docCache) synced(uri string) (content string, version int, opened bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	elem, ok := d.nodes[uri]
	if !ok {
		return "", 0, false
	}
	d.order.MoveToBack(elem)
	entry := elem.Value.(*docEntry)
	return entry.content, entry.version, true
}

// remember records what was just sent for a URI, then evicts the least recently synced until the whole
// cache fits. A document over the single-document budget is not remembered at all: one file may not hold
// the cache hostage, and re-reading it costs the caller one stat.
func (d *docCache) remember(uri, content string, version int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.nodes == nil {
		d.nodes = make(map[string]*list.Element)
		d.order = list.New()
	}
	d.dropLocked(uri)
	if int64(len(content)) > maxSyncedDocBytes {
		return
	}
	d.nodes[uri] = d.order.PushBack(&docEntry{uri: uri, content: content, version: version})
	d.bytes += int64(len(content))
	for d.bytes > maxSyncedDocsBytes {
		oldest := d.order.Front()
		if oldest == nil {
			return
		}
		d.dropLocked(oldest.Value.(*docEntry).uri)
	}
}

// dropLocked removes one URI from the cache. The caller holds d.mu.
func (d *docCache) dropLocked(uri string) {
	elem, ok := d.nodes[uri]
	if !ok {
		return
	}
	d.bytes -= int64(len(elem.Value.(*docEntry).content))
	delete(d.nodes, uri)
	d.order.Remove(elem)
}

// ensureDocSync sends didOpen or didChange so the server never works from stale content, and reports
// whether it sent anything: a server that already holds this exact text will not republish it, so a caller
// waiting for a notification needs to know none is coming.
func (m *ExtensionLSPManager) ensureDocSync(ctx context.Context, sc *sandboxClient, uri, workspacePath, filePath string, cfg *ServerConfig) (bool, error) {
	content, err := readDocForSync(workspacePath, filePath, m.docSyncLimit())
	if err != nil {
		return false, fmt.Errorf("read file for doc sync: %w", err)
	}

	lastSent, lastVersion, opened := sc.docs.synced(uri)
	action := decideDocSync(opened, lastSent, content, lastVersion)
	switch action.kind {
	case "open":
		// The extension's per-file languageId, never the routing language.
		if err := m.lspDidOpen(ctx, sc, uri, cfg.LanguageIDFor(filePath), content, action.version); err != nil {
			return false, err
		}
	case "change":
		if err := m.lspDidChange(ctx, sc, uri, content, action.version); err != nil {
			return false, err
		}
	default:
		return false, nil
	}
	sc.docs.remember(uri, content, action.version)
	return true, nil
}

// docSyncLimit is the ceiling one document sync reads. A manager built without the constructor (a test)
// gets the default ceiling, never an unlimited read.
func (m *ExtensionLSPManager) docSyncLimit() int64 {
	if m.docSyncBytes > 0 {
		return m.docSyncBytes
	}
	return startup.DefaultFileSizeLimitBytes
}

// lspDidOpen sends a textDocument/didOpen notification. The declared languageId matters for tsserver,
// which turns it into a ScriptKind whose first answer sticks; other servers take the language from the
// file name.
func (m *ExtensionLSPManager) lspDidOpen(ctx context.Context, sc *sandboxClient, uri, language, content string, version int) error {
	notify := map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri":        uri,
				"languageId": language,
				"version":    version,
				"text":       content,
			},
		},
	}
	return m.lspNotify(ctx, sc, notify)
}

// lspDidChange sends a textDocument/didChange notification with full-text sync (no range). It carries no
// languageId: the document's language was fixed when it was opened, which is exactly why didOpen has to
// get it right.
func (m *ExtensionLSPManager) lspDidChange(ctx context.Context, sc *sandboxClient, uri, content string, version int) error {
	notify := map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didChange",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri":     uri,
				"version": version,
			},
			"contentChanges": []map[string]any{{"text": content}},
		},
	}
	return m.lspNotify(ctx, sc, notify)
}

// lspNotify marshals a JSON-RPC notification, translates its URIs to container paths, and sends it to the
// LSP server over the bridge.
func (m *ExtensionLSPManager) lspNotify(ctx context.Context, sc *sandboxClient, notify map[string]any) error {
	notifyBytes, _ := json.Marshal(notify)
	translated := translateURIsToContainer(notifyBytes, sc.workspace, sc.projectMounts)
	return sc.bridgeClient.LSPWrite(ctx, translated)
}

// firstEnabledLSP walks the enabled LSP extensions in store order and returns the first one pick answers
// true for, or nil when none does. It is the only place that reads the store to find a language server, so
// "enabled" and "declares an LSP capability" are decided once for every caller.
func firstEnabledLSP(extStore *extensions.ExtensionStore, pick func(*extensions.Extension, *extensions.LSPConfig) bool) (*extensions.Extension, error) {
	items, err := extStore.GetByType(extensions.ExtensionTypeLSP)
	if err != nil {
		return nil, err
	}
	for i := range items {
		ext := &items[i]
		if !ext.Enabled {
			continue
		}
		lspCfg := ext.Manifest.Capabilities.GetLSP()
		if lspCfg == nil {
			continue
		}
		if pick(ext, lspCfg) {
			return ext, nil
		}
	}
	return nil, nil
}

// lookupExtensionByFile returns the LSP extension that serves a file path.
func (m *ExtensionLSPManager) lookupExtensionByFile(filePath string) (*extensions.Extension, error) {
	ext, err := firstEnabledLSP(m.extStore, func(_ *extensions.Extension, lspCfg *extensions.LSPConfig) bool {
		// One matcher for every caller: the extension's own file-type declaration decides, and it also
		// answers the case of an extensionless file named after its language.
		return lspCfg.MatchesFile(filePath)
	})
	if err != nil {
		return nil, err
	}
	if ext == nil {
		return nil, fmt.Errorf("no enabled LSP extension found for file %q", filePath)
	}
	return ext, nil
}

// IsToolCallsEnabledForFile reports whether the LSP extension serving a file has tool calls enabled; false
// when no extension serves it.
func (m *ExtensionLSPManager) IsToolCallsEnabledForFile(filePath string) bool {
	ext, err := m.lookupExtensionByFile(filePath)
	if err != nil {
		return false
	}
	lspCfg := ext.Manifest.Capabilities.GetLSP()
	if lspCfg == nil {
		return false
	}
	return lspCfg.IsToolCallsEnabled()
}

// lookupExtension returns the LSP extension that answers for a language name.
func (m *ExtensionLSPManager) lookupExtension(language string) (*extensions.Extension, error) {
	ext, err := firstEnabledLSP(m.extStore, func(_ *extensions.Extension, lspCfg *extensions.LSPConfig) bool {
		if lspCfg.Language == language {
			return true
		}
		// A caller may name a file type instead ("ts", "javascriptreact"); both are answers the extension
		// declared, not strings this function knows.
		for _, ft := range lspCfg.FileTypes {
			if ft.LanguageID == language || ft.Extension == language {
				return true
			}
		}
		return false
	})
	if err != nil {
		return nil, err
	}
	if ext == nil {
		return nil, fmt.Errorf("no enabled LSP extension found for language %q", language)
	}
	return ext, nil
}

// ExtensionRegistry answers language server configuration from the installed extensions. It implements the
// lspRegistry interface the LSP handler uses.
type ExtensionRegistry struct {
	extStore *extensions.ExtensionStore
}

// NewExtensionRegistry returns a registry reading that extension store.
func NewExtensionRegistry(extStore *extensions.ExtensionStore) *ExtensionRegistry {
	return &ExtensionRegistry{extStore: extStore}
}

// Lookup returns the ServerConfig for a file path or a workspace, judged by the extension's own declared
// file pattern.
func (r *ExtensionRegistry) Lookup(fileOrPath string) *ServerConfig {
	ext, err := firstEnabledLSP(r.extStore, func(_ *extensions.Extension, lspCfg *extensions.LSPConfig) bool {
		// A workspace path with no suffix still resolves when its directory name names the language;
		// extensions.LSPConfig.fileTypeFor owns that rule and MatchesFile answers it.
		return lspCfg.MatchesFile(fileOrPath)
	})
	if err != nil || ext == nil {
		return nil
	}
	return r.toServerConfig(ext)
}

// HasAnyLSPToolCallsExtension reports whether any enabled LSP extension has tool calls enabled, which
// decides whether the agent gets LSP tools at all.
func (r *ExtensionRegistry) HasAnyLSPToolCallsExtension() bool {
	ext, err := firstEnabledLSP(r.extStore, func(_ *extensions.Extension, lspCfg *extensions.LSPConfig) bool {
		return lspCfg.IsToolCallsEnabled()
	})
	return err == nil && ext != nil
}

func (r *ExtensionRegistry) toServerConfig(ext *extensions.Extension) *ServerConfig {
	lspCfg := ext.Manifest.Capabilities.GetLSP()
	if lspCfg == nil {
		return nil
	}

	return &ServerConfig{
		Language:           lspCfg.Language,
		Command:            lspCfg.Command,
		FileTypes:          lspCfg.FileTypes,
		InitParamsOverride: lspCfg.InitParamsOverride,
		ChatDiagnostics:    lspCfg.IsChatDiagnosticsEnabled(),
	}
}
