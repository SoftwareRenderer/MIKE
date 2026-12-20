// Package startup resolves every process-level setting once, flag then environment then default.
package startup

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"mike/backend/types"
)

// The environment variable names this ladder reads. A consumer keeps a constant of its own only where
// the name is part of a refusal it prints (fsutil.AllowRootFSEnv, updates.EnvDisableUpdates).
// TestEnvNamesMatchTheirOwners holds this copy and those together, because two spellings of one
// variable drift in the way that ends with a documented flag doing nothing. Each name is a documented
// operator variable, so the whole block is the registry of what the ladder reads; a name no consumer
// selects is exported for that reason, not because a package reaches for it.
const (
	EnvPort              = "MIKE_PORT"
	EnvListen            = "MIKE_LISTEN"
	EnvDataDir           = "MIKE_DATA_DIR"
	EnvWorktreesDir      = "MIKE_WORKTREES_DIR"
	EnvFrontendDist      = "MIKE_FRONTEND_DIST"
	EnvTLSCert           = "MIKE_TLS_CERT"
	EnvTLSKey            = "MIKE_TLS_KEY"
	EnvAllowedHosts      = "MIKE_ALLOWED_HOSTS"
	EnvLogLevel          = "MIKE_LOG_LEVEL"
	EnvEncryptionKey     = "MIKE_ENCRYPTION_KEY"
	EnvRegistryURL       = "MIKE_REGISTRY_URL"
	EnvUpdateURL         = "MIKE_UPDATE_URL"
	EnvDisableUpdates    = "MIKE_DISABLE_UPDATES"
	EnvRestrictMCP       = "MIKE_RESTRICT_MCP"
	EnvRestrictStatReset = "MIKE_RESTRICT_STAT_RESET"
	EnvAllowPairingLogin = "MIKE_ALLOW_PAIRING_LOGIN"
	EnvExtMountRoots     = "MIKE_EXT_MOUNT_ROOTS"
	EnvAgentPath         = "MIKE_AGENT_PATH"
	// EnvNetrelayPath names the binary that carries the internal --netrelay mode. Default: this
	// server's own executable, which is the product answer. The override exists for a test binary —
	// one compiled from package server has no main flags, and it points at the built ./mike so the
	// relay child speaks the mode (docs/sandbox-runtime.md).
	EnvNetrelayPath = "MIKE_NETRELAY_PATH"
	// EnvRunscPath pins the runsc binary the containers run on. Without it MIKE searches PATH once and
	// passes the resolved path to podman as `--runtime <path>`, so the binary MIKE probed and the binary
	// podman execs cannot drift apart — a host has shipped a stale /usr/local/bin/runsc beside a current
	// one, and podman's name lookup chose the stale one.
	EnvRunscPath = "MIKE_RUNSC_PATH"
	// EnvBuildRunscPath names the runsc binary the image-build lane runs on, for a host where one
	// release carries task sandboxes and another carries buildah under runsc. Unset runs the build
	// lane on MIKE_RUNSC_PATH's answer — the single-runtime default.
	EnvBuildRunscPath   = "MIKE_BUILD_RUNSC_PATH"
	EnvSkipSandboxSweep = "MIKE_SANDBOX_SKIP_STARTUP_CLEANUP"
	EnvTrustProxy       = "MIKE_TRUST_PROXY"
	EnvLoginRateLimit   = "MIKE_LOGIN_RATE_LIMIT"
	EnvAllowRootFS      = "MIKE_ALLOW_ROOT_FS"
	EnvDangerZone       = "DANGER_ZONE"
	EnvGCDryRun         = "MIKE_GC_DRY_RUN"
	EnvPProf            = "MIKE_PPROF"
	EnvMemoryBudgetPct  = "MIKE_MEMORY_BUDGET_PCT"
	// envAllowPrivateSubmoduleHosts is named here and mirrored by git.AllowPrivateSubmoduleHostsEnv,
	// which is the sentence a refusal prints.
	envAllowPrivateSubmoduleHosts = "MIKE_ALLOW_PRIVATE_SUBMODULE_HOSTS"
	// EnvBuildOutputLimitMB caps the disk one image build may write into its output directory.
	EnvBuildOutputLimitMB = "MIKE_BUILD_OUTPUT_LIMIT_MB"
	// EnvBuildMaxConcurrent bounds how many image builds run at once across projects. Unset or `0` is no
	// bound; the disk and memory limits are measured per build.
	EnvBuildMaxConcurrent = "MIKE_BUILD_MAX_CONCURRENT"
	// EnvFileSizeLimitMB is the variable twin of --file-size-limit-mb; DefaultFileSizeLimitMB says what it
	// bounds.
	EnvFileSizeLimitMB = "MIKE_FILE_SIZE_LIMIT_MB"
	// EnvProvidersFile is the variable twin of --providers-file, the operator-supplied provider list that
	// freezes the provider settings. Its default is DefaultProvidersFileName inside the data directory.
	EnvProvidersFile = "MIKE_PROVIDERS_FILE"
	// EnvProviderKeyPrefix names the family whose members carry a provider API key. A providers file row
	// names one of these variables by its whole name; nothing else reads the family.
	EnvProviderKeyPrefix = "MIKE_PROVIDER_KEY_"
)

// The ladder's built-in defaults. Loopback by default because the API is RCE-complete (terminal
// WebSocket, git operations, file writes) and must never land on a public interface by accident; an
// explicit 0.0.0.0 / :: is the deliberate escape hatch.
const (
	defaultPort       = 3000
	defaultListenAddr = "127.0.0.1"
	defaultDataDir    = "./data"
	DefaultFrontend   = "./frontend/dist"
	defaultLogLevel   = "info"

	// DefaultLoginRateLimit is the login budget per client IP per minute. The limiter cannot be
	// turned off: 0, negative and unparsable values fall back to this with a warning, so a typo
	// cannot silently drop brute-force protection.
	DefaultLoginRateLimit = 5

	// MinSecretLength is the length below which a secret is reported as weak at boot. Login is a
	// passkey ceremony, so the encryption key is the only secret this ladder resolves.
	MinSecretLength = 8

	// DefaultMemoryBudgetPct is the share of installed RAM the memory budget admits against. The
	// numerator is what MIKE's own containers and processes cost, so the percentage is MIKE's share
	// of the machine rather than a margin kept over everyone else's usage.
	DefaultMemoryBudgetPct = 90

	// DefaultBuildOutputLimitMB is the disk cap of one image build, in megabytes. The directory it
	// caps holds the finished image as an archive beside the builder's own temp tree, so a build costs
	// about twice the size of the image it produces.
	DefaultBuildOutputLimitMB = int64(8192)

	// DefaultBuildMaxConcurrent is no bound: the memory budget and the per-image in-flight table already
	// measure a build, and one build's disk cap is already a decision about a disk.
	DefaultBuildMaxConcurrent = 0

	// DefaultFileSizeLimitMB is the largest file this server moves in either direction, in megabytes:
	// what a person attaches, what a diff paints, what an extension renders, what a commit hands the
	// archive reader.
	DefaultFileSizeLimitMB = int64(20)

	// DefaultFileSizeLimitBytes is DefaultFileSizeLimitMB in the unit the routes compare against.
	DefaultFileSizeLimitBytes = DefaultFileSizeLimitMB << 20

	// DefaultProvidersFileName is the provider list looked for inside the data directory when neither the
	// flag nor MIKE_PROVIDERS_FILE names one. Its absence there means the provider settings are open;
	// contents decide the list and freeze it. docs/configuration.md → Operator-supplied provider file.
	DefaultProvidersFileName = "providers.json"
)

// Flags carries what the command line provided. The zero value means "not given", which is what makes
// flag > environment > default expressible: an empty string and a 0 int are the absences, not values.
// A flag value that is present but invalid is still an error, never a silent fall through to the
// environment.
type Flags struct {
	Port         int
	Listen       string
	DataDir      string
	WorktreesDir string
	FrontendDist string
	// TLSCertPath and TLSKeyPath name an operator's own certificate pair. TLS itself has no switch.
	TLSCertPath  string
	TLSKeyPath   string
	AllowedHosts string
	LogLevel     string
	// FileSizeLimitMB is --file-size-limit-mb.
	FileSizeLimitMB int64
	// ResetPasskeys is --reset-passkeys: wipe every registered passkey and every session, then exit.
	// It has no environment spelling on purpose — a credential-destroying command a stale environment
	// variable can select is one that runs at every restart.
	ResetPasskeys bool
	// ProvidersFile is --providers-file.
	ProvidersFile string
}

// Config is written once at resolution and never again: the answer a request gets does not depend on
// when that request arrived.
type Config struct {
	Port    int
	Listen  string // address or host, as given
	Addr    string // host:port, ready to dial or listen
	DataDir string
	DBPath  string
	// WorktreesOverride is a runtime override for the git worktrees directory and is deliberately
	// never persisted to the DB workspace_dir.
	WorktreesOverride string
	// FrontendDist is the directory a development build serves the SPA from. Empty means serve the
	// copy compiled into this binary, which is what every `-tags release` build resolves to.
	FrontendDist string

	// TLSCertPath and TLSKeyPath are whose certificate this server serves; empty means the local CA
	// signs the leaf. There is no switch for TLS — a plain HTTP deployment is not one of the answers.
	TLSCertPath string
	TLSKeyPath  string

	LogLevel string

	// ResetPasskeys is the resolved --reset-passkeys: this process is the one-shot wipe, not a server.
	ResetPasskeys bool

	// AllowedHosts are the extra Host values accepted beyond localhost and the listen host; the rest
	// of the pinning rule lives in the middleware that reads this.
	AllowedHosts []string

	// EncryptionKey is the secret every credential at rest is sealed with, and the only secret this
	// ladder resolves.
	EncryptionKey string
	RegistryURL   string

	// UpdateManifestURL is where the release manifest is read from. Empty means the hosted default.
	UpdateManifestURL string
	// DisableUpdates is the organization-level kill switch for the server's own release updates: no
	// check, no download, no install, no restart, and no prompt about any of them. It outranks the
	// stored preference and cannot be answered from a browser.
	DisableUpdates bool
	// RestrictMCP freezes the MCP server registry: no add, edit, removal or Test from a browser. It
	// says nothing about the offer — a stored server is still listed, offered and called, and a
	// project still opts into it.
	RestrictMCP bool
	// RestrictStatReset refuses an explicit reset of a project's token counters. Deleting a task or
	// project still removes the rows it owns.
	RestrictStatReset bool
	// AllowPairingLogin lets a pairing code open a session on a browser that cannot create a passkey.
	// The code is spent on that session instead of on a credential. It is off by default, and a pairing
	// code authenticates nothing else. docs/passkeys.md.
	AllowPairingLogin bool

	// AllowPrivateSubmoduleHosts widens the address screen a repository-chosen submodule URL is checked
	// against to the private ranges. The loopback, link-local and unspecified refusals are not part of it:
	// no repository lives behind those, whatever network this server is on.
	AllowPrivateSubmoduleHosts bool

	// ExtMountRoots are the extra host roots an extension sandbox may bind-mount, beyond the
	// implicit ones. Still an allowlist.
	ExtMountRoots []string
	// AgentPath overrides where the sandbox-bridge binary is found, for a host where it does not sit
	// beside the server executable.
	AgentPath string
	// RunscPath pins the runsc binary the containers run on; see EnvRunscPath. A configured value must
	// be an executable file — a wrong pin stops startup and names the variable, because silently running
	// another runtime is the defect this decision exists to kill.
	RunscPath string
	// NetrelayPath names the binary carrying the --netrelay mode; see EnvNetrelayPath. A configured
	// value must be an executable file.
	NetrelayPath string
	// BuildRunscPath pins the runsc binary the image-build lane runs on; see EnvBuildRunscPath. The
	// same executable-file refusal applies.
	BuildRunscPath string
	// SweepStaleContainersAtBoot is the server's claim on the host's container namespace: the boot
	// sweep deletes stale kanban-* container families, which is a host-wide delete.
	// MIKE_SANDBOX_SKIP_STARTUP_CLEANUP suppresses it for any non-empty value, because a test binary
	// must never sweep the host it runs on. That is deliberately not the exact-value-1 rule the widening
	// switches use: this variable only ever turns the destructive half off, so a truthy typo costs one
	// stale container rather than a live sandbox.
	SweepStaleContainersAtBoot bool

	TrustProxy bool
	// LoginRateLimit is requests per minute per client IP. Always > 0.
	LoginRateLimit int

	// MemoryBudgetPct is the percentage of installed RAM the memory budget may be spent out of.
	// Always 1-100; the gate multiplies it by MemTotal once, at startup.
	MemoryBudgetPct int

	// BuildOutputLimitMB is the disk cap of one image build's output directory. Always > 0.
	BuildOutputLimitMB int64

	// BuildMaxConcurrent is how many image builds may run at once across projects. 0 is no bound.
	BuildMaxConcurrent int

	// FileSizeLimitMB is the largest file this server moves, in megabytes. Always > 0.
	FileSizeLimitMB int64

	// ProvidersFile is the operator-supplied provider list this process reads, from --providers-file,
	// MIKE_PROVIDERS_FILE or DefaultProvidersFileName inside the data directory.
	ProvidersFile string
	// ProvidersFileExplicit reports that the operator named the file rather than taking the default
	// location: an unreadable named file is then a boot refusal, not a quietly unlocked server.
	ProvidersFileExplicit bool
	// ProviderKeys is the EnvProviderKeyPrefix family as this process started it, name to value. A providers
	// file row names one of these for its API key.
	ProviderKeys map[string]string

	// DangerZone is the operator's permission to turn sandboxing off. It is not a permission to
	// execute anywhere: a project's sandbox_enabled column answers that.
	DangerZone bool
	// AllowRootFS widens the host-directory jail of the no-project file endpoints.
	AllowRootFS bool
	// GCDryRun reports the branch GC's decisions without performing them.
	GCDryRun bool
	// PProf serves net/http/pprof on localhost:6060. A profile can contain API keys and passwords,
	// so it is off unless asked for by name.
	PProf bool

	// Warnings are the operator-facing notes resolution produced: the values that were refused softly
	// (a switch set to something that is not its opt-in value, a budget that fell back to the default).
	// They are collected here so the boot says them once, in one place, instead of a handler noticing
	// the typo on the request that happened to look.
	Warnings []string
}

// Resolve runs the ladder: flag, then environment, then default. Every failure names the variable or
// flag it came from, because the alternative is a server configured differently from what the operator
// typed. It performs no side effect, so a refusal leaves nothing behind.
func Resolve(f Flags) (Config, error) {
	c := Config{}
	var err error

	c.Port, err = resolvePort(f.Port, "--port", EnvPort, defaultPort)
	if err != nil {
		return Config{}, err
	}
	c.Listen = resolveString(f.Listen, EnvListen, defaultListenAddr)
	c.Addr = listenAddr(c.Listen, c.Port)
	if _, err := net.ResolveTCPAddr("tcp", c.Addr); err != nil {
		return Config{}, fmt.Errorf("invalid listen address %q (from --listen / %s): %w", c.Addr, EnvListen, err)
	}

	c.DataDir = resolveString(f.DataDir, EnvDataDir, defaultDataDir)
	c.DBPath = c.DataDir + string(os.PathSeparator) + "kanban.db"
	c.WorktreesOverride = resolveString(f.WorktreesDir, EnvWorktreesDir, "")

	// An empty resolution is the default location, not an absence: ProvidersFileExplicit is what separates
	// "the operator named this file" from "look beside the database", and the loader refuses on it.
	c.ProvidersFile = resolveString(f.ProvidersFile, EnvProvidersFile, "")
	c.ProvidersFileExplicit = c.ProvidersFile != ""
	if c.ProvidersFile == "" {
		c.ProvidersFile = filepath.Join(c.DataDir, DefaultProvidersFileName)
	}
	c.ProviderKeys = providerKeys()

	// A `-tags release` build serves the copy it carries, so it refuses both spellings rather than
	// accepting and ignoring them.
	if !frontendDirAllowed {
		if f.FrontendDist != "" || os.Getenv(EnvFrontendDist) != "" {
			return Config{}, fmt.Errorf("--frontend-dist and %s are not available in this build: it serves the frontend it was compiled with", EnvFrontendDist)
		}
	} else {
		c.FrontendDist = resolveString(f.FrontendDist, EnvFrontendDist, DefaultFrontend)
	}

	// Only whose certificate is served is decided here; TLS has no switch. Half a pair is refused the
	// way a present-but-invalid flag value is, rather than falling through to the generated leaf.
	c.TLSCertPath = resolveString(f.TLSCertPath, EnvTLSCert, "")
	c.TLSKeyPath = resolveString(f.TLSKeyPath, EnvTLSKey, "")
	if (c.TLSCertPath == "") != (c.TLSKeyPath == "") {
		return Config{}, fmt.Errorf("--tls-cert/--tls-key and %s/%s must both be given or both omitted", EnvTLSCert, EnvTLSKey)
	}

	c.LogLevel = resolveString(f.LogLevel, EnvLogLevel, defaultLogLevel)
	c.ResetPasskeys = f.ResetPasskeys

	// The flag replaces the environment rather than extending it: a stale variable must not widen the
	// allowlist of a deployment that switched to the flag.
	c.AllowedHosts = splitCSV(resolveString(f.AllowedHosts, EnvAllowedHosts, ""))

	c.EncryptionKey = os.Getenv(EnvEncryptionKey)
	if c.EncryptionKey == "" {
		return Config{}, fmt.Errorf("%s environment variable is not set", EnvEncryptionKey)
	}
	// Empty means "not given": the hosted index's URL belongs to the config package alone, so this
	// package never duplicates it and never decides the fallback itself.
	c.RegistryURL = resolveString("", EnvRegistryURL, "")
	// The manifest is the channel a newer binary is announced over, so its scheme is checked at boot.
	c.UpdateManifestURL, err = resolveUpdateURL(os.Getenv(EnvUpdateURL))
	if err != nil {
		return Config{}, err
	}
	c.DisableUpdates = resolveDisable(EnvDisableUpdates, &c.Warnings)
	c.RestrictMCP = isOne(EnvRestrictMCP)
	c.RestrictStatReset = isOne(EnvRestrictStatReset)
	c.AllowPairingLogin = isOne(EnvAllowPairingLogin)
	c.AllowPrivateSubmoduleHosts = isOne(envAllowPrivateSubmoduleHosts)
	c.ExtMountRoots = splitPathList(os.Getenv(EnvExtMountRoots))
	c.AgentPath = resolveString("", EnvAgentPath, "")
	c.RunscPath = resolveString("", EnvRunscPath, "")
	c.NetrelayPath = resolveString("", EnvNetrelayPath, "")
	if c.NetrelayPath != "" {
		if info, err := os.Stat(c.NetrelayPath); err != nil {
			return Config{}, fmt.Errorf("%s=%q: %w", EnvNetrelayPath, c.NetrelayPath, err)
		} else if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return Config{}, fmt.Errorf("%s=%q is not an executable file", EnvNetrelayPath, c.NetrelayPath)
		}
	}
	c.BuildRunscPath = resolveString("", EnvBuildRunscPath, "")
	if c.BuildRunscPath != "" {
		if info, err := os.Stat(c.BuildRunscPath); err != nil {
			return Config{}, fmt.Errorf("%s=%q: %w", EnvBuildRunscPath, c.BuildRunscPath, err)
		} else if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			return Config{}, fmt.Errorf("%s=%q is not an executable file", EnvBuildRunscPath, c.BuildRunscPath)
		}
	}
	if c.RunscPath != "" {
		if info, err := os.Stat(c.RunscPath); err != nil {
			return Config{}, fmt.Errorf("%s=%q: %w", EnvRunscPath, c.RunscPath, err)
		} else if info.IsDir() || info.Mode()&0o111 == 0 {
			return Config{}, fmt.Errorf("%s=%q is not an executable file", EnvRunscPath, c.RunscPath)
		}
	}
	c.SweepStaleContainersAtBoot = os.Getenv(EnvSkipSandboxSweep) == ""

	c.TrustProxy = isOne(EnvTrustProxy)
	c.DangerZone = isOne(EnvDangerZone)
	c.AllowRootFS = isOne(EnvAllowRootFS)
	c.GCDryRun = isOne(EnvGCDryRun)
	c.PProf = isOne(EnvPProf)

	c.LoginRateLimit = resolveRateLimit(os.Getenv(EnvLoginRateLimit), &c.Warnings)

	// A budget percentage that does not parse would silently decide how much of the machine MIKE takes,
	// so it is refused outright rather than warned into the default.
	c.MemoryBudgetPct, err = resolvePercent(os.Getenv(EnvMemoryBudgetPct))
	if err != nil {
		return Config{}, err
	}

	// The same reason as the budget percentage: this number decides how much disk a Dockerfile may
	// fill, so a typo refuses the boot rather than deciding it quietly.
	c.BuildOutputLimitMB, err = resolveBuildOutputLimitMB(os.Getenv(EnvBuildOutputLimitMB))
	if err != nil {
		return Config{}, err
	}

	c.BuildMaxConcurrent, err = resolveBuildMaxConcurrent(os.Getenv(EnvBuildMaxConcurrent))
	if err != nil {
		return Config{}, err
	}

	c.FileSizeLimitMB, err = resolveFileSizeLimitMB(f.FileSizeLimitMB, "--file-size-limit-mb", EnvFileSizeLimitMB, DefaultFileSizeLimitMB)
	if err != nil {
		return Config{}, err
	}

	// A switch set to anything but "1" stays closed, and says so: an operator who typed
	// MIKE_ALLOW_ROOT_FS=true and got the jail would otherwise discover it by being refused.
	for _, name := range []string{EnvAllowRootFS, EnvDangerZone, EnvTrustProxy, EnvGCDryRun, EnvPProf, EnvRestrictMCP, EnvRestrictStatReset, envAllowPrivateSubmoduleHosts, EnvAllowPairingLogin} {
		if v := os.Getenv(name); v != "" && v != "1" {
			c.Warnings = append(c.Warnings, fmt.Sprintf("%s=%q is not the exact value 1, so it does nothing; set %s=1 to enable it or unset it to keep the current behaviour", name, v, name))
		}
	}
	sortNames(c.Warnings)
	return c, nil
}

// WeakSecrets lists the secret variables that are set but shorter than the recommended length, so the
// operator hears about it at boot rather than in an incident. An unset secret is not "weak" — the boot
// already refused the ones that must be present. The result is sorted because it is printed as one
// block, and map order is not a thing to print in.
func (c *Config) WeakSecrets() []string {
	var weak []string
	for _, s := range []struct {
		name  string
		value string
	}{{EnvEncryptionKey, c.EncryptionKey}} {
		if s.value != "" && len(s.value) < MinSecretLength {
			weak = append(weak, s.name)
		}
	}
	sortNames(weak)
	return weak
}

// resolveString returns the first non-empty of the flag value, the named environment variable, and
// the fallback. A set-but-empty variable counts as unset: for MIKE_LISTEN the two readings of an
// empty value are "loopback" and "every interface", so the safe one wins.
func resolveString(flagValue, envName, fallback string) string {
	if flagValue != "" {
		return flagValue
	}
	if v := os.Getenv(envName); v != "" {
		return v
	}
	return fallback
}

// resolvePort resolves a TCP port the same way. flagName is only used to name the source in an
// error; a flag value is range-checked too, since --port 99999 parses and binds nothing.
func resolvePort(flagValue int, flagName, envName string, fallback int) (int, error) {
	if flagValue != 0 {
		if err := validatePort(flagValue, flagName); err != nil {
			return 0, err
		}
		return flagValue, nil
	}
	raw := os.Getenv(envName)
	if raw == "" {
		return fallback, nil
	}
	port, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a port number", envName, raw)
	}
	if err := validatePort(port, envName); err != nil {
		return 0, err
	}
	return port, nil
}

func validatePort(port int, what string) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("%s: port %d is outside 1-65535", what, port)
	}
	return nil
}

// resolveRateLimit accepts a positive integer budget and refuses everything else softly: the protection
// must survive a typo, so a bad value warns into *warnings and uses the default.
func resolveRateLimit(raw string, warnings *[]string) int {
	if raw == "" {
		return DefaultLoginRateLimit
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		*warnings = append(*warnings, fmt.Sprintf(
			"%s=%q is not a positive integer; using the default of %d requests/minute (login rate limiting cannot be disabled)",
			EnvLoginRateLimit, raw, DefaultLoginRateLimit))
		return DefaultLoginRateLimit
	}
	return n
}

// resolvePercent resolves a 1-100 percentage of installed RAM. An unset or empty variable is the
// default; anything else that does not parse, or parses outside the range, refuses the boot: the
// number decides how much of the machine MIKE may occupy, and a typo would decide it silently.
func resolvePercent(raw string) (int, error) {
	if raw == "" {
		return DefaultMemoryBudgetPct, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a percentage", EnvMemoryBudgetPct, raw)
	}
	if n < 1 || n > 100 {
		return 0, fmt.Errorf("%s: %d is outside 1-100", EnvMemoryBudgetPct, n)
	}
	return n, nil
}

// resolveBuildOutputLimitMB resolves the disk cap of one image build in megabytes. An unset or empty
// variable is the default; anything else that does not parse, or is not positive, refuses the boot — a
// cap of zero would be no cap at all, which is the thing the cap exists to prevent.
func resolveBuildOutputLimitMB(raw string) (int64, error) {
	if raw == "" {
		return DefaultBuildOutputLimitMB, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a number of megabytes", EnvBuildOutputLimitMB, raw)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s: %d is not a positive number of megabytes", EnvBuildOutputLimitMB, n)
	}
	return n, nil
}

// resolveBuildMaxConcurrent resolves how many image builds may run at once. An unset or empty variable, and
// `0`, are no bound; anything else that does not parse, or is negative, refuses the boot — a bound silently
// read as no bound is the failure this ladder exists to avoid.
func resolveBuildMaxConcurrent(raw string) (int, error) {
	if raw == "" {
		return DefaultBuildMaxConcurrent, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a number of builds", EnvBuildMaxConcurrent, raw)
	}
	if n < 0 {
		return 0, fmt.Errorf("%s: %d is not a number of builds to allow at once", EnvBuildMaxConcurrent, n)
	}
	return n, nil
}

// resolveFileSizeLimitMB resolves the file limit in megabytes. A zero flag is the absence and an unset or
// empty variable the default; anything else that does not parse, or is not positive, refuses the boot.
func resolveFileSizeLimitMB(flagValue int64, flagName, envName string, fallback int64) (int64, error) {
	if flagValue != 0 {
		if flagValue < 0 {
			return 0, fmt.Errorf("%s: %d is not a positive number of megabytes", flagName, flagValue)
		}
		return flagValue, nil
	}
	raw := os.Getenv(envName)
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q is not a number of megabytes", envName, raw)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s: %d is not a positive number of megabytes", envName, n)
	}
	return n, nil
}

// FileSizeLimitBytes is FileSizeLimitMB as the byte count the routes compare against. A zero or negative
// limit is the absence of a decision, not a cap of zero: a Config assembled without walking the ladder
// takes the default ceiling.
func (c *Config) FileSizeLimitBytes() int64 {
	if c.FileSizeLimitMB <= 0 {
		return DefaultFileSizeLimitBytes
	}
	return c.FileSizeLimitMB << 20
}

// FileSizeLimitMegabytes is the figure a refusal quotes, derived from the bytes the route compared.
func (c *Config) FileSizeLimitMegabytes() int64 { return c.FileSizeLimitBytes() >> 20 }

// isOne is the shape of an opt-in switch: only the exact value "1" turns it on. A truthy-looking
// typo (true, yes, on) is not the opt-in it was meant to be, and a set-but-empty value keeps the
// safe behaviour.
func isOne(envName string) bool { return os.Getenv(envName) == "1" }

// providerKeys captures the key family once, so a providers file's api_key_env resolves against what this
// process started with. A set-but-empty member is kept: the file named that variable, so an empty one is a
// mistake to report by name rather than the same thing as an unset one.
func providerKeys() map[string]string {
	out := map[string]string{}
	for _, kv := range os.Environ() {
		if name, value, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, EnvProviderKeyPrefix) {
			out[name] = value
		}
	}
	return out
}

// resolveDisable reads a switch whose only job is to turn a capability off. It follows the opt-in shape —
// only the exact value "1" disables, a set-but-empty value means unset — and says out loud when a
// truthy-looking value disabled nothing, because that is the failure this switch exists to prevent. "0" is
// the switch's own off spelling, so it disables nothing quietly.
func resolveDisable(envName string, warnings *[]string) bool {
	raw := os.Getenv(envName)
	switch raw {
	case "", "0":
		return false
	case "1":
		return true
	}
	*warnings = append(*warnings, fmt.Sprintf("%s=%q is not the exact value 1, so it disables nothing; set it to 1 to disable, or unset it to leave the decision to Settings", envName, raw))
	return false
}

// resolveUpdateURL accepts the release manifest's location. HTTPS is required because the manifest is the
// channel a newer binary is announced over; plain HTTP only on loopback.
func resolveUpdateURL(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("%s=%q is not a URL", EnvUpdateURL, raw)
	}
	host := u.Hostname()
	loopback := types.IsLoopbackHost(host)
	switch {
	case u.Scheme == "https":
		return raw, nil
	case u.Scheme == "http" && loopback:
		return raw, nil
	default:
		return "", fmt.Errorf("%s=%q must be https (http is accepted only on loopback)", EnvUpdateURL, raw)
	}
}

// listenAddr builds the server listen address from a listen address and port.
// An empty address means loopback; "0.0.0.0"/"::" are the explicit
// all-interfaces escape hatch (a bare ":port" covers both families).
func listenAddr(listen string, port int) string {
	switch listen {
	case "":
		return net.JoinHostPort(defaultListenAddr, strconv.Itoa(port))
	case "0.0.0.0", "::":
		return fmt.Sprintf(":%d", port)
	default:
		return net.JoinHostPort(listen, strconv.Itoa(port))
	}
}

// IsLoopbackAddr reports whether a listen address accepts connections from the
// loopback interface only. "" is the default (loopback); an explicit
// "0.0.0.0"/"::" or any routable address is not.
func IsLoopbackAddr(listen string) bool {
	b := strings.TrimSpace(listen)
	if b == "" || strings.EqualFold(b, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(b, "[]"))
	return ip != nil && ip.IsLoopback()
}

// splitList drops blanks and padding from a separated list. Which separator a variable uses differs
// per variable; the dropping does not, and the splitting lives here so a consumer receives entries,
// not a string each of them re-splits its own way.
func splitList(raw string, split func(string) []string) []string {
	var out []string
	for _, part := range split(raw) {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// splitCSV parses a comma-separated list.
func splitCSV(raw string) []string {
	return splitList(raw, func(s string) []string { return strings.Split(s, ",") })
}

// splitPathList splits an os.PathList-separated value.
func splitPathList(raw string) []string {
	return splitList(raw, filepath.SplitList)
}

// sortNames is an insertion sort over the two-name list WeakSecrets can return. Sorting keeps the boot
// warning's order stable without importing "sort" for two elements.
func sortNames(names []string) {
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
}
