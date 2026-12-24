import type { Project } from '$lib/types';
import { t } from '$lib/i18n';

const SHOWN_LINES = 8;

export interface BoardPending {
    /** The add stopped, and the box holds what git said. */
    failed: boolean;
    /** 0-100 while it measures; `null` draws the bar indeterminate. */
    percent: number | null;
    receivedBytes?: number;
    bytesPerSecond?: number;
    /** What the server last said, or the phrase that names the wait. */
    caption: string;
    /** The lines before the newest one, oldest first. */
    history: string[];
    /** Git's own lines; empty unless the add stopped. */
    detail: string;
}

function clamped(project: Project): number | null {
    const reported = project.cloneProgress;
    // A non-numeric frame has no drawable width.
    return reported === undefined || !Number.isFinite(reported)
        ? null
        : Math.min(100, Math.max(0, Math.round(reported)));
}

function optionalMeasurement(value: number | undefined): number | undefined {
    return value !== undefined && Number.isFinite(value) && value >= 0 ? value : undefined;
}

// cloneBarPercent returns null at 0% and 100% while cloning because object counts omit later work.
// A failed clone retains the last percentage.
export function cloneBarPercent(project: Project): number | null {
    const shown = clamped(project);
    if (project.cloneFailure) return shown;
    return shown !== null && shown > 0 && shown < 100 ? shown : null;
}

// addInProgress reads the placeholder row because clone frames do not update the selected project.
// While it returns non-null, task creation must be refused for the server-unknown project ID.
export function addInProgress(projects: Project[], selectedId: string | undefined): BoardPending | null {
    if (!selectedId) return null;
    const row = projects.find(p => p.id === selectedId);
    if (!row?.cloning) return null;
    const percent = cloneBarPercent(row);
    const failure = row.cloneFailure;
    const lines = (row.cloneLog ?? []).slice(-SHOWN_LINES);
    const receivedBytes = optionalMeasurement(row.cloneReceivedBytes);
    const bytesPerSecond = optionalMeasurement(row.cloneBytesPerSecond);
    const transfer = {
        ...(receivedBytes !== undefined ? { receivedBytes } : {}),
        ...(bytesPerSecond !== undefined ? { bytesPerSecond } : {}),
    };
    if (failure) {
        return { failed: true, percent, ...transfer, caption: failure.message, history: lines, detail: failure.detail };
    }
    return {
        failed: false,
        percent,
        ...transfer,
        caption: lines.length ? lines[lines.length - 1] : t('board.pending.adding'),
        history: lines.slice(0, -1),
        detail: '',
    };
}
