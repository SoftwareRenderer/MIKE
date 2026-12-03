/** CACHE_MARKER marks data that came from the offline board cache, so the UI can say the screen is cached. */
const CACHE_MARKER = Symbol('fromCache');

/** isFromCache reports whether an object came from the offline cache. */
export function isFromCache(obj: unknown): boolean {
    return (obj as any)?.[CACHE_MARKER] === true;
}

/** markCached stamps an object as cached data. It mutates the object and returns it. */
export function markCached<T extends object>(data: T): T {
    return Object.assign(data, { [CACHE_MARKER]: true }) as T;
}

/** isDisconnectedError says the fetch never reached the server, which is when a cached copy is the
 *  best answer available. Narrower than isTransientError in queue.ts, which also queues: answering
 *  a retryable failure from cache hides a slow server behind an older copy. */
export function isDisconnectedError(e: unknown): boolean {
    return (e as any)?.name === 'TypeError';
}
