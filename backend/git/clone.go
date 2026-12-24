package git

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// cloneProgressRe matches Git's receiving-objects percentage.
// Earlier phases can reach 100% before any repository data arrives.
var cloneProgressRe = regexp.MustCompile(`^Receiving objects:\s+(\d{1,3})%`)

// Git appends optional transfer measurements such as ", 1.5 MiB | 2.25 MiB/s".
var cloneTransferRe = regexp.MustCompile(`^Receiving objects:\s+\d{1,3}%\s+\(\d+/\d+\)(?:,\s*([0-9]+(?:\.[0-9]+)?)\s*(B|KiB|MiB|GiB|TiB|KB|MB|GB|TB|kB))?(?:\s*\|\s*([0-9]+(?:\.[0-9]+)?)\s*(B|KiB|MiB|GiB|TiB|KB|MB|GB|TB|kB)/s)?`)

// CloneProgress is a receiving-objects update; nil measurements were not reported by Git.
type CloneProgress struct {
	Percent        int
	ReceivedBytes  *int64
	BytesPerSecond *int64
}

// Only these phases reach the browser; other Git output can contain repository-controlled text.
var clonePhases = []string{
	"Enumerating objects",
	"Counting objects",
	"Compressing objects",
	"Receiving objects",
	"Resolving deltas",
	"Checking out files",
}

// clonePhaseName recognizes phase lines only when a count follows the colon.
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

// CloneContextWithProgress clones under ctx and reports each receiving-objects update and phase change.
// Either callback may be nil.
func CloneContextWithProgress(ctx context.Context, src, dst string, onProgress func(progress CloneProgress), onPhase func(phase string)) (string, error) {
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
	lastPhase := ""
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		_, _ = out.WriteString(line + "\n")
		// git rewrites the progress line in place with carriage returns, so one scanned line holds many
		// updates.
		for _, segment := range strings.Split(line, "\r") {
			if onPhase != nil {
				phase := clonePhaseName(segment)
				if phase != "" && phase != lastPhase {
					lastPhase = phase
					onPhase(phase)
				}
			}
			if onProgress == nil {
				continue
			}
			if progress, ok := parseCloneProgress(segment); ok {
				onProgress(progress)
			}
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

func parseCloneProgress(segment string) (CloneProgress, bool) {
	match := cloneProgressRe.FindStringSubmatch(segment)
	if match == nil {
		return CloneProgress{}, false
	}
	percent, err := strconv.Atoi(match[1])
	if err != nil || percent > 100 {
		return CloneProgress{}, false
	}
	progress := CloneProgress{Percent: percent}
	transfer := cloneTransferRe.FindStringSubmatch(segment)
	if transfer == nil {
		return progress, true
	}
	if transfer[1] != "" {
		if received, ok := parseCloneSize(transfer[1], transfer[2]); ok {
			progress.ReceivedBytes = &received
		}
	}
	if transfer[3] != "" {
		if rate, ok := parseCloneSize(transfer[3], transfer[4]); ok {
			progress.BytesPerSecond = &rate
		}
	}
	return progress, true
}

func parseCloneSize(value, unit string) (int64, bool) {
	var multiplier float64
	switch unit {
	case "B":
		multiplier = 1
	case "KiB":
		multiplier = 1 << 10
	case "MiB":
		multiplier = 1 << 20
	case "GiB":
		multiplier = 1 << 30
	case "TiB":
		multiplier = 1 << 40
	case "KB", "kB":
		multiplier = 1e3
	case "MB":
		multiplier = 1e6
	case "GB":
		multiplier = 1e9
	case "TB":
		multiplier = 1e12
	default:
		return 0, false
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, false
	}
	scaled := math.Round(number * multiplier)
	if scaled < 0 || scaled >= float64(math.MaxInt64) {
		return 0, false
	}
	return int64(scaled), true
}
