package git

// Construction of git subprocesses. Two rules:
//
//  1. The server's environment is never passed to git (it holds MIKE_ENCRYPTION_KEY).
//  2. Repository-supplied code (hooks) never runs.
//
// Both are held here rather than at call sites, and Command is the only way to start git.

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"mike/pkg/subproc"
)

// gitBinary allows tests to use a stub.
var gitBinary = "git"

// gitEnvNames is the allowlist of environment variables passed to git subprocesses (config, credentials, SSH
// agent). A variable added to the server is not passed until it appears here.
var gitEnvNames = map[string]bool{
	"PATH":                true, // git is resolved through it, as are the credential helpers it shells out to
	"HOME":                true, // ~/.gitconfig, ~/.config/git, and the credential helpers' own state
	"USER":                true,
	"LOGNAME":             true,
	"SHELL":               true, // git's pager and some credential helpers honour $SHELL
	"TERM":                true,
	"LANG":                true,
	"TZ":                  true,
	"TMPDIR":              true,
	"TMP":                 true,
	"TEMP":                true,
	"SSH_AUTH_SOCK":       true, // the operator's private remotes authenticate through their agent
	"SSH_AGENT_PID":       true,
	"XDG_RUNTIME_DIR":     true,
	"XDG_CONFIG_HOME":     true,
	"XDG_DATA_HOME":       true,
	"CREDENTIAL_USER":     true,
	"NODE_EXTRA_CA_CERTS": true,
	"SSL_CERT_FILE":       true, // git's own HTTPS (git-remote-https) verifies TLS with these
	"SSL_CERT_DIR":        true,
	"GIT_ASKPASS_REQUIRE": true,
	"GIT_SSH":             true,
	"GIT_SSH_COMMAND":     true, // an operator's bespoke transport, set outside git config
	"GIT_CONFIG_GLOBAL":   true,
	"GIT_CONFIG_SYSTEM":   true,
	"GIT_EXEC_PATH":       true,
	"GIT_REMOTE_HTTPS":    true,
	"GIT_SSL_CAINFO":      true,
	"GIT_SSL_NO_VERIFY":   true,
	"GIT_AUTHOR_NAME":     true, // how a command with no Identity of its own — a stash writes a commit
	"GIT_AUTHOR_EMAIL":    true, // object and has no person naming one — gets an ident at all
	"GIT_COMMITTER_NAME":  true,
	"GIT_COMMITTER_EMAIL": true,
}

// gitEnvPrefixes are environment prefixes allowed in bulk. GIT_* is included because git uses hundreds of
// variables; the fence closes that surface.
var gitEnvPrefixes = []string{"LC_", "GIT_"}

// isGitSafeEnv reports whether an environment variable name is allowed for git.
var isGitSafeEnv = subproc.Allows(gitEnvNames, gitEnvPrefixes)

// pinnedConfig is one git configuration every child is given, outranking `.git/config`.
type pinnedConfig struct{ key, value string }

// fenceConfigs are the configurations that keep a repository from naming a program for git to run.
// `core.editor=true` lets `git merge --continue` finish; the read-only git pointers stop
// `filter.<name>.clean`.
var fenceConfigs = []pinnedConfig{
	{"core.hooksPath", "/dev/null"},
	{"core.fsmonitor", "false"},
	{"core.editor", "true"},
	{"core.pager", "cat"},
	{"core.askPass", ""},
}

// submodulePinned goes with a fetch of a remote the repository chose. A redirect outranks the address screen:
// the URL git was handed can 301 to the loopback or the metadata address it was refused for, and git follows
// the first request's redirect by default.
var submodulePinned = []pinnedConfig{{"http.followRedirects", "false"}}

// fenceArgs numbers the keys. GIT_CONFIG_COUNT must equal the number of KEY_n entries, or git ignores every
// one of them without saying so, which is why the count is derived from the list rather than written.
func fenceArgs(configs []pinnedConfig) []string {
	out := []string{fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(configs))}
	for i, c := range configs {
		out = append(out, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, c.key), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, c.value))
	}
	return out
}

// Env appends policy last so callers cannot weaken the fence (os/exec keeps the last occurrence).
func Env(extra ...string) []string { return envWithPinned(nil, extra...) }

// stripFenceEnv removes inherited and caller-supplied config entries owned by the fence.
func stripFenceEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if name == "GIT_CONFIG_COUNT" || strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// envWithPinned is Env() for a family of commands that needs one more thing the repository cannot choose. The
// pinned configs join the fence's own list rather than trailing it, because a second GIT_CONFIG_COUNT beside
// the fence's would decide how many of the numbered keys git reads.
func envWithPinned(pinned []pinnedConfig, extra ...string) []string {
	env := subproc.Inherit(isGitSafeEnv, subproc.DropEmpty)
	env = append(env, extra...)
	env = stripFenceEnv(env)
	// Policy last. GIT_TERMINAL_PROMPT=0 goes with the fence: an unattended server meeting a credential
	// prompt would hold the request forever.
	return append(env, append(fenceArgs(append(append([]pinnedConfig{}, fenceConfigs...), pinned...)), "GIT_TERMINAL_PROMPT=0")...)
}

// Command constructs a git process inside the execution fence, and is the only place in this repo a git
// process is made. dir is the working directory; empty means this process's own. Use Env() for extra config.
func Command(dir string, args ...string) *exec.Cmd {
	return configureGit(exec.Command(gitBinary, args...), dir)
}

// CommandContext is Command() with a cancellable context.
func CommandContext(ctx context.Context, dir string, args ...string) *exec.Cmd {
	return configureGit(exec.CommandContext(ctx, gitBinary, args...), dir)
}

// Run runs a git command to completion and returns its combined output (stdout and stderr).
func Run(dir string, args ...string) (string, error) {
	out, err := Command(dir, args...).CombinedOutput()
	return string(out), err
}

// CommandWithIdentity is Command() for a command that creates a commit in one project's name: the identity
// goes on the command line as -c arguments and into the environment in place of whatever this process carries
// there, because git reads GIT_AUTHOR_* and GIT_COMMITTER_* before any config, and an inherited pair would
// outrank the one the command was asked to commit as.
func CommandWithIdentity(dir string, id Identity, args ...string) *exec.Cmd {
	cmd := Command(dir, append(id.flags(), args...)...)
	cmd.Env = withIdentity(Env(), id.envEntries())
	return cmd
}

// RunWithIdentity is Run() with a commit identity.
func RunWithIdentity(dir string, id Identity, args ...string) (string, error) {
	out, err := CommandWithIdentity(dir, id, args...).CombinedOutput()
	return string(out), err
}

// identityEnvNames are the variables git reads for a commit identity before it reads any config, so one this
// process inherited outranks the -c arguments a command carries. A command built with an Identity has these
// taken out of its environment and that identity's own put back.
var identityEnvNames = []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"}

// withIdentity returns env with git's identity variables replaced by entries. They are dropped rather than
// overwritten in place, so a half the identity does not name reaches the repository's config rather than the
// value this process happened to inherit.
func withIdentity(env []string, entries []string) []string {
	out := make([]string, 0, len(env)+len(entries))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(identityEnvNames, name) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, entries...)
}

// GitWaitDelay bounds how long a git subprocess may keep its output pipes open after exit or cancellation.
const GitWaitDelay = 30 * time.Second

// configureGit applies the construction invariants to an *exec.Cmd.
func configureGit(cmd *exec.Cmd, dir string) *exec.Cmd {
	cmd.Dir = dir
	return subproc.Bind(cmd, Env(), GitWaitDelay)
}
