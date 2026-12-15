package sandbox

// The two directions a path is turned between the host and a container's mount of the worktree.

import (
	"path/filepath"
	"strings"

	"mike/backend/fsutil"
)

// MountPath is the in-container path of projectName's worktree. The result is
// cleaned, so a project name stored before ValidateProjectName rejected ".."
// segments cannot move the mount outside MountRootPath().
func MountPath(projectName string) string {
	return filepath.Join(MountRootPath(), projectName)
}

// TrimMountPrefix maps a container path under the project's mount to the same
// path relative to the mount ("." for the mount root itself). ok is false when
// p is not under that mount.
func TrimMountPrefix(projectName, p string) (rel string, ok bool) {
	mount := MountPath(projectName)
	clean := filepath.Clean(p)
	switch {
	case clean == mount:
		return ".", true
	case strings.HasPrefix(clean, mount+string(filepath.Separator)):
		return clean[len(mount)+1:], true
	default:
		return "", false
	}
}

// ContainerToHost translates a path inside the project's sandbox mount to the
// matching host path under worktreePath. ok is false when p is not under the
// mount, i.e. the caller already holds a host path.
func ContainerToHost(worktreePath, projectName, p string) (string, bool) {
	rel, ok := TrimMountPrefix(projectName, p)
	if !ok {
		return "", false
	}
	if rel == "." {
		return filepath.Clean(worktreePath), true
	}
	return filepath.Join(worktreePath, rel), true
}

// HostToContainer translates a host path under worktreePath to where the same file sits under the
// project's sandbox mount, and reports false when p is not under worktreePath. fsutil.RelInsideRoot()
// decides, because filepath.Rel() between two trees steps out with ".." rather than failing.
func HostToContainer(worktreePath, projectName, p string) (string, bool) {
	rel, err := filepath.Rel(filepath.Clean(worktreePath), filepath.Clean(p))
	if err != nil || !fsutil.RelInsideRoot(rel) {
		return "", false
	}
	return filepath.Join(MountPath(projectName), rel), true
}
