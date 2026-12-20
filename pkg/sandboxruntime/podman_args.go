package sandboxruntime

// The parts of a `podman create` command line that are a security decision: the isolation preface every
// container MIKE builds starts from (GVisorCreateArgs), the one append path for a capability grant
// (AppendCapabilities), the one way a bind mount's `-v` value is written (BindMountSpec), and the
// validators for values that arrive from outside this process.
//
// Every caller that builds container arguments takes these from here; docs/sandbox-runtime.md holds why
// each one is the boundary it is.

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// containerPathPattern is the only shape accepted for a mount's container path; see
// ValidateContainerPath for why ':' and ',' are excluded.
var containerPathPattern = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

// capabilityPattern accepts a plain capability name and nothing else, so a value cannot carry a flag,
// whitespace or a separator into the podman arguments: "--privileged" and "SYS_ADMIN ALL" reach
// `--cap-add` as arguments, and no runtime makes that safe.
var capabilityPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)

// HasDotDotSegment reports whether p contains a ".." path segment.
func HasDotDotSegment(p string) bool {
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == filepath.Separator
	}) {
		if seg == ".." {
			return true
		}
	}
	return false
}

// ValidateContainerPath checks a mount's in-container path: absolute, free of ".." segments, and limited
// to a charset that cannot rewrite the podman mount spec "<host>:<container>:rprivate,<mode>". A ":rw" or
// ",rw" inside the path would turn a read-only mount into a writable one.
func ValidateContainerPath(containerPath string) error {
	if containerPath == "" {
		return errors.New("mount container path is empty")
	}
	if !strings.HasPrefix(containerPath, "/") {
		return fmt.Errorf("mount container path %q is not absolute", containerPath)
	}
	if !containerPathPattern.MatchString(containerPath) {
		return fmt.Errorf("mount container path %q is invalid: only '/', letters, digits, '.', '_' and '-' are allowed (':' and ',' would rewrite the podman mount spec)", containerPath)
	}
	if containerPath == "/" || filepath.Clean(containerPath) == "/" {
		return fmt.Errorf("mount container path %q must not be the container root", containerPath)
	}
	if HasDotDotSegment(containerPath) {
		return fmt.Errorf("mount container path %q must not contain '..'", containerPath)
	}
	return nil
}

// BindMountSpec renders the value of one `-v` argument: "<host>:<container>:rprivate,<mode>". It is the
// only place that writes the spec, so a mount reaches podman in the shape ValidateContainerPath checked:
// the option suffix is the last field, and a path carrying ':' or ',' would move it.
func BindMountSpec(hostPath, containerPath, mode string) string {
	return hostPath + ":" + containerPath + ":rprivate," + mode
}

// GitPointerFile is the entry a linked worktree leaves where its git data would otherwise be: a plain
// file naming the directory that holds it.
const GitPointerFile = ".git"

// gitDirPrefix is how git names the directory that holds a linked worktree's data.
const gitDirPrefix = "gitdir: "

// WorktreeGitPointerMount returns the `-v` pair that pins a task worktree's git pointer read-only, or an
// error when there is no pointer to pin. The worktree is mounted read-write and the pointer is a file
// inside it, so without this the guest chooses which gitdir — and so which configuration — the host's git
// commands read.
//
// Append the pair after the worktree's own mount. A missing or non-regular pointer is an error rather than
// a skipped mount: a container started without the pin has no boundary.
func WorktreeGitPointerMount(worktreePath, mountPath string) ([]string, error) {
	if err := ValidateContainerPath(mountPath); err != nil {
		return nil, err
	}
	destination := path.Join(mountPath, GitPointerFile)

	pointer := filepath.Join(worktreePath, GitPointerFile)
	info, err := os.Lstat(pointer)
	switch {
	case err != nil:
		return nil, fmt.Errorf("worktree %s has no git pointer to pin (%w): a task worktree is a linked worktree, so its %s file must exist before a container is created around it",
			worktreePath, err, GitPointerFile)
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("worktree %s has a %s where its git pointer should be; only a regular file can be pinned read-only",
			worktreePath, info.Mode().Type())
	}

	return []string{"-v", BindMountSpec(pointer, destination, "ro")}, nil
}

// VerifyWorktreeGitPointer requires a worktree's git pointer to name a gitdir under
// <projectGitDir>/worktrees/ — the tree only the host writes. It ignores the admin directory's name, which
// git derives and may disambiguate, and it judges the cleaned path because `..` in the text names a
// directory git reaches outside that tree.
//
// The mount holds the pointer's bytes; this says whether they were already wrong.
func VerifyWorktreeGitPointer(worktreePath, projectGitDir string) error {
	target, err := gitPointerTarget(worktreePath, "")
	if err != nil {
		return err
	}
	adminRoot := filepath.Join(projectGitDir, "worktrees")
	if !withinDir(adminRoot, target) {
		return fmt.Errorf("the git pointer of %s names %q, which is outside %s: the task's git metadata must belong to this project",
			worktreePath, target, adminRoot)
	}
	return nil
}

// gitPointerTarget reads the git pointer of a linked worktree — the worktree itself when rel is empty,
// otherwise one of its submodule directories — and returns the directory its `gitdir:` line names. A
// relative target is resolved against the directory holding the pointer, and the result is cleaned because
// git reaches a target after its own cleaning of `..`.
func gitPointerTarget(worktreePath, rel string) (string, error) {
	dir := worktreePath
	if rel != "" {
		dir = filepath.Join(worktreePath, filepath.FromSlash(rel))
	}
	raw, err := os.ReadFile(filepath.Join(dir, GitPointerFile))
	if err != nil {
		return "", fmt.Errorf("read the git pointer of %s: %w", dir, err)
	}
	// git writes one line.
	line := strings.TrimSpace(string(raw))
	if strings.Contains(line, "\n") {
		return "", fmt.Errorf("the git pointer of %s is not a single %q line", dir, gitDirPrefix)
	}
	if !strings.HasPrefix(line, gitDirPrefix) {
		return "", fmt.Errorf("the git pointer of %s is not a %q line", dir, gitDirPrefix)
	}
	target := strings.TrimSpace(strings.TrimPrefix(line, gitDirPrefix))
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	} else {
		target = filepath.Clean(target)
	}
	return target, nil
}

// withinDir reports whether target is inside root, not merely prefixed by its name: "worktrees" would
// otherwise be satisfied by "worktreesEvil" sitting beside it.
func withinDir(root, target string) bool {
	return target != root && strings.HasPrefix(target, root+string(filepath.Separator))
}

// ValidateCapability rejects a capability string that is not a plain capability name. The name itself is
// not judged: a grant lands in a gVisor guest that started from `--cap-drop ALL`, and
// GVisorIsolationForCaps is what holds the caller to that.
func ValidateCapability(cap string) error {
	if strings.TrimSpace(cap) == "" {
		return errors.New("capability is empty")
	}
	if !capabilityPattern.MatchString(cap) {
		return fmt.Errorf("capability %q is invalid: only letters, digits and '_' are allowed", cap)
	}
	return nil
}

// GVisorCreateArgs is the arguments every `podman create` MIKE builds begins with; callers append their differences.
// runscPath is the runtime binary as resolved once at startup (Runtime.RunscPath) — the only value
// `--runtime` takes in production, because podman's own name lookup can land on a different, older
// binary than the one this process probed. An empty runscPath keeps the bare name for a caller that has
// no startup decision to carry (a test building the preface directly).
// proxySocket is the per-container netrelay socket: when set, the sandbox's primary network interface
// attaches to that SEQPACKET socket and the relay is the container's only network path — a task
// container starts nowhere without it (docs/sandbox-runtime.md). Empty keeps the plain pasta lane
// (builds and probes), which carries no relay.
func GVisorCreateArgs(containerName, runscPath, proxySocket string) []string {
	if runscPath == "" {
		runscPath = "runsc"
	}
	args := []string{
		"--runtime-flag=overlay2=root:self",
		"--runtime-flag=ignore-cgroups",
	}
	if proxySocket != "" {
		args = append(args, "--runtime-flag=network-proxy-path="+proxySocket)
	}
	return append(args,
		"create",
		"--pull", "never",
		// A `VOLUME` line makes podman create an anonymous volume per container and `rm -f` leaves it behind.
		// Enough leftovers fill podman's 2048 volume locks and every create is then refused. MIKE mounts only
		// binds, which `ignore` leaves alone.
		"--image-volume", "ignore",
		"--name", containerName,
		"--runtime", runscPath,
		"--security-opt", "label=disable",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--entrypoint", "",
	)
}

// GVisorIsolationForCaps reports whether a `podman create` argument list isolates the container the way
// granting a capability assumes: gVisor as the runtime, and every capability dropped before the grant.
// Anywhere else `--cap-add` is a privilege on the host kernel, so a caller that fails this check must not
// add one.
func GVisorIsolationForCaps(args []string) error {
	if !hasArgWhere(args, "--runtime", isRunscRuntime) {
		return errors.New("capabilities may only be granted to a gVisor (runsc) container; this command line does not select that runtime")
	}
	if !hasArgPair(args, "--cap-drop", "ALL") {
		return errors.New("capabilities may only be granted on top of a full `--cap-drop ALL`; this command line does not drop the default set first")
	}
	return nil
}

// AppendCapabilities is the only way this repo appends a --cap-add. It writes the runsc and --cap-drop ALL
// preface before the first capability, so a grant cannot land on a container that does not start from that
// isolation, and no call site can get the ordering wrong or skip the shape check.
func AppendCapabilities(args []string, caps []string) ([]string, error) {
	if err := GVisorIsolationForCaps(args); err != nil {
		return args, err
	}
	// A space or a leading dash in a name would reach podman as further arguments.
	if err := ValidateCapabilities(caps); err != nil {
		return args, err
	}
	for _, cap := range caps {
		args = append(args, "--cap-add", cap)
	}
	return args, nil
}

// isRunscRuntime accepts the value a `--runtime` pair may carry: the bare name podman looks up, or an
// absolute path to a binary named runsc — the path form is how MIKE pins the runtime it probed, because
// podman's name lookup has landed on a stale install elsewhere on the host. An absolute path is required
// so a relative "./runsc" cannot depend on the working directory podman happens to run in.
func isRunscRuntime(value string) bool {
	if value == "runsc" {
		return true
	}
	return filepath.IsAbs(value) && path.Base(value) == "runsc"
}

// hasArgPair reports whether flag appears immediately followed by value.
func hasArgPair(args []string, flag, value string) bool {
	return hasArgWhere(args, flag, func(v string) bool { return v == value })
}

// hasArgWhere reports whether flag appears immediately followed by a value ok accepts.
func hasArgWhere(args []string, flag string, ok func(string) bool) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag && ok(args[i+1]) {
			return true
		}
	}
	return false
}

// ValidateCapabilities checks each capability in order and names the first one it refuses.
func ValidateCapabilities(caps []string) error {
	for _, cap := range caps {
		if err := ValidateCapability(cap); err != nil {
			return err
		}
	}
	return nil
}
