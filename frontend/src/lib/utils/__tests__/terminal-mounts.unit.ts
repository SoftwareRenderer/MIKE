import { describe, it, expect } from 'vitest';
import { writableMounts, mountsThatFit } from '$lib/utils/terminal-mounts';
import type { Project, SandboxMount } from '$lib/types';

function project(mounts?: SandboxMount[], sandboxEnabled = true): Project {
    return {
        id: 'p1',
        name: 'MIKE',
        path: '/home/tester/MIKE',
        sandbox_enabled: sandboxEnabled,
        sandbox_mounts: mounts,
    } as Project;
}

function mount(host: string, container: string, mode: 'rw' | 'ro' | '' = 'rw'): SandboxMount {
    return { host_path: host, container_path: container, mode } as SandboxMount;
}

describe('writableMounts', () => {
    it('keeps the row whose mode was never chosen, because the container mounts it read-write', () => {
        const rows = [mount('/host/a', '/mnt/a', '')];
        expect(writableMounts(project(rows))).toEqual(rows);
    });

    it('keeps the row whose mode the type does not carry at all', () => {
        const row = { host_path: '/host/a', container_path: '/mnt/a' } as SandboxMount;
        expect(writableMounts(project([row]))).toEqual([row]);
    });

    it('drops the read-only row, which the chip cannot call writable', () => {
        expect(writableMounts(project([mount('/host/a', '/mnt/a', 'ro')]))).toEqual([]);
    });

    it('drops the row missing either path, because the container gets no bind for it', () => {
        const rows = [mount('', '/mnt/a'), mount('/host/b', ''), mount('/host/c', '/mnt/c')];
        expect(writableMounts(project(rows))).toEqual([rows[2]]);
    });

    it('names nothing for a project that is not sandboxed, whose shell runs on the host', () => {
        // A host shell has no mounts to name, so a chip beside its port mappings would be a lie.
        expect(writableMounts(project([mount('/host/a', '/mnt/a')], false))).toEqual([]);
    });

    it('names nothing for a project with no mount rows, and for no project at all', () => {
        expect(writableMounts(project())).toEqual([]);
        expect(writableMounts(project([]))).toEqual([]);
        expect(writableMounts(null)).toEqual([]);
    });

    it('keeps the order the operator typed the rows in', () => {
        const rows = [mount('/host/b', '/mnt/b'), mount('/host/a', '/mnt/a', 'ro'), mount('/host/c', '/mnt/c')];
        expect(writableMounts(project(rows)).map((m) => m.container_path)).toEqual(['/mnt/b', '/mnt/c']);
    });
});

describe('mountsThatFit', () => {
    // The three writable mounts of a project, measured as the chip would be drawn with 0, 1, 2 and 3 of
    // them. Each candidate already carries the count pill it needs, which is why the widths grow.
    const total = 3;
    const widths = [70, 130, 190, 250];

    it('prints every path when the header is wide enough, so no count is drawn', () => {
        expect(mountsThatFit(widths, total, 300)).toEqual({ count: 3, hidden: 0 });
    });

    it('prints every path at the width that exactly fits it', () => {
        expect(mountsThatFit(widths, total, 250)).toEqual({ count: 3, hidden: 0 });
    });

    it('counts what the header cannot hold, down to the last run that fits with its count pill', () => {
        expect(mountsThatFit(widths, total, 249)).toEqual({ count: 2, hidden: 1 });
    });

    it('draws the count alone when not one path fits, rather than saying nothing', () => {
        expect(mountsThatFit(widths, total, 69)).toEqual({ count: 0, hidden: 3 });
    });

    it('draws the count alone for a header with no room at all', () => {
        expect(mountsThatFit(widths, total, -20)).toEqual({ count: 0, hidden: 3 });
    });

    it('counts a candidate it was never given a width for', () => {
        // The probe answers one width per candidate; a missing one has not been measured, so it is not drawn.
        expect(mountsThatFit([70], total, 500)).toEqual({ count: 0, hidden: 3 });
    });

    it('answers nothing to count for a project with no mounts', () => {
        expect(mountsThatFit([70], 0, 500)).toEqual({ count: 0, hidden: 0 });
    });
});
