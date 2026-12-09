/** Which mount points a terminal's header has a right to name, and how many of them it has room for. */

import type { Project, SandboxMount } from '$lib/types';

/**
 * writableMounts returns the project's rows whose bind lands read-write inside its container.
 *
 * `mode` is what decides, and an empty one means read-write: the server's `mountMode(m.Mode, "rw")` in
 * `backend/sandbox/sandbox.go` falls back to `rw` for a custom mount, so a row that never chose is
 * writable. A row missing either path is dropped because `bindMountArg` reports it and adds no `-v`, so
 * the container never sees it either.
 *
 * Only the project's own rows are here. The folders an agent extension is granted, the worktree, the
 * read-only `.git` pointer and the skills directories are mounted too, but none is a directory the
 * operator picked, and the grants arrive read-only unless their row says otherwise.
 *
 * A project that is not sandboxed answers with nothing: its terminal is a host shell, which holds no
 * mounts at all.
 */
export function writableMounts(project: Project | null | undefined): SandboxMount[] {
    if (!project?.sandbox_enabled) return [];
    return (project.sandbox_mounts ?? []).filter(
        (m) => m.mode !== 'ro' && !!m.host_path && !!m.container_path
    );
}

/** MountChipFit is the header's chip: how many paths it draws, and how many it left to the tooltip. */
export interface MountChipFit {
    count: number;
    hidden: number;
}

/**
 * mountsThatFit answers how many of `total` container paths the header has room for.
 *
 * `candidateWidths[k]` is the measured width of the chip as it would be drawn with the first `k` paths —
 * including the count pill when `k < total` — so the caller measures the real chip rather than this
 * function guessing at padding, separators and glyph widths. Each candidate adds a path to the one
 * before it, so the first that does not fit ends the run, and only whole paths are ever drawn: a path
 * that does not fit whole is counted, not truncated.
 *
 * Nothing fits answers `{ count: 0, hidden: total }`, which is the chip drawn as icon and count alone:
 * a container that can write to host folders never says nothing.
 */
export function mountsThatFit(candidateWidths: number[], total: number, available: number): MountChipFit {
    let count = 0;
    for (let k = 0; k <= total; k++) {
        const width = candidateWidths[k];
        if (width === undefined || width > available) break;
        count = k;
    }
    return { count, hidden: total - count };
}
