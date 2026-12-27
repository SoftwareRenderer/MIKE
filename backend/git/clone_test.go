package git

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// makeCloneSource creates a temporary non-bare git repository with `commits` commits of a growing file, enough
// objects for git to emit "Receiving objects" progress lines.
func makeCloneSource(t *testing.T, path string, commits int) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir source: %v", err)
	}
	initGitRepo(t, path)
	for i := 0; i < commits; i++ {
		line := fmt.Sprintf("line %d %s", i, strings.Repeat("x", 1020))
		writeFile(t, path, "data.txt", line)
		runGit(t, path, "add", "data.txt")
		runGit(t, path, "commit", "-m", "commit")
	}
}

// TestCloneArgs pins the argv used for every clone: the transport lockdown (-c protocol.ext.allow=never) must
// come before the `clone` subcommand, so the process that parses the caller's URL is the one that carries it.
func TestCloneArgs(t *testing.T) {
	args := CloneArgs("https://example.com/x/y.git", "/tmp/dst")

	cloneIdx, cfgIdx := -1, -1
	for i, a := range args {
		if a == "clone" && cloneIdx == -1 {
			cloneIdx = i
		}
		if a == "-c" {
			cfgIdx = i
		}
	}
	if cloneIdx == -1 {
		t.Fatalf("args missing `clone` subcommand: %v", args)
	}
	if cfgIdx == -1 {
		t.Fatalf("args missing `-c` config override: %v", args)
	}
	if cfgIdx > cloneIdx {
		t.Errorf("`-c protocol.ext.allow=never` must precede `clone`, got %v", args)
	}
	if cfgIdx+1 >= len(args) || args[cfgIdx+1] != "protocol.ext.allow=never" {
		t.Errorf("expected `-c protocol.ext.allow=never`, got %v", args)
	}
	if args[len(args)-2] != "https://example.com/x/y.git" || args[len(args)-1] != "/tmp/dst" {
		t.Errorf("src/dst not passed last in order: %v", args)
	}
	if !slices.Contains(args, "--progress") {
		t.Errorf("progress reporting lost: %v", args)
	}
}

// A clone answers in two shapes, and each is a caller the other breaks: a watched clone streams
// `Receiving objects` percentages that must arrive in order and end at 100, and an unwatched clone
// (a local path, hardlinked, emitting no progress at all) must not be handed a callback that never
// fires nor one that panics. Both must leave a repository behind.
func TestCloneAnswersWatchedAndUnwatchedCallers(t *testing.T) {
	tmp := t.TempDir()
	// A file:// URL goes through the normal upload-pack protocol, so git emits progress lines;
	// a plain local path uses git's hardlink optimization and emits none — the two shapes.
	srcDir := filepath.Join(tmp, "source")
	makeCloneSource(t, srcDir, 20)

	for _, tc := range []struct {
		name    string
		src     func(t *testing.T) string
		watched bool
	}{
		{"watched over file://", func(*testing.T) string { return "file://" + srcDir }, true},
		{
			"unwatched from a local path",
			func(t *testing.T) string {
				local := filepath.Join(t.TempDir(), "hardlinked-source")
				makeCloneSource(t, local, 3)
				return local
			},
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dst := filepath.Join(tmp, "workspace", tc.name)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatalf("mkdir workspace: %v", err)
			}

			var events []int
			var phases []string
			progress := func(report CloneProgress) { events = append(events, report.Percent) }
			phase := func(name string) { phases = append(phases, name) }
			if !tc.watched {
				progress = nil
				phase = nil
			}
			out, err := CloneContextWithProgress(t.Context(), tc.src(t), dst, progress, phase)
			if err != nil {
				t.Fatalf("clone: %v (output: %s)", err, out)
			}
			if !IsGitRepo(dst) {
				t.Fatal("clone target is not a git repository")
			}
			if !tc.watched {
				return
			}
			if len(events) == 0 {
				t.Fatalf("no progress events reported (output: %q)", out)
			}
			for i, pct := range events {
				if pct < 0 || pct > 100 {
					t.Fatalf("progress out of range: %d", pct)
				}
				if i > 0 && pct < events[i-1] {
					t.Fatalf("progress decreased: %v", events)
				}
			}
			if events[len(events)-1] != 100 {
				t.Fatalf("final progress = %d, want 100 (events: %v)", events[len(events)-1], events)
			}
			if len(phases) == 0 {
				t.Fatalf("no phase named during the clone (output: %q)", out)
			}
			for i, name := range phases {
				if !slices.Contains(clonePhases, name) {
					t.Fatalf("a phase outside the whitelist reached the caller: %q (%v)", name, phases)
				}
				if i > 0 && phases[i-1] == name {
					t.Fatalf("phase %q reported twice in a row (events: %v)", name, phases)
				}
			}
		})
	}
}

func TestParseCloneProgressReadsReceivedBytesAndRate(t *testing.T) {
	tests := []struct {
		name        string
		segment     string
		percent     int
		received    int64
		rate        int64
		hasReceived bool
		hasRate     bool
	}{
		{
			name:        "binary units",
			segment:     "Receiving objects:  42% (123/456), 1.5 MiB | 2.25 MiB/s",
			percent:     42,
			received:    1572864,
			rate:        2359296,
			hasReceived: true,
			hasRate:     true,
		},
		{
			name:        "bytes and a finished line",
			segment:     "Receiving objects: 100% (456/456), 512 KiB | 100 B/s, done.",
			percent:     100,
			received:    524288,
			rate:        100,
			hasReceived: true,
			hasRate:     true,
		},
		{
			name:        "decimal units",
			segment:     "Receiving objects:  10% (10/100), 1.5 MB | 2 KB/s",
			percent:     10,
			received:    1500000,
			rate:        2000,
			hasReceived: true,
			hasRate:     true,
		},
		{
			name:    "percentage only",
			segment: "Receiving objects:  10% (10/100)",
			percent: 10,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			progress, ok := parseCloneProgress(tt.segment)
			if !ok {
				t.Fatal("progress segment was not recognized")
			}
			if progress.Percent != tt.percent {
				t.Errorf("percent = %d, want %d", progress.Percent, tt.percent)
			}
			if tt.hasReceived {
				if progress.ReceivedBytes == nil || *progress.ReceivedBytes != tt.received {
					t.Errorf("received bytes = %v, want %d", progress.ReceivedBytes, tt.received)
				}
			} else if progress.ReceivedBytes != nil {
				t.Errorf("received bytes = %v, want nil", *progress.ReceivedBytes)
			}
			if tt.hasRate {
				if progress.BytesPerSecond == nil || *progress.BytesPerSecond != tt.rate {
					t.Errorf("bytes per second = %v, want %d", progress.BytesPerSecond, tt.rate)
				}
			} else if progress.BytesPerSecond != nil {
				t.Errorf("bytes per second = %v, want nil", *progress.BytesPerSecond)
			}
		})
	}

	if _, ok := parseCloneProgress("remote: Receiving objects: 42% (123/456), 1.5 MiB | 2.25 MiB/s"); ok {
		t.Error("a repository line was accepted as clone progress")
	}
}

func TestCloneContextWithProgressReportsTransferMeasurements(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "source")
	makeCloneSource(t, src, 20)
	dst := filepath.Join(tmp, "dst")

	var updates []CloneProgress
	out, err := CloneContextWithProgress(t.Context(), "file://"+src, dst, func(progress CloneProgress) {
		updates = append(updates, progress)
	}, nil)
	if err != nil {
		t.Fatalf("clone: %v (output: %s)", err, out)
	}

	var sawReceived, sawRate bool
	for _, progress := range updates {
		if progress.ReceivedBytes != nil {
			sawReceived = true
			if *progress.ReceivedBytes <= 0 {
				t.Errorf("received bytes = %d, want a positive measurement", *progress.ReceivedBytes)
			}
		}
		if progress.BytesPerSecond != nil {
			sawRate = true
			if *progress.BytesPerSecond <= 0 {
				t.Errorf("bytes per second = %d, want a positive measurement", *progress.BytesPerSecond)
			}
		}
	}
	// Git can omit transfer measurements for a local clone. Require them only when Git printed them;
	// the parser cases above pin their decoded values.
	if strings.Contains(out, "|") && (!sawReceived || !sawRate) {
		t.Fatalf("clone did not report both measurements (received=%v rate=%v; output: %q)", sawReceived, sawRate, out)
	}
}

// TestCloneEnv pins the clone environment: no interactive credential prompt, plus an explicit transport
// allowlist so helper transports (ext:, fd:, …) are refused even on a host whose git config enables them.
func TestCloneEnv(t *testing.T) {
	env := CloneEnv()

	if !slices.Contains(env, "GIT_TERMINAL_PROMPT=0") {
		t.Errorf("GIT_TERMINAL_PROMPT=0 missing from clone env: %v", env)
	}
	if !slices.Contains(env, "GIT_ALLOW_PROTOCOL=http:https:git:ssh:file") {
		// The list is written out, not rebuilt from CloneAllowedProtocols: the same constant
		// proves nothing about itself, and a helper transport reaching this string is the
		// failure this function exists to catch.
		t.Errorf("GIT_ALLOW_PROTOCOL must be exactly http:https:git:ssh:file, got %v", env)
	}
	// The allowlist must not silently grow a helper transport.
	for _, p := range CloneAllowedProtocols {
		switch p {
		case "ext", "fd", "python", "rc", "internal":
			t.Errorf("helper transport %q must not be allowed", p)
		}
	}
}

// TestSubmoduleEnvRefusesRedirects holds that a submodule's URL is repository-chosen text, so the address
// the URL screen refused is reachable through a redirect from an address it passed. git follows the initial
// request's redirect unless told not to, and a `-c` on the `git submodule` command line never reaches the
// clone git spawns for the child — only the environment does.
func TestSubmoduleEnvRefusesRedirects(t *testing.T) {
	// Ambient config entries must not survive into the child's fence.
	t.Setenv("GIT_CONFIG_COUNT", "100")
	t.Setenv("GIT_CONFIG_KEY_0", "safe.directory")
	t.Setenv("GIT_CONFIG_VALUE_0", "/tmp/operator")
	t.Setenv("GIT_CONFIG_KEY_99", "http.followRedirects")
	t.Setenv("GIT_CONFIG_VALUE_99", "true")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	env := submoduleEnv(nil)
	for _, want := range []string{
		"GIT_CONFIG_KEY_5=http.followRedirects",
		"GIT_CONFIG_VALUE_5=false",
		"GIT_ALLOW_PROTOCOL=http:https:git:ssh",
	} {
		if !slices.Contains(env, want) {
			t.Errorf("submoduleEnv() missing %q; full environment:\n%v", want, env)
		}
	}

	got := make(map[string]string)
	keys := 0
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		got[name] = value
		if strings.HasPrefix(name, "GIT_CONFIG_KEY_") {
			keys++
		}
	}
	wantCount := len(fenceConfigs) + len(submodulePinned)
	if keys != wantCount || got["GIT_CONFIG_COUNT"] != fmt.Sprintf("%d", wantCount) {
		t.Errorf("submoduleEnv() config fence has %d keys and count %q, want %d; environment:\n%v", keys, got["GIT_CONFIG_COUNT"], wantCount, env)
	}
	for _, name := range []string{"GIT_CONFIG_KEY_99", "GIT_CONFIG_VALUE_99"} {
		if _, ok := got[name]; ok {
			t.Errorf("inherited %s reached the child: %v", name, env)
		}
	}

	// Verify git's resolved value with the child environment.
	cmd := Command(t.TempDir(), "config", "--get", "http.followRedirects")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "false" {
		t.Errorf("git resolved http.followRedirects to %q (error %v), want false; environment:\n%v", out, err, env)
	}
}

// TestClone_HostileEnvironment shows the restriction does not depend on the host's git config: even when the
// environment opens GIT_ALLOW_PROTOCOL to the `ext` helper and an earlier `-c protocol.ext.allow=always` is
// present, the flags CloneArgs and CloneEnv add win and `ext::` never executes.
func TestClone_HostileEnvironment(t *testing.T) {
	tmp := t.TempDir()
	canary := filepath.Join(tmp, "pwned")

	// A later -c wins in git, so MIKE's `protocol.ext.allow=never` (from CloneArgs) overrides the hostile one
	// placed ahead of it.
	args := append([]string{"-c", "protocol.ext.allow=always"}, CloneArgs("ext::sh -c 'touch "+canary+"'", filepath.Join(tmp, "dst"))...)
	cmd := Command("", args...)
	// Go keeps the last duplicate of an env var, so this opens the allowlist...
	cmd.Env = append(CloneEnv(), "GIT_ALLOW_PROTOCOL=ext:http:https:git:ssh:file")
	out, err := cmd.CombinedOutput()

	if err == nil {
		t.Fatalf("expected the ext:: clone to fail, got success: %s", out)
	}
	if _, statErr := os.Stat(canary); statErr == nil {
		t.Fatalf("ext:: transport executed a command despite the restrictions: %s", out)
	}
}

func TestClone_Error(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "does-not-exist")

	out, err := CloneContextWithProgress(t.Context(), missing, filepath.Join(tmp, "dst"), nil, nil)
	if err == nil {
		t.Fatal("expected error cloning a missing source")
	}
	if !strings.Contains(out, "does-not-exist") && !strings.Contains(out, "fatal") {
		t.Fatalf("error output does not mention the failure: %q", out)
	}
}

// TestValidateCloneURL is the shared gate every clone of a caller-supplied source passes through — project
// creation and an extension checkout alike.
func TestValidateCloneURL(t *testing.T) {
	tests := []struct {
		name    string
		gitURL  string
		wantErr bool
	}{
		// Accepted: network transports on the allowlist
		{"https url", "https://github.com/user/repo.git", false},
		{"https url no suffix", "http://example.com/repo", false},
		{"http url", "http://example.com/repo", false},
		{"ssh url", "ssh://git@example.com:22/repo.git", false},
		{"git url", "git://example.com/repo.git", false},
		{"uppercase scheme", "HTTPS://example.com/repo.git", true}, // git's allowlist is case-sensitive
		// Accepted: scp-like SSH form (no scheme)
		{"scp-like", "git@github.com:org/repo.git", false},
		{"scp-like no user", "github.com:org/repo.git", false},
		{"scp-like abs remote path", "deploy@build.example.com:/srv/git/repo.git", false},
		// Accepted: local cloning is a documented, supported workflow
		{"file scheme abs", "file:///tmp/local-repo", false},
		{"bare absolute path", "/tmp/local-repo", false},
		{"bare relative path", "repos/local-repo", false},
		{"dot relative path", "./local-repo", false},
		{"path with space", "/tmp/my repos/local-repo", false},
		{"path with colon after slash", "/tmp/local:repo", false},
		// Rejected: empty / argument injection
		{"empty", "", true},
		{"whitespace only", "   ", true},
		{"leading dash short", "-f", true},
		{"leading dash flag", "-evil-flag", true},
		{"leading dash upload-pack", "--upload-pack=touch /tmp/pwn", true},
		{"leading dash reference", "--reference=/etc", true},
		// Rejected: remote-helper transports (`<helper>::<args>`)
		{"ext shell", "ext::sh -c 'id'", true},
		{"ext touch", "ext::touch /tmp/pwn", true},
		{"fd helper", "fd::11", true},
		{"python helper", "python::Foo", true},
		{"rc helper", "rc::/etc/passwd", true},
		// Rejected: schemes outside the allowlist
		{"unknown scheme", "foo://x", true},
		{"ext scheme form", "ext:///tmp/x", true},
		{"smb scheme", "smb://host/share/repo", true},
		// Rejected: malformed scp-like forms (the shape git treats as a remote)
		{"scp-like with command", "git@host:sh -c 'id'", true},
		{"scp-like double colon", "host::repo", true},
		{"scp-like empty path", "git@host:", true},
		{"scp-like space in host", "git@ho st:repo", true},
		// Rejected: control characters
		{"newline in url", "https://example.com/repo\nx", true},
		{"nul in url", "https://example.com/repo\x00x", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCloneURL(tt.gitURL)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateCloneURL(%q) = %v, wantErr %v", tt.gitURL, err, tt.wantErr)
			}
		})
	}
}

// TestValidateCloneURL_AllowlistMatchesCloneEnv keeps the two halves of the clone restriction in sync: every
// scheme the validator accepts is also one git is told to allow, and no helper transport appears in either.
func TestValidateCloneURL_AllowlistMatchesCloneEnv(t *testing.T) {
	for _, scheme := range CloneAllowedProtocols {
		if err := ValidateCloneURL(scheme + "://example.com/repo.git"); err != nil {
			t.Errorf("allowed protocol %q rejected by ValidateCloneURL: %v", scheme, err)
		}
	}
	for _, helper := range []string{"ext", "fd", "python", "rc", "internal"} {
		if err := ValidateCloneURL(helper + "::payload"); err == nil {
			t.Errorf("helper transport %q accepted", helper)
		}
	}
}

// A line of git's stderr becomes a phase only on the shapes git itself writes: the whitelist matches at
// the start of the segment, so a repository's own text cannot name one.
func TestClonePhaseNameWhitelistsGitsOwnProgressLines(t *testing.T) {
	for _, tc := range []struct {
		segment string
		want    string
	}{
		{"Receiving objects:  42% (123/456)", "Receiving objects"},
		{"Enumerating objects: 23, done.", "Enumerating objects"},
		{"Resolving deltas: 100% (5/5), done.", "Resolving deltas"},
		{"fatal: repository 'https://example.com/x.git' not found", ""},
		{"Username for 'https://example.com': ", ""},
		{"Receiving objects", ""},
		{"Receiving objects: ", ""},
		{"Receiving objects: abc", ""},
		{"warning: templates not found in /usr/share/git-core/templates", ""},
	} {
		if got := clonePhaseName(tc.segment); got != tc.want {
			t.Errorf("clonePhaseName(%q) = %q, want %q", tc.segment, got, tc.want)
		}
	}
}
