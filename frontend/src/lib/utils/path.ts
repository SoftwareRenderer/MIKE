/**
 * toHomeRelative turns an absolute path into a `~/` prefixed display path. A path outside a home
 * directory is shown whole, because the last part of a worktree path is a task ID, which tells the
 * reader nothing on its own.
 */
export function toHomeRelative(path: string): string {
    const match = path.match(/^\/home\/[^/]+\/(.+)$/);
    return match ? '~/' + match[1] : path;
}

/**
 * parentDir returns the folder containing `path`, or '' when there is none. It is the one place a
 * path is cut at its last separator: the explorers' URL target, the picker's "folder above" row and
 * the paste destination all mean the same cut.
 */
export function parentDir(path: string): string {
    const cut = path.lastIndexOf('/');
    if (cut < 0) return '';
    return cut === 0 ? '/' : path.slice(0, cut);
}

/** baseName returns the last segment of `path`, case kept. `''` for `''`; a bare name answers itself. */
export function baseName(path: string): string {
    const cut = path.lastIndexOf('/');
    return cut < 0 ? path : path.slice(cut + 1);
}

/** folderName is `baseName()` as a folder label: a path with no last segment is the root, and the root is `/`. */
export function folderName(path: string): string {
    return baseName(path) || '/';
}

/**
 * SANDBOX_MOUNT_ROOT is the container-side root a sandboxed project's tree appears under — the mirror of
 * `sandbox.MountRoot` (`backend/sandbox/sandbox.go`), which is what the runtime mounts and what an
 * agent therefore reports in every path it prints. Anything here that guesses the mount from a name
 * must agree with that constant and with `MountRoot + "/" + project.Name`, or a path the agent
 * reported stops resolving in the explorer.
 */
const SANDBOX_MOUNT_ROOT = '/home/sandbox';

/** sandboxMountPath returns the mount a container shows for the tree named `name`; `''` when there is no name. */
export function sandboxMountPath(name: string): string {
    return name ? `${SANDBOX_MOUNT_ROOT}/${name}` : '';
}

/** sandboxMountFromPath returns the mount of the project whose host checkout lives at `hostPath`; the container
 * names it after that directory. */
export function sandboxMountFromPath(hostPath: string): string {
    return sandboxMountPath(hostPath.split('/').filter(Boolean).pop() ?? '');
}

/**
 * toExplorerPath resolves a tool call's file path into the path the explorer addresses that file by.
 *
 * A tool argument names its file relative to the task root, while the explorer's editor opens files by
 * the absolute path of its own root — the sandbox mount when the project is sandboxed, the task worktree
 * otherwise. An absolute argument is already in that space (a sandboxed agent writes
 * `/home/sandbox/<project>/…`, and that is what the explorer lists), so it passes through untouched.
 */
export function toExplorerPath(path: string, rootPath: string): string {
    if (!path || path.startsWith('/') || !rootPath) return path;
    const rel = path.startsWith('./') ? path.slice(2) : path;
    return rootPath.replace(/\/+$/, '') + '/' + rel;
}

/** isUnderPath is true when `path` is `root` or inside it. The separator matters: `/a/bc` is not under `/a/b`. */
export function isUnderPath(path: string, root: string): boolean {
    if (!path || !root) return false;
    return path === root || path.startsWith(root.endsWith('/') ? root : root + '/');
}

/**
 * Where a task's worktree lives: the workspace directory, then the project, then the task. One composition
 * for the explorer that lists it, the diff panel that opens a file from it and the wipe that forgets it, so
 * the name a file route is handed is always this root stripped off the path — a second spelling that drifts
 * is a read the route refuses as absolute.
 */
export function taskWorktreeRoot(workspaceDir: string, projectId: string, taskId: string): string {
    const root = workspaceDir.replace(/\/+$/, '');
    return root && projectId && taskId ? `${root}/${projectId}/${taskId}` : '';
}

/** getWorktreeDisplayPath is taskWorktreeRoot() in display form: the absolute workspaceDir the backend
 * sends, the project and the task, as a `~/` prefixed path. */
export function getWorktreeDisplayPath(workspaceDir: string, projectId: string, taskId: string): string {
    return toHomeRelative(taskWorktreeRoot(workspaceDir, projectId, taskId));
}
