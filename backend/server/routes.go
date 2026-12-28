package server

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"mike/backend/fsutil"
	"mike/pkg/logging"
)

func (s *Server) setupRoutes() {
	s.mux = http.NewServeMux()

	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/version", s.handleVersion)
	s.mux.HandleFunc("GET /manifest.webmanifest", s.handlePWAManifest)

	// Server release updates (docs/auto-update.md): what is known, a check on demand, then the two
	// separate clicks that change anything. Session + CSRF, and out of tokenScope: a bearer token must
	// not be able to replace this binary.
	s.mux.HandleFunc("GET /api/updates/status", s.handleUpdateStatus)
	s.mux.HandleFunc("POST /api/updates/check", s.handleUpdateCheck)
	s.mux.HandleFunc("POST /api/updates/prepare", s.handleUpdatePrepare)
	s.mux.HandleFunc("POST /api/updates/apply", s.handleUpdateApply)
	s.mux.HandleFunc("POST /api/updates/restart", s.handleUpdateRestart)
	// Rate limit every ceremony route (5/min per IP by default; MIKE_LOGIN_RATE_LIMIT can raise or lower
	// it, but cannot turn it off). A pairing code is the one secret here a person types, so it is the one a
	// script brute-forces, and these posts are where it would be typed.
	s.mux.Handle("POST /api/auth/passkey/register/begin", RateLimitMiddleware(s.loginLimiter, s.settings.TrustProxy, http.HandlerFunc(s.handlePasskeyRegisterBegin)))
	s.mux.Handle("POST /api/auth/passkey/register/finish", RateLimitMiddleware(s.loginLimiter, s.settings.TrustProxy, http.HandlerFunc(s.handlePasskeyRegisterFinish)))
	s.mux.Handle("POST /api/auth/passkey/assert/begin", RateLimitMiddleware(s.loginLimiter, s.settings.TrustProxy, http.HandlerFunc(s.handlePasskeyAssertBegin)))
	s.mux.Handle("POST /api/auth/passkey/assert/finish", RateLimitMiddleware(s.loginLimiter, s.settings.TrustProxy, http.HandlerFunc(s.handlePasskeyAssertFinish)))
	s.mux.HandleFunc("POST /api/auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("GET /api/auth/session", s.handleAuthSession)

	// Onboarding a second device from a browser that is already signed in: the code minted here is what
	// the new device types. Session-authed, CSRF-guarded and out of tokenScope, like /api/sessions — a
	// bearer token must not be able to hand out the right to register a passkey.
	s.mux.HandleFunc("POST /api/auth/pairing", s.handlePairingMint)
	s.mux.HandleFunc("DELETE /api/auth/pairing", s.handlePairingRevoke)
	s.mux.HandleFunc("GET /api/auth/passkeys", s.handlePasskeysList)
	s.mux.HandleFunc("PATCH /api/auth/passkeys/{id}", s.handlePasskeyRename)
	s.mux.HandleFunc("DELETE /api/auth/passkeys/{id}", s.handlePasskeyRevoke)

	// Session management, for the signed-in person: no public path exists, so SessionMiddleware auths
	// these and CSRFMiddleware guards the non-GET ones.
	s.mux.HandleFunc("GET /api/sessions", s.handleSessionsList)
	s.mux.HandleFunc("POST /api/sessions/revoke-others", s.handleSessionsRevokeOthers)
	s.mux.HandleFunc("DELETE /api/sessions/{id}", s.handleSessionRevoke)

	// API tokens for headless clients: same rule as the session routes — session-authed, CSRF on the
	// writes, never public, and never on tokenScope, so a token cannot mint or revoke a token.
	s.mux.HandleFunc("GET /api/tokens", s.handleAPITokensList)
	s.mux.HandleFunc("POST /api/tokens", s.handleAPITokenCreate)
	s.mux.HandleFunc("DELETE /api/tokens/{id}", s.handleAPITokenRevoke)

	// The local CA behind the server's default certificate, for Settings → About.
	s.mux.HandleFunc("GET /api/tls/ca", s.HandleTLSCA)

	s.mux.HandleFunc("POST /api/config/test-connection", s.configStore.HandleTestConnection)
	s.mux.HandleFunc("POST /api/config/fetch-models", s.handleFetchModels)
	s.mux.HandleFunc("GET /api/config", s.configStore.HandleConfig)
	s.mux.HandleFunc("PUT /api/config", s.configStore.HandleConfig)

	// Registered MCP servers (docs/mcp.md): the registry itself is config, so it saves with it; this is
	// the one action that dials a server. Cookie + CSRF like the config routes, and out of tokenScope.
	s.mux.HandleFunc("POST /api/mcp/test", s.handleMCPTest)

	s.mux.HandleFunc("GET /api/stream", s.appStreamMgr.HandleStream)

	s.mux.HandleFunc("GET /api/lsp", s.lspHandler.HandleLSP)
	// The LSP sandbox's memory figures, for the editor's LSP status tooltip.
	s.mux.HandleFunc("GET /api/lsp/memory", s.lspHandler.HandleSandboxMemory)

	// HTML and SVG preview documents, served to sandboxed preview iframes.
	s.mux.HandleFunc("POST /api/preview", s.HandlePreviewServe)
	s.mux.HandleFunc("GET /api/preview/{token}", s.HandlePreviewGet)
	s.mux.HandleFunc("GET /api/preview/{token}/{path...}", s.HandlePreviewGet)
	s.mux.HandleFunc("DELETE /api/preview/{token}", s.HandlePreviewDelete)
	// Watchdog nav state (session-authed). It sits beside /api/preview/ rather than inside it, because
	// everything under that prefix is public and answered by the token alone.
	s.mux.HandleFunc("GET /api/preview-nav/{token}", s.HandlePreviewNav)

	s.mux.HandleFunc("GET /api/extensions", s.extHandler.HandleList)
	// Each registration names the one handler it reaches: the mux answers the 405, so no closure here
	// inspects r.Method.
	s.mux.HandleFunc("GET /api/extensions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleGet(w, r, r.PathValue("id"))
	})
	s.mux.HandleFunc("PUT /api/extensions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleUpdate(w, r, r.PathValue("id"))
	})
	s.mux.HandleFunc("DELETE /api/extensions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleDelete(w, r, r.PathValue("id"))
	})
	s.mux.HandleFunc("PATCH /api/extensions/{id}/enabled", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleSetEnabled(w, r, r.PathValue("id"))
	})
	// The user's grant of a host directory to one extension's language server, for its resolved
	// dependencies. Separate from PUT /api/extensions/{id} because an empty value must mean "revoke"
	// and because applying it stops the sandbox.
	s.mux.HandleFunc("PUT /api/extensions/{id}/dependency-cache", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleSetDependencyCache(w, r, r.PathValue("id"))
	})
	// Its own endpoint because an empty list has to mean "clear the approval".
	s.mux.HandleFunc("PUT /api/extensions/{id}/agent-mount", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleSetAgentMount(w, r, r.PathValue("id"))
	})
	s.mux.HandleFunc("GET /api/extensions/registry", s.extHandler.HandleRegistryIndex)
	s.mux.HandleFunc("GET /api/extensions/local", s.extHandler.HandleLocalExtensions)
	s.mux.HandleFunc("POST /api/extensions/install", s.extHandler.HandleInstall)
	s.mux.HandleFunc("POST /api/extensions/install-local", s.extHandler.HandleInstallLocal)
	s.mux.HandleFunc("GET /api/extensions/check-updates", s.extHandler.HandleCheckUpdates)
	// Development extensions (docs/extension-authoring.md): the load itself, and the create that makes
	// the repository, the project and the row beside each other.
	s.mux.HandleFunc("POST /api/extensions/scaffold", s.scaffoldHandler.HandleScaffold)
	s.mux.HandleFunc("POST /api/extensions/{id}/reload", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleReloadDev(w, r, r.PathValue("id"))
	})
	s.mux.HandleFunc("POST /api/extensions/{id}/update", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleUpdateImage(w, r, r.PathValue("id"))
	})
	s.mux.HandleFunc("POST /api/extensions/{id}/proxy", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleProxy(w, r, r.PathValue("id"))
	})
	// Probes the address field of an extension's configuration before it is saved. Its own route because
	// the permission is different: a typed address grants this one call, and the proxy route never gets it.
	s.mux.HandleFunc("POST /api/extensions/{id}/test-url", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleTestURL(w, r, r.PathValue("id"))
	})
	// HandleStorage keeps its own switch: the three verbs share a path and differ only in which
	// namespaced KV operation they run, which is a choice the path cannot express.
	s.mux.HandleFunc("GET /api/extensions/{id}/storage", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleStorage(w, r, r.PathValue("id"))
	})
	s.mux.HandleFunc("PUT /api/extensions/{id}/storage", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleStorage(w, r, r.PathValue("id"))
	})
	s.mux.HandleFunc("DELETE /api/extensions/{id}/storage", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleStorage(w, r, r.PathValue("id"))
	})

	s.mux.HandleFunc("GET /api/home", s.handleHome)
	s.mux.HandleFunc("GET /api/fs/read", s.handleFSRead)
	s.mux.HandleFunc("GET /api/fs/archive", s.handleFSArchive)
	s.mux.HandleFunc("GET /api/fs/archive/entry", s.handleFSArchiveEntry)
	s.mux.HandleFunc("GET /api/fs/download", s.handleFSDownload)
	s.mux.HandleFunc("GET /api/fs/stat", s.handleFSStat)
	s.mux.HandleFunc("POST /api/fs/write", s.handleFSWrite)
	s.mux.HandleFunc("POST /api/fs/upload", s.handleFSUpload)
	s.mux.HandleFunc("POST /api/fs/init-git", s.handleFSInitGit)
	s.mux.HandleFunc("POST /api/fs/mkdir", s.handleFSMkdir)
	s.mux.HandleFunc("POST /api/fs/delete", s.handleFSDelete)
	s.mux.HandleFunc("POST /api/fs/copy", s.handleFSCopyPaths)
	s.mux.HandleFunc("POST /api/fs/move", s.handleFSMovePaths)
	s.mux.HandleFunc("POST /api/fs/rename", s.handleFSRenamePath)
	s.mux.HandleFunc("GET /api/fs/search", s.handleFSSearch)
	s.mux.HandleFunc("GET /api/fs", s.handleFS)

	s.mux.HandleFunc("GET /api/projects", s.projectHandler.HandleList)
	s.mux.HandleFunc("POST /api/projects", s.projectHandler.HandleCreate)
	s.mux.HandleFunc("POST /api/projects/clone", s.projectHandler.HandleClone)
	s.mux.HandleFunc("GET /api/projects/counts", s.projectHandler.HandleCounts)
	s.mux.HandleFunc("GET /api/projects/{projectID}", s.projectHandler.HandleByID)
	s.mux.HandleFunc("PUT /api/projects/{projectID}", s.projectHandler.HandleByID)
	s.mux.HandleFunc("DELETE /api/projects/{projectID}", s.projectHandler.HandleByID)
	s.mux.HandleFunc("GET /api/projects/{projectID}/board", s.boardHandler.HandleBoard)
	s.mux.HandleFunc("GET /api/projects/{projectID}/stats", s.projectHandler.HandleStats)
	s.mux.HandleFunc("DELETE /api/projects/{projectID}/stats", s.projectHandler.HandleStats)
	s.mux.HandleFunc("POST /api/projects/{projectID}/sandbox/build", s.projectHandler.HandleSandboxBuild)
	s.mux.HandleFunc("GET /api/projects/{projectID}/sandbox/build", s.projectHandler.HandleSandboxBuildWatch)
	s.mux.HandleFunc("POST /api/projects/{projectID}/sandbox/build/cancel", s.projectHandler.HandleSandboxBuildCancel)
	// Submodules: the task-scoped read is what the card's notice shows, and the init is the click behind its
	// button. Neither is in the bearer token's scope — a fetch of a repository-chosen URL is a person's act.
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/submodules", s.projectHandler.HandleTaskSubmodules)
	s.mux.HandleFunc("POST /api/projects/{projectID}/submodules/init", s.projectHandler.HandleInitSubmodules)
	s.mux.HandleFunc("GET /api/projects/{projectID}/terminal", s.terminalMgr.HandleProjectTerminal)

	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks", s.taskHandler.HandleList)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks", s.taskHandler.HandleList)
	s.mux.HandleFunc("DELETE /api/projects/{projectID}/tasks/done", s.taskHandler.HandleClearDone)
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}", s.taskHandler.HandleByID)
	s.mux.HandleFunc("PUT /api/projects/{projectID}/tasks/{taskID}", s.taskHandler.HandleByID)
	s.mux.HandleFunc("DELETE /api/projects/{projectID}/tasks/{taskID}", s.taskHandler.HandleByID)
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/sync", s.taskHandler.HandleSync)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/move", s.taskHandler.HandleMove)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/init", s.taskHandler.HandleInit)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/start", s.taskHandler.HandleStart)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/start-subtask", s.taskHandler.HandleStartSubtask)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/stop", s.taskHandler.HandleStop)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/prioritize", s.taskHandler.HandlePrioritize)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/memory-alert-ack", s.taskHandler.HandleDismissMemoryAlert)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/resume", s.executor.HandleRetry)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/send", s.handleTaskSend)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/summarize", s.executor.HandleSummarize)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/compact", s.executor.HandleCompact)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/uploads", s.handleTaskUpload)
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/diff", s.gitHandler.HandleTaskDiff)
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/diff/file", s.gitHandler.HandleTaskDiffFile)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/diff/stage", s.gitHandler.HandleStagePaths)
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/commits", s.gitHandler.HandleTaskCommits)
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/commit-preview/stream", s.taskHandler.HandleCommitPreviewStream)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/commit", s.taskHandler.HandleCommitAndDone)
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/terminal", s.terminalMgr.HandleTerminal)

	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/messages", s.handleTaskMessages)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/messages", s.handleTaskMessages)
	s.mux.HandleFunc("DELETE /api/projects/{projectID}/tasks/{taskID}/messages", s.handleTaskMessages)
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/messages/{messageID}", s.handleTaskMessageByID)
	s.mux.HandleFunc("PATCH /api/projects/{projectID}/tasks/{taskID}/messages/{messageID}", s.handleTaskMessageByID)
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/turns", s.handleTaskTurns)

	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/threads", s.handleThreads)
	s.mux.HandleFunc("DELETE /api/projects/{projectID}/tasks/{taskID}/threads", s.handleThreads)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/threads/fork", s.handleThreadFork)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks/{taskID}/threads/switch", s.handleThreadSwitch)

	s.mux.HandleFunc("GET /api/projects/{projectID}/git/log", s.gitHandler.HandleLog)
	s.mux.HandleFunc("GET /api/projects/{projectID}/git/branches", s.gitHandler.HandleBranches)
	s.mux.HandleFunc("GET /api/projects/{projectID}/git/diff", s.gitHandler.HandleDiff)
	s.mux.HandleFunc("GET /api/projects/{projectID}/git/diff/file", s.gitHandler.HandleProjectDiffFile)
	s.mux.HandleFunc("GET /api/projects/{projectID}/git/status", s.gitHandler.HandleStatus)
	s.mux.HandleFunc("GET /api/projects/{projectID}/git-author", s.gitHandler.HandleGitAuthor)
	s.mux.HandleFunc("GET /api/projects/{projectID}/git/remote", s.gitHandler.HandleGitRemote)
	s.mux.HandleFunc("POST /api/projects/{projectID}/git/stage", s.gitHandler.HandleProjectStagePaths)
	s.mux.HandleFunc("POST /api/projects/{projectID}/git/commit", s.gitHandler.HandleProjectCommit)
	s.mux.HandleFunc("POST /api/projects/{projectID}/git/discard", s.gitHandler.HandleProjectDiscardPaths)
	s.mux.HandleFunc("POST /api/projects/{projectID}/git/revert-blocks", s.gitHandler.HandleProjectRevertBlocks)
	s.mux.HandleFunc("POST /api/projects/{projectID}/git/revert-blocks/undo", s.gitHandler.HandleProjectRevertBlocksUndo)
	s.mux.HandleFunc("POST /api/projects/{projectID}/git/checkout", s.gitHandler.HandleCheckout)
	s.mux.HandleFunc("POST /api/projects/{projectID}/git/fetch", s.gitHandler.HandleFetch)
	s.mux.HandleFunc("POST /api/projects/{projectID}/git/pull", s.gitHandler.HandlePull)
	s.mux.HandleFunc("POST /api/projects/{projectID}/git/push", s.gitHandler.HandlePush)

	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/git/log", s.gitHandler.HandleTaskLog)

	// Extensions static files, and files only. This prefix is public (see `isPublicPath()`): a sandboxed
	// extension iframe has an opaque origin and cannot send a session cookie, so what it serves stays
	// minimal. A raw http.FileServer would render a directory index for /extensions/ and
	// /extensions/<author>/ and hand the installed-extension tree to any unauthenticated client;
	// noListingFS answers 404 for those, and noEscapeFS refuses what http.Dir follows and everything
	// reached through a dot-prefixed directory.
	s.mux.Handle("/extensions/", http.StripPrefix("/extensions/",
		http.FileServer(noListingFS{noEscapeFS{dir: "extensions"}})))

	// The SPA is served behind the mux rather than inside it: a catch-all in the mux outranks that
	// mux's own answer for a verb mismatch, so a GET on a POST-only route would get the document
	// instead of the 405 the route contract promises. noListingFS keeps `/assets/` from answering an
	// unauthenticated index of every chunk the build made.
	s.router = spaBehind{s.mux, s.withNonce(http.FileServer(noListingFS{noWriterToFS{http.FS(s.assets)}}))}
}

// spaBehind serves the SPA where the API mux claimed nothing. A verb mismatch and anything under the
// API prefix stay the mux's answer; the manifest's method-specific route does too.
type spaBehind struct {
	api *http.ServeMux
	spa http.Handler
}

func (b spaBehind) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// An empty pattern is the mux's "nothing registered here": no route, or a route for another verb.
	if _, pattern := b.api.Handler(r); pattern == "" &&
		!strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/manifest.webmanifest" {
		b.spa.ServeHTTP(w, r)
		return
	}
	b.api.ServeHTTP(w, r)
}

// noListingFS keeps http.FileServer from rendering a directory index. A directory without an
// index.html (the extensions root, author dirs, asset dirs) opens as fs.ErrNotExist, which FileServer
// answers as 404, so the tree structure stays hidden. A directory that does hold an index.html opens
// normally, so the extension entry contract still holds and the iframe loads
// /extensions/<author>/<name>/. The wrapped FileSystem keeps the traversal protection.
type noListingFS struct {
	http.FileSystem
}

func (n noListingFS) Open(name string) (http.File, error) {
	f, err := n.FileSystem.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.IsDir() {
		index, err := n.FileSystem.Open(strings.TrimSuffix(name, "/") + "/index.html")
		if err != nil {
			f.Close()
			return nil, fs.ErrNotExist
		}
		index.Close()
	}
	return f, nil
}

// noEscapeFS refuses any path whose symlink-resolved form leaves the served root. http.Dir follows
// symlinks and this prefix is served with no session (`isPublicPath()`), so one planted link makes its
// target world-readable.
//
// It also refuses every name with a dot-prefixed segment, in the request or in what that name resolves
// to. A git repository lives under this root, because an extension author's checkout is created there,
// and `.git` holds the remote URL, which can hold a credential. A committed symlink is ordinary
// repository content, so judging only the request would let one link hand out `.git` without a dot in
// the URL. Nothing an extension ships is reached through a dot path: every asset a manifest names is a
// plain relative file.
type noEscapeFS struct{ dir string }

func (n noEscapeFS) Open(name string) (http.File, error) {
	if hasDotSegment(path.Clean(name)) {
		return nil, fs.ErrNotExist
	}
	abs := filepath.Join(n.dir, filepath.FromSlash("/"+name))
	resolved, err := fsutil.Contained(abs, []string{n.dir})
	if err != nil {
		return nil, fs.ErrNotExist
	}
	if rel, under := n.relToRoot(resolved); !under || hasDotSegment(rel) {
		return nil, fs.ErrNotExist
	}
	before, err := os.Lstat(resolved)
	if err != nil {
		return nil, fs.ErrNotExist
	}
	// A directory is opened through http.Dir because nothing is read from that handle. The index
	// page served beneath it comes back through this jail under its own name.
	if before.IsDir() {
		return http.Dir(n.dir).Open(name)
	}
	f, _, err := fsutil.OpenVerified(resolved, before)
	if err != nil {
		if errors.Is(err, fsutil.ErrSwapped) {
			logging.For(logging.HTTP).Warnf("extension asset refused, path changed after containment: %q", name)
		}
		return nil, fs.ErrNotExist
	}
	return f, nil
}

// relToRoot is where a resolved path sits beneath the served root, so the dot rule judges only the part
// of the path this server owns: a deployment whose data lives under ~/.local or ~/.config still serves
// its extensions. Contained answers in the same relative-or-absolute form it was handed, so both sides
// are absolutized before they are compared, and the root is tried with and without its symlinks resolved,
// because a link in an ancestor is the one thing both forms can disagree about.
func (n noEscapeFS) relToRoot(resolved string) (string, bool) {
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", false
	}
	root, err := filepath.Abs(n.dir)
	if err != nil {
		return "", false
	}
	candidates := []string{root}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		candidates = append(candidates, r)
	}
	for _, base := range candidates {
		if rel, err := filepath.Rel(base, abs); err == nil && fsutil.RelBelowRoot(rel) {
			return filepath.ToSlash(rel), true
		}
	}
	return "", false
}

// hasDotSegment reports whether any segment of a slash path begins with '.'.
func hasDotSegment(slashPath string) bool {
	for _, seg := range strings.Split(slashPath, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}
