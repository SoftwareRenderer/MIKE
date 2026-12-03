/**
 * repoNameFromGitUrl derives the display name of a git clone target from its source URL. It mirrors the
 * backend's `repoNameFromGitURL` (backend/api/project.go), so the sidebar placeholder matches the name the
 * server assigns. HTTPS (`https://host/org/repo.git`), SSH (`git@host:org/repo.git`), file URLs and plain
 * local paths all read the same way.
 */
export function repoNameFromGitUrl(gitUrl: string): string {
    let s = gitUrl.trim();
    // SSH form uses ':' as the separator after the host (no scheme present).
    if (s.includes(':') && !s.includes('://')) {
        s = s.slice(s.lastIndexOf(':') + 1);
    }
    if (s.endsWith('.git')) {
        s = s.slice(0, -'.git'.length);
    }
    if (s.endsWith('/')) {
        s = s.slice(0, -1);
    }
    const base = s.split('/').pop() ?? '';
    if (!base || base === '.' || base === '/') {
        return 'repository';
    }
    return base;
}
