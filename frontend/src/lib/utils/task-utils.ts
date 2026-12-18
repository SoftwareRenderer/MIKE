import type { Task } from '$lib/types';

/** mergeQueuedUpdate merges an update into a task. A queued update is an optimistic local change
 * that may be incomplete, so it is shallow-merged over the task instead of replacing it. */
export function mergeQueuedUpdate(task: Task, updated: Partial<Task>): Task {
    return (updated as any).queued ? { ...task, ...updated } : updated as Task;
}

/**
 * taskIsInFlight is true while the executor can still write to this task's transcript. The vocabulary is
 * `backend/types/exec_state.go`'s, mirrored server-side by `terminalTurnStates`, and a task's `status` is
 * never the answer: stopping a task keeps `in_progress` and moves only `execution_state` to `paused`.
 */
export function taskIsInFlight(executionState: string): boolean {
    return executionState === 'running' || executionState === 'pulling_image';
}

/**
 * hasInFlightDescendant is true while any descendant of taskId holds a run, however deep it sits. It
 * carries its own `seen` set: `parent_task_id` is written by a person or an agent, and a cycle must end
 * rather than hang the render that walked it.
 */
export function hasInFlightDescendant(taskId: string, childrenMap: Map<string, Task[]>): boolean {
    const seen = new Set<string>([taskId]);
    const queue = [...(childrenMap.get(taskId) ?? [])];
    while (queue.length > 0) {
        const row = queue.pop()!;
        if (seen.has(row.id)) continue;
        seen.add(row.id);
        if (taskIsInFlight(row.execution_state)) return true;
        queue.push(...(childrenMap.get(row.id) ?? []));
    }
    return false;
}

/**
 * descendantIdsOf returns every task id below `taskId`, each one once. Its `seen` set ends a
 * `parent_task_id` cycle: `docs/subtask-outline.md → Every branch walk reaches the whole branch`.
 */
export function descendantIdsOf(taskId: string, childrenMap: Map<string, Task[]>): string[] {
    const seen = new Set<string>([taskId]);
    const ids: string[] = [];
    const queue = [...(childrenMap.get(taskId) ?? [])];
    while (queue.length > 0) {
        const task = queue.pop()!;
        if (seen.has(task.id)) continue;
        seen.add(task.id);
        ids.push(task.id);
        queue.push(...(childrenMap.get(task.id) ?? []));
    }
    return ids;
}

/**
 * countWithDescendants counts a task plus the descendants that match `status`, walking only through a
 * matching task: a parent in another column hides its matching child, which is what a column's count
 * means. Every task counts once, however the `parent_task_id` graph is shaped.
 */
export function countWithDescendants(taskId: string, status: string, childrenMap: Map<string, Task[]>): number {
    const seen = new Set<string>([taskId]);
    let count = 1;
    const queue = [...(childrenMap.get(taskId) ?? [])];
    while (queue.length > 0) {
        const task = queue.pop()!;
        if (task.status !== status || seen.has(task.id)) continue;
        seen.add(task.id);
        count++;
        queue.push(...(childrenMap.get(task.id) ?? []));
    }
    return count;
}

/**
 * ancestorsOf returns every ancestor of `task`, nearest first, never the task itself. The chain ends at
 * an id `find` cannot resolve — a task outside the list on screen — and at the first id already seen:
 * `parent_task_id` is written by a person or an agent, and a cycle must end rather than hang the render
 * that walked it.
 */
export function ancestorsOf(task: Task, find: (id: string) => Task | undefined): Task[] {
    const chain: Task[] = [];
    const seen = new Set<string>([task.id]);
    let currentId = task.parent_task_id ?? '';
    while (currentId && !seen.has(currentId)) {
        seen.add(currentId);
        const ancestor = find(currentId);
        if (!ancestor) break;
        chain.push(ancestor);
        currentId = ancestor.parent_task_id ?? '';
    }
    return chain;
}

/** ancestorInProgress is true while some ancestor of this task sits in In Progress. The server refuses
 * the same shape per request (`checkAncestorInProgress` in `backend/api/task.go`). */
export function ancestorInProgress(tasks: Task[], taskId: string): boolean {
    const byId = new Map(tasks.map(t => [t.id, t]));
    const task = byId.get(taskId);
    return !!task && ancestorsOf(task, id => byId.get(id)).some(a => a.status === 'in_progress');
}

/** willConsolidateIntoParent is true when a subtask moved to `targetStatus` joins the column its parent
 * is already in and is folded into the parent's card. An optimistic board update must skip it or the card
 * vanishes mid-action. */
export function willConsolidateIntoParent(task: Task, tasks: Task[], targetStatus: string): boolean {
    return !!task.parent_task_id && tasks.some(t => t.id === task.parent_task_id && t.status === targetStatus);
}

export interface BulkMovePlan {
    /** The moves to send, ancestors before their descendants. */
    movable: string[];
    /** Selected tasks the server would refuse; reported to the user instead of sent. */
    blocked: string[];
    alreadyThere: number;
}

/**
 * planBulkMove chooses which of a batch move's selections to send, and in what order. Nothing already in
 * the target column is sent; the rest is ordered ancestors-first, because the server answers each request
 * from the state the previous one left behind, so an ancestor this batch moves out of In Progress stops
 * blocking.
 */
export function planBulkMove(tasks: Task[], taskIds: string[], targetStatus: string): BulkMovePlan {
    const byId = new Map(tasks.map(t => [t.id, t]));
    const candidates: string[] = [];
    let alreadyThere = 0;
    for (const id of taskIds) {
        const task = byId.get(id);
        if (!task) continue;
        if (task.status === targetStatus) {
            alreadyThere++;
            continue;
        }
        candidates.push(id);
    }

    const decided = new Map<string, boolean>();
    const movable: string[] = [];
    const blocked: string[] = [];
    const depth = (id: string): number => {
        const task = byId.get(id);
        return task ? ancestorsOf(task, other => byId.get(other)).length : 0;
    };

    // Ordering by depth puts every ancestor before its descendants.
    const depthOf = new Map(candidates.map(id => [id, depth(id)]));
    for (const id of [...candidates].sort((a, b) => (depthOf.get(a) ?? 0) - (depthOf.get(b) ?? 0))) {
        const task = byId.get(id)!;
        const moves = targetStatus !== 'backlog' || !task.parent_task_id ||
            !heldByInProgressAncestor(task, byId, decided);
        decided.set(id, moves);
        (moves ? movable : blocked).push(id);
    }
    return { movable, blocked, alreadyThere };
}

/** heldByInProgressAncestor is true when an ancestor keeps this subtask out of Backlog: the ancestor is
 * In Progress and this batch does not move it out of there. An id the batch never decided keeps its
 * status, so it holds. */
function heldByInProgressAncestor(
    task: Task,
    byId: Map<string, Task>,
    decided: Map<string, boolean>,
): boolean {
    return ancestorsOf(task, id => byId.get(id))
        .some(a => a.status === 'in_progress' && !decided.get(a.id));
}

/** resolveBoardLandingColumn is the column the mobile board shows after a project switch: the one
 * holding the most urgent work — Review, else In Progress, else Backlog. Tasks hidden inside a collapsed
 * parent card still count. */
export function resolveBoardLandingColumn(tasks: Pick<Task, 'status'>[]): 'review' | 'in_progress' | 'backlog' {
    if (tasks.some(t => t.status === 'review')) return 'review';
    if (tasks.some(t => t.status === 'in_progress')) return 'in_progress';
    return 'backlog';
}

/** resolveClosedTaskColumn is the column the board lands on when a task view closes: Review when that
 * column holds any other task, otherwise Backlog. */
export function resolveClosedTaskColumn(
    status: string,
    tasks: Pick<Task, 'id' | 'status'>[],
    closedTaskId: string,
): string {
    if (status !== 'done') return status;
    return tasks.some(t => t.id !== closedTaskId && t.status === 'review') ? 'review' : 'backlog';
}

/** filterTopLevelTaskIds reduces a set of task ids to those whose parent is not in the set. Descendants
 * are excluded because the server deletes them with their parent. */
export function filterTopLevelTaskIds(taskIds: string[], tasks: Task[]): string[] {
    const selected = new Set(taskIds);
    const taskById = new Map(tasks.map(t => [t.id, t]));
    return taskIds.filter(id => {
        const task = taskById.get(id);
        if (!task?.parent_task_id) return true;
        return !selected.has(task.parent_task_id);
    });
}

/**
 * Apply a `task_updated` frame to the board on screen, or return null when there is nothing to apply.
 *
 * A task the board has never held is appended only when the frame names this project: the server
 * replays the board frames it buffered for this connection, and those include projects the client
 * switched away from. A task already on the board is updated whatever the frame claims, and one whose
 * project the frame does not name is never appended — refreshing a row the board holds is safe, adding
 * a card of unknown ownership is not.
 */
export function mergeTaskUpdateIntoBoard(tasks: Task[], updated: Task, projectId: string): Task[] | null {
    const idx = tasks.findIndex(t => t.id === updated.id);
    if (idx < 0) return updated.project_id === projectId ? [...tasks, updated] : null;
    if (tasks[idx] === updated) return null;
    return tasks.map((t, i) => (i === idx ? updated : t));
}
