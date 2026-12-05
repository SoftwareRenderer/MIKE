/**
 * queue-ownership.ts decides which window replays the offline queue and which one only reads it. The record
 * is one per browser profile, so the newest window replays and older ones stay silent — still queueing and
 * still showing what it holds, because two senders send each write twice; a closing owner frees it for a reader.
 */

/** QueueOwner is what the `queue-owner` record holds. */
export interface QueueOwner {
    windowId: string;
    /** takenAt is when this window took the record, in ms. No age ends a claim; the owner handing it back
     *  does. `docs/reconnection.md → One window replays the queue`. */
    takenAt: number;
}

/**
 * holdsReplay says whether the replay is this window's to run. No record at all means there was
 * nowhere to write one, and then this window's queue is the only queue.
 */
export function holdsReplay(record: QueueOwner | null, windowId: string): boolean {
    return record === null || record.windowId === windowId;
}

/** shouldReplay says the queue may go out: work waits, nothing holds it, and its retry delay has passed. */
export function shouldReplay(args: {
    hasWork: boolean;
    /** The socket is down, or this app's own requests stopped being answered. */
    held: boolean;
    /** When a replay that failed on the network may be tried again. */
    heldUntil: number;
    now: number;
}): boolean {
    if (!args.hasWork || args.held) return false;
    return args.now >= args.heldUntil;
}
