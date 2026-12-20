// Command mike is the one binary MIKE ships: it serves the API, the board's WebSocket and the SPA,
// and runs the executor that takes a coding task through an LLM turn inside its own git worktree and
// a sandbox container. It is TLS-only, keeps its state in one data directory, and authorizes every
// operator through passkeys — it stores no password.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/trace"
	"strings"
	"syscall"
	"time"

	"mike/backend/git"
	"mike/backend/prompts"
	"mike/backend/server"
	"mike/backend/startup"
	"mike/backend/store"
	"mike/backend/tls"
	"mike/pkg/logging"
	"mike/pkg/netrelay"
)

func main() {
	port := flag.Int("port", 0, "Server listen port (default: $MIKE_PORT or 3000)")
	listen := flag.String("listen", "", "Server listen address (default: $MIKE_LISTEN or 127.0.0.1; use 0.0.0.0 or :: to listen on all interfaces)")
	dataDir := flag.String("data-dir", "", "Data directory for DB, TLS certs, trace files (default: $MIKE_DATA_DIR or ./data)")
	worktreesDir := flag.String("worktrees-dir", "", "Runtime override for the git worktrees dir (default: $MIKE_WORKTREES_DIR or ./.worktrees)")
	frontendDist := flag.String("frontend-dist", "", "Development only: serve the SPA built in this directory instead of the one compiled in (default: $MIKE_FRONTEND_DIST or ./frontend/dist). A release build refuses it.")
	tlsCert := flag.String("tls-cert", "", "Path to TLS certificate file (default: $MIKE_TLS_CERT or the local CA's signed leaf)")
	tlsKey := flag.String("tls-key", "", "Path to TLS private key file (default: $MIKE_TLS_KEY)")
	allowedHosts := flag.String("allowed-hosts", "", "Hostnames accepted in the Host header, comma-separated (default: $MIKE_ALLOWED_HOSTS; required behind a reverse proxy that forwards a public domain)")
	logLevel := flag.String("log-level", "", "Log verbosity: debug, info, warn or error (default: $MIKE_LOG_LEVEL or info)")
	fileSizeLimitMB := flag.Int64("file-size-limit-mb", 0, "Largest file this server moves, in megabytes: an upload, a picture read, an extension's byte read, a committed archive (default: $MIKE_FILE_SIZE_LIMIT_MB or 20)")
	providersFile := flag.String("providers-file", "", "Operator-supplied provider list that freezes the provider settings: its providers are the only ones a run may dial, and their keys come from the environment variables the file names (default: $MIKE_PROVIDERS_FILE or <data-dir>/providers.json; only its absence there leaves the settings open)")
	resetFlag := flag.Bool("reset-passkeys", false, "Delete every registered passkey and every active session, then exit. For a device that is lost or a passkey that is gone; the server does not start.")
	netguardMode := flag.Bool("netguard", false, "removed: the connect() supervisor; the network relay replaces it (see --netrelay)")
	netrelayMode := flag.Bool("netrelay", false, "internal: carry one container's network through the userspace relay; started by the server, not by hand")
	netrelaySocket := flag.String("netrelay-socket", "", "internal: path of this container's proxy socket")
	netrelayPolicy := flag.String("netrelay-policy", "", "internal: path of the compiled allow-list file")
	netrelayRunsc := flag.String("netrelay-runsc", "", "internal: the runsc binary the create pinned — the attach is only honoured from it")
	var netrelayForwards forwardList
	flag.Var(&netrelayForwards, "netrelay-forward", "internal, repeatable: publish hostIP:hostPort:containerPort into this container (TCP; host port 0 binds an ephemeral, reported in the child's ready)")
	flag.Parse()

	// The internal modes run before configuration: their whole instruction set is their arguments,
	// and they must not touch the data directory, the certificates, or the listener
	// (docs/sandbox-runtime.md).
	if *netguardMode {
		fmt.Fprintln(os.Stderr, "--netguard is gone: task containers now run through the userspace network relay (--netrelay)")
		os.Exit(2)
	}
	if *netrelayMode {
		os.Exit(runNetRelay(*netrelaySocket, *netrelayPolicy, *netrelayRunsc, netrelayForwards))
	}

	cfg, err := startup.Resolve(startup.Flags{
		Port:            *port,
		Listen:          *listen,
		DataDir:         *dataDir,
		WorktreesDir:    *worktreesDir,
		FrontendDist:    *frontendDist,
		TLSCertPath:     *tlsCert,
		TLSKeyPath:      *tlsKey,
		AllowedHosts:    *allowedHosts,
		LogLevel:        *logLevel,
		FileSizeLimitMB: *fileSizeLimitMB,
		ProvidersFile:   *providersFile,
		ResetPasskeys:   *resetFlag,
	})
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}

	logging.SetLevel(cfg.LogLevel)

	// The one-shot command, answered before anything a reset must not disturb exists: no trace file, no
	// listener, no sweep, no server (docs/passkeys.md).
	if cfg.ResetPasskeys {
		os.Exit(resetPasskeys(cfg))
	}

	for _, warning := range cfg.Warnings {
		logging.For(logging.Main).Warn(warning)
	}

	stampCommitIdentity(os.Getenv)

	assets, assetSource, err := frontendAssets(cfg.FrontendDist)
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}
	logging.For(logging.Main).Infof("serving the frontend from: %s", assetSource)

	promptTemplates, err := embeddedPromptTemplates()
	if err != nil {
		log.Fatalf("Configuration error: %v", err)
	}
	prompts.SetCoreFS(promptTemplates)

	// Potentially contains API keys and passwords, so this is never on by default. The listener has no
	// shutdown of its own, so its lifetime is the process's.
	if cfg.PProf {
		go func() {
			logging.For(logging.Main).Info("pprof server starting on localhost:6060")
			logging.For(logging.Main).Errorf("pprof server stopped: %v", http.ListenAndServe("localhost:6060", nil))
		}()
	}

	// Owner-only: the database and the TLS key material live here.
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		log.Fatalf("Failed to create data directory: %v", err)
	}

	for _, name := range cfg.WeakSecrets() {
		logging.For(logging.Main).Warnf("⚠ WARNING: %s is less than %d characters. A stronger secret is recommended for production use.", name, startup.MinSecretLength)
	}

	tracePath := filepath.Join(cfg.DataDir, "kanban.trace")
	traceFile, err := openTraceFile(tracePath)
	if err != nil {
		log.Fatalf("Failed to create trace file: %v", err)
	}
	if err := trace.Start(traceFile); err != nil {
		traceFile.Close()
		log.Fatalf("Failed to start flight recorder: %v", err)
	}
	logging.For(logging.Main).Infof("Flight recorder started -> %s", tracePath)

	// The flight recorder rotates on its own clock and ends when close(rotationDone) reaches the case
	// below; nothing joins a rotation in progress.
	rotationDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				trace.Stop()
				traceFile.Close()
				oldName := tracePath + ".old"
				// A trace file that will not move aside costs nothing: the new trace opens over the
				// current name either way, and the .old copy is a convenience for whoever reads it next.
				_ = os.Rename(tracePath, oldName)
				f, err := openTraceFile(tracePath)
				if err != nil {
					logging.For(logging.Trace).Warnf("rotate: failed to create new trace: %v", err)
					continue
				}
				traceFile = f
				if err := trace.Start(f); err != nil {
					f.Close()
					logging.For(logging.Trace).Warnf("rotate: failed to restart trace: %v", err)
					continue
				}
			case <-rotationDone:
				return
			}
		}
	}()

	tlsCfg, err := tls.LoadWithCert(cfg.DataDir, cfg.TLSCertPath, cfg.TLSKeyPath)
	if err != nil {
		log.Fatalf("Failed to load TLS config: %v", err)
	}

	authoring, err := ExtensionAuthoringTemplate()
	if err != nil {
		log.Fatalf("Failed to load the extension authoring bundle: %v", err)
	}

	srv, err := server.NewServer(cfg, tlsCfg, assets, authoring)
	if err != nil {
		log.Fatalf("Failed to create server: %v", err)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	repairCtx, cancelRepair := srv.Detached()
	go srv.RepairExtensionFiles(repairCtx)

	// A Serve() failure must not end the process where it happens: take the same cleanup
	// a signal does (trace close, Shutdown), then exit 1 so a supervisor restarts. Never
	// log.Fatalf here — it skips that cleanup.
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve() }()

	exitCode := 0
	restartRequested := false
	select {
	case <-sigCh:
		logging.For(logging.Main).Info("Shutting down...")
	case <-srv.RestartRequests():
		// A staged release is on disk and only a new exec sees it. This is the same path a SIGTERM
		// takes: a restart that cleaned up less than a stop would be the worse of the two.
		logging.For(logging.Main).Info("Restart requested to apply a staged release...")
		restartRequested = true
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logging.For(logging.Main).Warnf("Server error: %v", err)
			exitCode = 1
		} else {
			logging.For(logging.Main).Info("Shutting down...")
		}
	}

	cancelRepair() // the repair pass is bounded by this context; nothing joins it
	close(rotationDone)
	trace.Stop()
	traceFile.Close()
	// Bounded, so a blocked cleanup step cannot leave the process holding the data directory.
	if err := server.RunShutdownWithDeadline(srv.Shutdown); err != nil {
		logging.For(logging.Main).Infof("Shutdown: %v", err)
		if errors.Is(err, server.ErrShutdownDeadline) && exitCode == 0 {
			// A wedged subsystem is worth a non-zero exit: the process left work behind.
			exitCode = 1
		}
	}
	// The exec is last, after every teardown: the new process opens the same database, so the old one
	// must have closed it. This is a re-exec, not a subprocess inheriting the server's environment.
	if restartRequested {
		exe, err := os.Executable()
		if err != nil {
			logging.For(logging.Main).Errorf("restart: cannot find this binary: %v", err)
			os.Exit(1)
		}
		logging.For(logging.Main).Infof("re-executing %s", exe)
		if err := syscall.Exec(exe, os.Args, os.Environ()); err != nil {
			// The staged release is on disk, so the next start applies it either way; non-zero says
			// this one did not.
			logging.For(logging.Main).Errorf("restart: re-executing %s failed: %v; the staged release is on disk and the next start will apply it", exe, err)
			os.Exit(1)
		}
	}
	os.Exit(exitCode)
}

// The trace holds ~30s of runtime internals, so the file is 0600.
// stampCommitIdentity sets the commit identity from this process's GIT_COMMITTER_* and
// GIT_AUTHOR_* variables, which is how a container with no git config file gets commits at all.
// When no variable sets an identity it stores nothing, so each repository keeps the identity it
// configures for itself.
func stampCommitIdentity(lookup func(string) string) {
	name, email := git.AuthorIdentityFromEnv(lookup)
	git.SetAuthorIdentity(name, email)
	if name == "" && email == "" {
		return
	}
	ident := name
	if email != "" {
		ident += " <" + email + ">"
	}
	logging.For(logging.Main).Infof("commits will be authored as %s", ident)
}

func openTraceFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
}

// forwardList collects repeatable --netrelay-forward arguments. A malformed value is a flag-package
// refusal at the child's startup that names the argument — the child never half-publishes.
type forwardList []netrelay.ForwardSpec

func (f *forwardList) String() string {
	if f == nil {
		return ""
	}
	parts := make([]string, len(*f))
	for i, spec := range *f {
		parts[i] = spec.String()
	}
	return strings.Join(parts, ",")
}

func (f *forwardList) Set(v string) error {
	spec, err := netrelay.ParseForwardSpec(v)
	if err != nil {
		return err
	}
	*f = append(*f, spec)
	return nil
}

// runNetRelay answers the internal `mike --netrelay` mode: one container's network, carried by the
// userspace relay. The sandbox manager starts it, watches it, and stops the container if it dies
// while still supposed to be carrying (docs/sandbox-runtime.md).
func runNetRelay(socketPath, policyPath, runscPath string, forwards []netrelay.ForwardSpec) int {
	if socketPath == "" || policyPath == "" || runscPath == "" {
		fmt.Fprintln(os.Stderr, "--netrelay requires --netrelay-socket, --netrelay-policy and --netrelay-runsc")
		return 2
	}
	if err := netrelay.RunChild(netrelay.ChildConfig{
		SocketPath: socketPath,
		PolicyPath: policyPath,
		ResolvConf: "/etc/resolv.conf",
		Forwards:   forwards,
		Expect:     netrelay.ExpectedPeer{UID: os.Getuid(), SocketPath: socketPath, RunscPath: runscPath},
	}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// resetPasskeys answers `mike --reset-passkeys`: clear every credential and every session, report the
// counts, and return the exit code. It is a command rather than a server mode so it can never sit in a
// unit file and wipe credentials at every restart, and it refuses to run against a database another
// server has open, because a session that server opens after the wipe would outlive the passkeys it was
// signed with.
func resetPasskeys(cfg startup.Config) int {
	if _, err := os.Stat(cfg.DBPath); err != nil {
		logging.For(logging.Main).Errorf("--reset-passkeys: no database at %s, so nothing was reset. Point --data-dir (or %s) at the data directory of the install you mean.",
			cfg.DBPath, startup.EnvDataDir)
		return 1
	}
	if conn, err := net.DialTimeout("tcp", cfg.Addr, time.Second); err == nil {
		conn.Close()
		logging.For(logging.Main).Errorf("--reset-passkeys: a server is answering on %s. Stop it first — a passkey it registers after this reset would be paired by a session this reset already deleted.", cfg.Addr)
		return 1
	}

	db, err := store.NewStore(cfg.DBPath)
	if err != nil {
		logging.For(logging.Main).Errorf("--reset-passkeys: cannot open %s: %v", cfg.DBPath, err)
		return 1
	}
	defer db.Close()

	// This process is the entry point and nothing above it can cancel the wipe; the bound is only
	// against a database held by a process this probe could not see.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	passkeys, sessions, err := db.ResetPasskeys(ctx)
	if err != nil {
		logging.For(logging.Main).Errorf("--reset-passkeys: nothing was deleted: %v", err)
		return 1
	}
	logging.For(logging.Main).Infof("deleted %d passkey(s) and %d session(s); the next start prints a pairing code", passkeys, sessions)
	return 0
}
