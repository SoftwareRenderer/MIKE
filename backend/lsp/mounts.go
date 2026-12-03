package lsp

import (
	"path/filepath"
	"strings"

	"mike/backend/extensions"
	"mike/backend/types"
)

// containerWorkspacePath maps a host workspace path to where it lives in the extension sandbox: a
// registered project's mount, or /mnt/<project-dirname>.
func containerWorkspacePath(workspacePath string, projectMounts map[string]string) string {
	abs, err := filepath.Abs(workspacePath)
	if err != nil {
		abs = workspacePath
	}
	if container, ok := projectMounts[abs]; ok {
		return container
	}
	return "/mnt/" + filepath.Base(abs)
}

// resolveWorkspaceMounts copies the person's sandbox mounts with the {workspace} placeholder replaced by
// the opened workspace's container path, so one configured mount (for example node_modules) targets the
// right worktree without naming it.
func resolveWorkspaceMounts(mounts []types.SandboxMount, workspacePath string, projectMounts map[string]string) []types.SandboxMount {
	if len(mounts) == 0 {
		return nil
	}
	ws := containerWorkspacePath(workspacePath, projectMounts)
	resolved := make([]types.SandboxMount, len(mounts))
	for i, mo := range mounts {
		mo.HostPath = strings.ReplaceAll(mo.HostPath, "{workspace}", ws)
		mo.ContainerPath = strings.ReplaceAll(mo.ContainerPath, "{workspace}", ws)
		resolved[i] = mo
	}
	return resolved
}

// isReservedContainerPath reports whether core already mounts this container path itself, which today
// means the granted dependency directory. A borrowed mount has to check it: two -v specs on one container
// path make podman refuse the whole create, so missing one leaves an extension that will not start at all.
func isReservedContainerPath(containerPath string, reserved []types.SandboxMount) bool {
	for _, r := range reserved {
		if r.ContainerPath == containerPath {
			return true
		}
	}
	return false
}

// shadowsToolState is extensions.ShadowsToolState under its local name. The rule has one home
// (backend/extensions/mount_policy.go), because a borrowed Sandbox Configuration mount and a declared
// dependency_cache both mount read-only and have to agree on what counts as the server's own state.
var shadowsToolState = extensions.ShadowsToolState
