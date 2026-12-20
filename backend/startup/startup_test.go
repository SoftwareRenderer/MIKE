package startup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/config"
	"mike/backend/fsutil"
	"mike/backend/git"
	"mike/backend/tls"
	"mike/backend/updates"
	"mike/pkg/logging"
)

// probeEnv is the test-only variable the ladder tests set. Nothing in production reads it.
const probeEnv = "MIKE_RESOLVE_STRING_TEST"

func TestResolveStringPrecedence(t *testing.T) {
	t.Setenv(probeEnv, "")

	// Nothing set: the fallback.
	os.Unsetenv(probeEnv)
	if got := resolveString("", probeEnv, "fallback"); got != "fallback" {
		t.Errorf("unset env = %q, want fallback", got)
	}
	// A set-but-empty variable means unset, so an accidental MIKE_LISTEN= cannot silently become
	// "all interfaces".
	os.Setenv(probeEnv, "")
	if got := resolveString("", probeEnv, "fallback"); got != "fallback" {
		t.Errorf("empty env = %q, want fallback", got)
	}
	os.Setenv(probeEnv, "from-env")
	if got := resolveString("", probeEnv, "fallback"); got != "from-env" {
		t.Errorf("env = %q, want from-env", got)
	}
	if got := resolveString("from-flag", probeEnv, "fallback"); got != "from-flag" {
		t.Errorf("flag = %q, want from-flag (flag must beat env)", got)
	}
}

func TestResolvePort(t *testing.T) {
	const env = "MIKE_RESOLVE_PORT_TEST"
	t.Cleanup(func() { os.Unsetenv(env) })

	tests := []struct {
		name      string
		flagValue int
		envValue  string
		want      string // "" means the resolved number, otherwise a substring of the error
		port      int
	}{
		{name: "nothing set falls back", envValue: "", port: 3000},
		{name: "flag wins", flagValue: 8080, envValue: "9090", port: 8080},
		{name: "env is parsed", envValue: "9090", port: 9090},
		// A non-numeric port is refused rather than replaced by the fallback.
		{name: "non-numeric env is refused", envValue: "tcp3000", port: 0},
		{name: "zero env is refused", envValue: "0", port: 0},
		{name: "negative env is refused", envValue: "-1", port: 0},
		{name: "above range env is refused", envValue: "70000", port: 0},
		{name: "above range flag is refused", flagValue: 70000, port: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envValue == "" {
				os.Unsetenv(env)
			} else {
				os.Setenv(env, tc.envValue)
			}
			got, err := resolvePort(tc.flagValue, "--port", env, 3000)
			if tc.port == 0 {
				if err == nil {
					t.Fatalf("resolvePort(%d, %q) = %d, want an error", tc.flagValue, tc.envValue, got)
				}
				if !strings.Contains(err.Error(), env) && !strings.Contains(err.Error(), "--port") {
					t.Errorf("error %q must name the source it came from", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolvePort(%d, %q): %v", tc.flagValue, tc.envValue, err)
			}
			if got != tc.port {
				t.Errorf("resolvePort(%d, %q) = %d, want %d", tc.flagValue, tc.envValue, got, tc.port)
			}
		})
	}
}

// TestLogLevelResolution pins the --log-level / MIKE_LOG_LEVEL ladder as Resolve answers it, and that a
// non-level value is one the boot must not hand to the logger — a typo must not silently cost the
// operator the log.
func TestLogLevelResolution(t *testing.T) {
	tests := []struct {
		name      string
		flagValue string
		envValue  string
		envSet    bool
		want      string // the level the resolved config carries
		wantErr   bool
	}{
		{name: "nothing set defaults to info", want: "info"},
		{name: "env wins over default", envValue: "debug", envSet: true, want: "debug"},
		{name: "flag wins over env", flagValue: "warn", envValue: "debug", envSet: true, want: "warn"},
		{name: "set-but-empty env means unset", envValue: "", envSet: true, want: "info"},
		{name: "typo is refused, not defaulted", envValue: "verbose", envSet: true, want: "verbose", wantErr: true},
		{name: "numeric level is refused", envValue: "0", envSet: true, want: "0", wantErr: true},
		{name: "flag typo is refused too", flagValue: "notice", want: "notice", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearResolverEnv(t)
			if tt.envSet {
				t.Setenv(EnvLogLevel, tt.envValue)
			}
			c, err := resolveWithKey(t, Flags{LogLevel: tt.flagValue})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if c.LogLevel != tt.want {
				t.Fatalf("Config.LogLevel = %q, want %q", c.LogLevel, tt.want)
			}
			_, err = logging.ParseLevel(c.LogLevel)
			if tt.wantErr && err == nil {
				t.Errorf("ParseLevel(%q) accepted a value that is not a level; startup must refuse", c.LogLevel)
			}
			if !tt.wantErr && err != nil {
				t.Errorf("ParseLevel(%q) rejected a valid level: %v", c.LogLevel, err)
			}
		})
	}
}

// resolverEnv is every variable the ladder reads. A defaults test measures what the resolver produces
// when nothing is set, so it must not inherit the operator's own environment; clearing a variable is the
// documented spelling of unset.
var resolverEnv = []string{
	EnvPort, EnvListen, EnvDataDir, EnvWorktreesDir, EnvFrontendDist, EnvAllowedHosts,
	EnvLogLevel, EnvEncryptionKey, EnvRegistryURL, EnvExtMountRoots,
	EnvAgentPath, EnvRunscPath, EnvNetrelayPath, EnvBuildRunscPath, EnvSkipSandboxSweep, EnvTrustProxy, EnvLoginRateLimit, EnvAllowRootFS,
	EnvDangerZone, EnvGCDryRun, EnvPProf, EnvMemoryBudgetPct, EnvUpdateURL, EnvDisableUpdates,
	EnvRestrictMCP, EnvRestrictStatReset, EnvTLSCert, EnvTLSKey, EnvBuildOutputLimitMB,
	EnvBuildMaxConcurrent,
	EnvFileSizeLimitMB, EnvAllowPairingLogin, envAllowPrivateSubmoduleHosts, EnvProvidersFile,
}

func clearResolverEnv(t testing.TB) {
	t.Helper()
	for _, name := range resolverEnv {
		t.Setenv(name, "")
	}
	// The provider key family is a prefix rather than a list, so the operator's own environment is walked
	// for it: a captured key would otherwise make a defaults test depend on the host that runs it.
	for _, kv := range os.Environ() {
		if name, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(name, EnvProviderKeyPrefix) {
			t.Setenv(name, "")
		}
	}
}

// mustResolve resolves with the encryption key present, which every real boot requires; a test that
// wants the failure asks for it by name. It clears nothing: a fixture that sets a variable and then
// resolves must keep what it set.
func mustResolve(t *testing.T, f Flags) Config {
	t.Helper()
	t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
	c, err := Resolve(f)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return c
}

// Resolve is the only place the ladder runs, so the fields a consumer reads must come from it —
// including the ones whose default is not obvious (loopback, ./data, the login budget).
func TestResolveDefaults(t *testing.T) {
	clearResolverEnv(t)
	c := mustResolve(t, Flags{})
	if c.Addr != "127.0.0.1:3000" {
		t.Errorf("Addr = %q, want 127.0.0.1:3000 (loopback by default: the API is RCE-complete)", c.Addr)
	}
	if c.DataDir != "./data" || !strings.HasSuffix(c.DBPath, "kanban.db") {
		t.Errorf("DataDir = %q, DBPath = %q", c.DataDir, c.DBPath)
	}
	if want := filepath.Join("./data", DefaultProvidersFileName); c.ProvidersFile != want {
		t.Errorf("ProvidersFile = %q, want the default location %q", c.ProvidersFile, want)
	}
	if c.ProvidersFileExplicit {
		t.Error("a provider file nobody named is not explicit, so its absence leaves the settings open")
	}
	if len(c.ProviderKeys) != 0 {
		t.Errorf("ProviderKeys = %v, want none captured", c.ProviderKeys)
	}
	if c.LoginRateLimit != DefaultLoginRateLimit {
		t.Errorf("LoginRateLimit = %d, want %d", c.LoginRateLimit, DefaultLoginRateLimit)
	}
	if c.MemoryBudgetPct != DefaultMemoryBudgetPct {
		t.Errorf("MemoryBudgetPct = %d, want %d", c.MemoryBudgetPct, DefaultMemoryBudgetPct)
	}
	if c.DangerZone || c.AllowRootFS || c.TrustProxy || c.PProf || c.GCDryRun || c.RestrictMCP || c.RestrictStatReset {
		t.Error("every switch must default to off")
	}
	if len(c.Warnings) != 0 {
		t.Errorf("a clean environment produces no warnings, got %v", c.Warnings)
	}
}

// The provider file is the one setting whose absence answers two different questions, so which decision
// the path carries has to survive resolution: an operator-named file that cannot be read stops the boot,
// while the default location staying absent means the provider settings are open.
func TestProvidersFileResolvesFlagOverEnvironment(t *testing.T) {
	cases := []struct {
		name    string
		env     string
		flag    string
		want    string
		wantSet bool
	}{
		{name: "nothing set", want: filepath.Join("./data", DefaultProvidersFileName)},
		{name: "the variable", env: "/etc/mike/providers.json", want: "/etc/mike/providers.json", wantSet: true},
		{name: "the flag", flag: "/flag/providers.json", want: "/flag/providers.json", wantSet: true},
		{name: "flag wins", env: "/etc/mike/providers.json", flag: "/flag/providers.json", want: "/flag/providers.json", wantSet: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearResolverEnv(t)
			t.Setenv(EnvProvidersFile, tc.env)
			c := mustResolve(t, Flags{ProvidersFile: tc.flag})
			if c.ProvidersFile != tc.want {
				t.Errorf("ProvidersFile = %q, want %q", c.ProvidersFile, tc.want)
			}
			if c.ProvidersFileExplicit != tc.wantSet {
				t.Errorf("ProvidersFileExplicit = %v, want %v", c.ProvidersFileExplicit, tc.wantSet)
			}
		})
	}
}

// A provider key's home is the operator's environment, and the file names it by its whole variable name.
// The family is captured once here so the loader never reads a variable at request time; a set-but-empty
// member is kept, because the file asked for that name and an empty secret is a mistake to report.
func TestProviderKeyFamilyIsCapturedOnce(t *testing.T) {
	clearResolverEnv(t)
	t.Setenv(EnvProviderKeyPrefix+"OPENROUTER", "sk-or-test")
	t.Setenv(EnvProviderKeyPrefix+"EMPTY", "")
	t.Setenv("UNRELATED_KEY", "not-mine")
	c := mustResolve(t, Flags{})

	if got := c.ProviderKeys[EnvProviderKeyPrefix+"OPENROUTER"]; got != "sk-or-test" {
		t.Errorf("%s = %q, want the value the environment holds", EnvProviderKeyPrefix+"OPENROUTER", got)
	}
	v, ok := c.ProviderKeys[EnvProviderKeyPrefix+"EMPTY"]
	if !ok || v != "" {
		t.Errorf("an empty family member reads present-%v value %q, want present and empty so the loader can name it", ok, v)
	}
	if _, ok := c.ProviderKeys["UNRELATED_KEY"]; ok {
		t.Error("the capture took a variable outside the family")
	}

	// The snapshot is a snapshot: what the process started with is what a request gets.
	t.Setenv(EnvProviderKeyPrefix+"OPENROUTER", "sk-or-swapped")
	if got := c.ProviderKeys[EnvProviderKeyPrefix+"OPENROUTER"]; got != "sk-or-test" {
		t.Errorf("ProviderKeys moved to %q after resolution; the capture must hold what boot saw", got)
	}
}

func TestTLSCertificatePairResolvesFlagOverEnvironment(t *testing.T) {
	cases := []struct {
		name              string
		envCert, envKey   string
		flags             Flags
		wantCert, wantKey string
	}{
		{name: "both variables", envCert: "/env/mike.crt", envKey: "/env/mike.key", wantCert: "/env/mike.crt", wantKey: "/env/mike.key"},
		{name: "both flags", envCert: "/env/mike.crt", envKey: "/env/mike.key",
			flags: Flags{TLSCertPath: "/flag/mike.crt", TLSKeyPath: "/flag/mike.key"}, wantCert: "/flag/mike.crt", wantKey: "/flag/mike.key"},
		{name: "each flag replaces only its own variable", envCert: "/env/mike.crt", envKey: "/env/mike.key",
			flags: Flags{TLSCertPath: "/flag/mike.crt"}, wantCert: "/flag/mike.crt", wantKey: "/env/mike.key"},
		{name: "unset means the local CA", wantCert: "", wantKey: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearResolverEnv(t)
			t.Setenv(EnvTLSCert, tc.envCert)
			t.Setenv(EnvTLSKey, tc.envKey)
			c := mustResolve(t, tc.flags)
			if c.TLSCertPath != tc.wantCert || c.TLSKeyPath != tc.wantKey {
				t.Errorf("pair = (%q, %q), want (%q, %q)", c.TLSCertPath, c.TLSKeyPath, tc.wantCert, tc.wantKey)
			}
		})
	}
}

// The registry index is a variable, not a stored column; MIKE_EXT_MOUNT_ROOTS is a path list.
func TestResolveListsAndURLs(t *testing.T) {
	t.Setenv(EnvRegistryURL, "file:///tmp/registry.json")
	t.Setenv(EnvExtMountRoots, "/srv/a"+string(os.PathListSeparator)+string(os.PathListSeparator)+" /srv/b ")
	c := mustResolve(t, Flags{})
	if c.RegistryURL != "file:///tmp/registry.json" {
		t.Errorf("RegistryURL = %q", c.RegistryURL)
	}
	want := []string{"/srv/a", "/srv/b"}
	if strings.Join(c.ExtMountRoots, ",") != strings.Join(want, ",") {
		t.Errorf("ExtMountRoots = %q, want %q (blanks and padding are not roots)", c.ExtMountRoots, want)
	}
}

// --allowed-hosts overrides MIKE_ALLOWED_HOSTS rather than extending it, and the entries arrive
// split: a middleware that re-split the raw string would be a second copy of the rule.
func TestResolveAllowedHosts(t *testing.T) {
	t.Setenv(EnvAllowedHosts, "a.example, b.example")
	c := mustResolve(t, Flags{})
	if strings.Join(c.AllowedHosts, ",") != "a.example,b.example" {
		t.Errorf("AllowedHosts = %q", c.AllowedHosts)
	}
	c = mustResolve(t, Flags{AllowedHosts: "proxy.example"})
	if strings.Join(c.AllowedHosts, ",") != "proxy.example" {
		t.Errorf("flag must replace the environment, got %q", c.AllowedHosts)
	}
}

// WeakSecrets is the boot's line about a secret shorter than MinSecretLength. It reports in a fixed
// order (the warning is one block the operator reads, and map order is not a thing to print in), it
// ignores an unset secret (resolution refuses the ones that must be present).
func TestWeakSecrets(t *testing.T) {
	tests := []struct {
		name     string
		encKey   string
		wantWeak []string
	}{
		{name: "strong", encKey: "strong-enough-key", wantWeak: nil},
		{name: "exactly 8 chars is ok", encKey: "12345678", wantWeak: nil},
		{name: "exactly 7 chars is weak", encKey: "1234567", wantWeak: []string{EnvEncryptionKey}},
		{name: "empty secret is ignored", wantWeak: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{EncryptionKey: tc.encKey}
			got := c.WeakSecrets()
			if strings.Join(got, ",") != strings.Join(tc.wantWeak, ",") {
				t.Errorf("WeakSecrets = %v, want %v", got, tc.wantWeak)
			}
		})
	}
}

// Two spellings of one variable is how a documented flag ends up doing nothing. A consumer keeps its
// own constant only where the name appears in a refusal it prints, so this is the seam that holds
// the few remaining pairs together.
func TestEnvNamesMatchTheirOwners(t *testing.T) {
	if fsutil.AllowRootFSEnv != EnvAllowRootFS {
		t.Errorf("fsutil.AllowRootFSEnv = %q, startup says %q", fsutil.AllowRootFSEnv, EnvAllowRootFS)
	}
	if updates.EnvDisableUpdates != EnvDisableUpdates {
		t.Errorf("updates.EnvDisableUpdates = %q, startup says %q", updates.EnvDisableUpdates, EnvDisableUpdates)
	}
	if config.EnvRestrictMCP != EnvRestrictMCP {
		t.Errorf("config.EnvRestrictMCP = %q, startup says %q", config.EnvRestrictMCP, EnvRestrictMCP)
	}
	if config.EnvRestrictStatReset != EnvRestrictStatReset {
		t.Errorf("config.EnvRestrictStatReset = %q, startup says %q", config.EnvRestrictStatReset, EnvRestrictStatReset)
	}
	if tls.EnvTLSCert != EnvTLSCert {
		t.Errorf("tls.EnvTLSCert = %q, startup says %q", tls.EnvTLSCert, EnvTLSCert)
	}
	if tls.EnvTLSKey != EnvTLSKey {
		t.Errorf("tls.EnvTLSKey = %q, startup says %q", tls.EnvTLSKey, EnvTLSKey)
	}
	if git.AllowPrivateSubmoduleHostsEnv != envAllowPrivateSubmoduleHosts {
		t.Errorf("git.AllowPrivateSubmoduleHostsEnv = %q, startup says %q", git.AllowPrivateSubmoduleHostsEnv, envAllowPrivateSubmoduleHosts)
	}
}

// The manifest's URL is decided at boot, and a value that cannot be used refuses the boot rather than
// surfacing as a failed check weeks later. Plain HTTP survives only on loopback.
func TestUpdateManifestURLIsResolvedAtBoot(t *testing.T) {
	cases := []struct {
		value   string
		want    string
		wantErr bool
	}{
		{value: "", want: ""},
		{value: "https://getmike.dev/download/version.json", want: "https://getmike.dev/download/version.json"},
		{value: "https://mirror.example/version.json", want: "https://mirror.example/version.json"},
		{value: "http://127.0.0.1:8080/version.json", want: "http://127.0.0.1:8080/version.json"},
		{value: "http://localhost:8080/version.json", want: "http://localhost:8080/version.json"},
		{value: "http://[::1]:8080/version.json", want: "http://[::1]:8080/version.json"},
		{value: "http://getmike.dev/download/version.json", wantErr: true},
		{value: "ftp://getmike.dev/download/version.json", wantErr: true},
		{value: "getmike.dev/download/version.json", wantErr: true},
		{value: "://", wantErr: true},
		{value: "https:///no-host", wantErr: true},
	}
	for _, tc := range cases {
		t.Run("MIKE_UPDATE_URL="+tc.value, func(t *testing.T) {
			clearResolverEnv(t)
			t.Setenv(EnvUpdateURL, tc.value)
			c, err := resolveWithKey(t, Flags{})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Resolve accepted %q (UpdateManifestURL=%q)", tc.value, c.UpdateManifestURL)
				}
				if !strings.Contains(err.Error(), EnvUpdateURL) {
					t.Errorf("refusal %q does not name %s", err, EnvUpdateURL)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if c.UpdateManifestURL != tc.want {
				t.Errorf("UpdateManifestURL = %q, want %q", c.UpdateManifestURL, tc.want)
			}
		})
	}
}

// resolveWithKey is mustResolve for a test that reads the error.
func resolveWithKey(t *testing.T, f Flags) (Config, error) {
	t.Helper()
	t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
	return Resolve(f)
}
