/**
 * review-notify.ts holds the rule for "a task entered Review", with no DOM in it. The signal is the
 * `project_counts` frame, which reaches every client with every project's counts. See docs/notifications.md.
 */
import type { Task } from '$lib/types';
import { sortByLastMoved } from './sort-tasks';

export const REVIEW_STATUS = 'review';

const REVIEW_VIEW_THRESHOLD = 0.5;

/** ReviewBaseline is what this client last knew about a project's Review column. `ids: null` = the count alone. */
export interface ReviewBaseline {
    count: number;
    ids: string[] | null;
}

export function reviewBaseline(count: number, ids: string[] | null): ReviewBaseline {
    return { count, ids };
}

export function tasksInReview(tasks: Task[]): Task[] {
    return tasks.filter(t => t.status === REVIEW_STATUS);
}

/**
 * reviewArrivals are the Review cards new since `baseline`, which the caller takes only after the Review
 * count went up. That is what makes `moved_at` a usable tiebreak: the store restamps it on a column move.
 */
export function reviewArrivals(baseline: ReviewBaseline, current: Task[]): Task[] {
    if (baseline.ids) {
        const seen = new Set(baseline.ids);
        return current.filter(t => !seen.has(t.id));
    }
    if (current.length <= baseline.count) return [];
    if (baseline.count === 0) return current;
    const [newest] = sortByLastMoved(current);
    return newest ? [newest] : [];
}

export interface Span {
    start: number;
    end: number;
}

/** @knipignore The fraction is measured at the threshold's edges; `columnInViewport` answers only yes or no. */
export function visibleFraction(viewport: Span, column: Span): number {
    const width = column.end - column.start;
    if (width <= 0) return 0;
    const inside = Math.min(viewport.end, column.end) - Math.max(viewport.start, column.start);
    return inside <= 0 ? 0 : Math.min(1, inside / width);
}

/** columnInViewport is true when most of the column sits inside the board's scroll viewport. */
export function columnInViewport(viewport: Span, column: Span, threshold = REVIEW_VIEW_THRESHOLD): boolean {
    return visibleFraction(viewport, column) >= threshold;
}

export interface AttentionState {
    documentVisible: boolean;
    documentFocused: boolean;
    /** The project whose Review column sits inside the board's scroll viewport. */
    reviewProject: string | null;
}

/**
 * isLookingAtReview is false for a hidden or unfocused tab, which is looking at nothing whatever is painted in it.
 *
 * @knipignore Each condition is refused on its own; `planReviewNotice` answers for all three at once.
 */
export function isLookingAtReview(state: AttentionState): boolean {
    return state.documentVisible && state.documentFocused && state.reviewProject !== null;
}

export function notableArrivals(arrivals: Task[], openTaskId: string | null, selfMovedIds: Iterable<string>): Task[] {
    const selfMoved = new Set(selfMovedIds);
    return arrivals.filter(t => t.id !== openTaskId && !selfMoved.has(t.id));
}

/** ArrivalGroup is one project's share of a burst: the cards landing in its Review column since it was last read. */
export interface ArrivalGroup {
    projectId: string;
    tasks: Task[];
}

/** ReviewNotice is what one notification speaks for — a task that arrived, or a board several arrivals share. */
export interface ReviewNotice {
    projectId: string;
    count: number;
    /** The task to open, or null when the notification opens `projectId`'s board. */
    task: Task | null;
}

/**
 * planReviewNotice returns one notification for a burst of arrivals: what is in front of the user is not
 * news, one arrival opens its own task, and several open one board — the one with the most waiting, which
 * is where the click is worth taking them.
 */
export function planReviewNotice(
    groups: ArrivalGroup[],
    reviewCounts: Record<string, number>,
    attention: AttentionState,
): ReviewNotice | null {
    const inSight = isLookingAtReview(attention) ? attention.reviewProject : null;
    const unseen = groups.filter(g => g.tasks.length > 0 && g.projectId !== inSight);
    const count = unseen.reduce((sum, g) => sum + g.tasks.length, 0);
    if (count === 0) return null;
    const [first] = unseen;
    if (count === 1 && first) return { projectId: first.projectId, count: 1, task: first.tasks[0] ?? null };
    const fullest = unseen.reduce((best, g) => (outranks(g, best, reviewCounts) ? g : best));
    return { projectId: fullest.projectId, count, task: null };
}

/** waiting counts what a project holds in Review: the last frame's count, or the arrivals when nothing said one. */
function waiting(group: ArrivalGroup, reviewCounts: Record<string, number>): number {
    return reviewCounts[group.projectId] ?? group.tasks.length;
}

function outranks(group: ArrivalGroup, best: ArrivalGroup, reviewCounts: Record<string, number>): boolean {
    const difference = waiting(group, reviewCounts) - waiting(best, reviewCounts);
    if (difference !== 0) return difference > 0;
    if (group.tasks.length !== best.tasks.length) return group.tasks.length > best.tasks.length;
    return group.projectId < best.projectId;
}

/** ShownNotice is a notification this client put up, and what it was standing for. */
export interface ShownNotice {
    tag: string;
    projectId: string;
    /** Null for one that speaks for the column as a whole rather than for a single task. */
    taskId: string | null;
}

/**
 * dismissedTags returns which notifications the user has now seen: the column being in front of them
 * retires every notice of that project, batch included; an open task retires only the notice that names
 * it, because the batch also stands for the tasks still unread in it.
 */
export function dismissedTags(shown: ShownNotice[], openTaskId: string | null, reviewProject: string | null): string[] {
    if (!openTaskId && !reviewProject) return [];
    return shown
        .filter(n => (reviewProject !== null && n.projectId === reviewProject)
            || (openTaskId !== null && n.taskId === openTaskId))
        .map(n => n.tag);
}
