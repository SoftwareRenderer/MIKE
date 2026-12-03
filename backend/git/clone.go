package git

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// cloneProgressRe reads the percentage off `git clone --progress`'s "Receiving objects: 42% (123/456)"
// line. No other phase's percentage feeds the bar: an earlier phase reaches its own 100% before a byte of
// the repository has arrived.
var cloneProgressRe = regexp.MustCompile(`Receiving objects:\s+(\d{1,3})%`)

// clonePhases are the phases `git clone --progress` names. Only these reach the browser as what the
// clone is doing: everything else git writes to stderr — its error text, a repository's text inside
// it — stays out.
var clonePhases = []string{
	"Enumerating objects",
	"Counting objects",
	"Compressing objects",
	"Receiving objects",
	"Resolving deltas",
	"Checking out files",
}

// clonePhaseName names the phase a progress segment reports being in, and answers "" for any other line.
// A count must follow the colon, which every phase line git writes carries ("Receiving objects:  42%
// (123/456)", "Enumerating objects: 23, done.") and no error line does.
func clonePhaseName(segment string) string {
	for _, phase := range clonePhases {
		rest, ok := strings.CutPrefix(segment, phase+":")
		if !ok {
			continue
		}
		rest = strings.TrimLeft(rest, " ")
		if rest == "" || rest[0] < '0' || rest[0] > '9' {
			continue
		}
		return phase
	}
	return ""
}

// CloneAllowedProtocols is the transport allowlist for every clone: the URL
// schemes git may use. Helper transports (ext:, fd:, python:) are absent on purpose.
var CloneAllowedProtocols = []string{"http", "https", "git", "ssh", "file"}

// CloneProtocolArgs returns arguments that disable git's executable helper transports, ext:: among
// them, which prevents remote code execution through the URL scheme.
func CloneProtocolArgs() []string {
	return []string{"-c", "protocol.ext.allow=never"}
}

// CloneArgs builds the argv for a progress-reporting clone:
//
//	git -c protocol.ext.allow=never clone --progress <src> <dst>
//
// src must already be validated (see ValidateCloneURL()); in particular it must not start with '-',
// which git would read as a flag.
func CloneArgs(src, dst string) []string {
	return append(CloneProtocolArgs(), "clone", "--progress", src, dst)
}

// ValidateCloneURL accepts a clone source only on an allowed transport. It rejects a leading dash, the
// remote-helper transports and an unsupported scheme, and accepts an approved scheme, scp-like SSH syntax and
// a local filesystem path.
func ValidateCloneURL(cloneURL string) error {
	s := strings.TrimSpace(cloneURL)
	if s == "" {
		return fmt.Errorf("clone source is required")
	}
	if strings.HasPrefix(s, "-") {
		return fmt.Errorf("clone source must not start with a dash")
	}
	if strings.ContainsAny(s, "\x00\n\r\v\f") {
		return fmt.Errorf("clone source must not contain control characters")
	}
	// Remote-helper syntax (e.g. "ext::sh -c 'id'") never appears in a real URL and has no "://", so it is
	// caught before the scheme rules. Only the text before a "://" is searched, so an IPv6 host
	// (http://[::1]:8080/…) still passes.
	head := s
	if i := strings.Index(s, "://"); i >= 0 {
		head = s[:i]
	}
	if strings.Contains(head, "::") {
		return fmt.Errorf("clone source must not use the git remote-helper transport syntax (::)")
	}
	// The scheme must be in CloneAllowedProtocols, compared verbatim: git's own check is case-sensitive,
	// so "HTTPS://…" is refused as transport 'HTTPS'.
	if scheme, ok := cloneURLScheme(s); ok {
		if !slices.Contains(CloneAllowedProtocols, scheme) {
			return fmt.Errorf("clone source scheme %q is not allowed (allowed: %s; schemes are case-sensitive)",
				scheme, strings.Join(CloneAllowedProtocols, ", "))
		}
		return nil
	}
	// No scheme: git picks an scp-style SSH remote or a local path by looking at the first ':' — text
	// before it that holds no '/' is a host.
	if i := strings.Index(s, ":"); i >= 0 {
		if slash := strings.Index(s, "/"); slash < 0 || i < slash {
			return validateScpLikeCloneURL(s, i)
		}
	}
	// Anything else is a local filesystem path (absolute or relative).
	return nil
}

// cloneURLScheme returns the scheme of a "scheme://rest" URL exactly as written: git matches schemes
// case-sensitively, so the validator does not normalise it.
func cloneURLScheme(s string) (string, bool) {
	i := strings.Index(s, "://")
	if i <= 0 {
		return "", false
	}
	scheme := s[:i]
	for j := range len(scheme) {
		c := scheme[j]
		alnum := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
		if !alnum && (j == 0 || (c != '+' && c != '-' && c != '.')) {
			return "", false
		}
	}
	return scheme, true
}

// validateScpLikeCloneURL validates the scp-style SSH form `[user@]host:path` (for example
// `git@github.com:org/repo.git`), the only scheme-less form git treats as a remote. Looser shapes —
// whitespace, a second colon or slash in the host, an empty path — are rejected.
func validateScpLikeCloneURL(s string, colon int) error {
	host, path := s[:colon], s[colon+1:]
	if host == "" || path == "" {
		return fmt.Errorf("clone source is not a valid repository URL or path")
	}
	for i := range len(host) {
		c := host[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '-' || c == '_' || c == '@'
		if !ok {
			return fmt.Errorf("clone source host %q is not valid", host)
		}
	}
	if strings.HasPrefix(path, ":") || strings.ContainsAny(path, " \t") {
		return fmt.Errorf("clone source must not contain whitespace")
	}
	return nil
}

// CloneEnv returns the environment for a clone, including the GIT_ALLOW_PROTOCOL fence. It returns a complete
// environment slice because os/exec.Cmd.Env replaces rather than merges.
func CloneEnv() []string {
	return Env("GIT_ALLOW_PROTOCOL=" + strings.Join(CloneAllowedProtocols, ":"))
}

// submoduleProtocols is the transport allowlist for a remote the repository chose — a submodule's URL from
// `.gitmodules` — and it is CloneAllowedProtocols without `file`, which would be a read of anywhere the server
// user can reach. GIT_ALLOW_PROTOCOL decides a submodule's transport: read in the child git spawns to parse the
// URL, it beats both a command-line refusal and the person's own `protocol.<name>.allow`.
var submoduleProtocols = []string{"http", "https", "git", "ssh"}

// submoduleEnv is CloneEnv with that narrower list, plus the pinned refusal of a redirect. widen is extra
// environment a fixture appends, which os/exec's last-wins lets override the allowlist; production passes none,
// and the function stays unexported so no call site can widen the fence.
func submoduleEnv(widen []string) []string {
	return envWithPinned(submodulePinned, append([]string{"GIT_ALLOW_PROTOCOL=" + strings.Join(submoduleProtocols, ":")}, widen...)...)
}

// CloneContext clones under ctx on the allowed transports, reporting the percentage whenever it increases and
// the phase whenever it changes. Either report may be nil.
func CloneContext(ctx context.Context, src, dst string, onProgress func(percent int), onPhase func(phase string)) (string, error) {
	// `git clone` is silent on stdout — stderr carries progress and errors — so stdout is discarded.
	cmd := CommandContext(ctx, "", CloneArgs(src, dst)...)
	cmd.Env = CloneEnv()
	cmd.Stdout = io.Discard

	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", fmt.Errorf("clone stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start git clone: %w", err)
	}

	var out bytes.Buffer
	last := -1
	lastPhase := ""
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		_, _ = out.WriteString(line + "\n")
		// git rewrites the progress line in place with carriage returns, so one scanned line holds many
		// updates.
		if onPhase != nil {
			for _, segment := range strings.Split(line, "\r") {
				phase := clonePhaseName(segment)
				if phase == "" || phase == lastPhase {
					continue
				}
				lastPhase = phase
				onPhase(phase)
			}
		}
		if onProgress == nil {
			continue
		}
		for _, m := range cloneProgressRe.FindAllStringSubmatch(line, -1) {
			pct, convErr := strconv.Atoi(m[1])
			if convErr != nil || pct <= last {
				continue
			}
			last = pct
			onProgress(pct)
		}
	}

	waitErr := cmd.Wait()
	if scanErr := scanner.Err(); scanErr != nil && waitErr == nil {
		waitErr = scanErr
	}
	if waitErr != nil {
		return out.String(), waitErr
	}
	return out.String(), nil
}
