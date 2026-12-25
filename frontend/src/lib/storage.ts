// All client-side storage goes through this module; components never touch IndexedDB.
// Single database: `kanban-storage` (DB_VERSION).
//
// Object stores:
//   collapsed-tasks / collapsed-sections / collapsed-diff-files — key 'ids' → string[]
//   drafts             — key: taskId → string (draft chat text)
//   editor-drafts      — key: file path → EditorDraft (unsaved buffer + the file bytes it diverged from)
//   editor-history     — key: file path → PersistedEditorHistory (undo/redo history)
//   editor-tabs        — key: explorerRecordKey → EditorTabState (one screen's tabs, pins and scroll)
//   unsaved-files      — key: explorerRecordKey → string[]
//   offline-queue      — key 'actions' → QueuedAction[]; key 'queue-owner' → the window
//                        that replays the actions (utils/queue-ownership.ts)
//   explorer-layout    — key 'layout' → ExplorerLayout
//   app-settings       — key: setting key → any
//   attachments        — key: taskId → DraftAttachment[]
//   pending-create-files — key: client taskId → PendingCreateFileBatch
//   board-cache        — key: cache type → BoardCacheEntry (projects, board, config
//                        mirror, plus per-task offline content)
//
// `gc()` sweeps records whose project scope is known. Task-keyed drafts, attachments, collapsed
// state and queued writes are removed only by confirmed task deletion. `clearAll()` erases every
// store plus the pre-paint localStorage hints.

// `$lib/i18n` is cycle-free from here: the import surface is `index.ts` →
// `runtime.svelte.ts` → `en.ts`, and none of those reach this module. The pack
// *cache* (`i18n/cache.ts`) does import `$lib/storage`, and it is deliberately not
// part of what `import { t }` pulls in — routing this import through `cache.ts` or
// `boot.ts` would close the loop.
import { t } from '$lib/i18n';
import { holdsReplay, type QueueOwner } from '$lib/utils/queue-ownership';
import { sandboxMountFromPath, taskWorktreeRoot } from '$lib/utils/path';
import { cutCachedRowsFrom, removeCachedRow } from '$lib/utils/chat-window';
import type { Project } from '$lib/types';

// ─── Constants ───────────────────────────────────────────────────────────────

const DB_NAME = 'kanban-storage';
const DB_VERSION = 4;

// Object store names
const STORE_COLLAPSED_TASKS = 'collapsed-tasks';
const STORE_COLLAPSED_SECTIONS = 'collapsed-sections';
const STORE_DRAFTS = 'drafts';
const STORE_EDITOR_DRAFTS = 'editor-drafts';
const STORE_EDITOR_HISTORY = 'editor-history';
const STORE_UNSAVED_FILES = 'unsaved-files';
const STORE_OFFLINE_QUEUE = 'offline-queue';
const STORE_EXPLORER_LAYOUT = 'explorer-layout';
const STORE_COLLAPSED_DIFF_FILES = 'collapsed-diff-files';
const STORE_EDITOR_TABS = 'editor-tabs';
const STORE_APP_SETTINGS = 'app-settings';
const STORE_ATTACHMENTS = 'attachments';
const STORE_PENDING_CREATE_FILES = 'pending-create-files';
const STORE_BOARD_CACHE = 'board-cache';

// Fixed keys for single-value stores
const KEY_IDS = 'ids';
const KEY_ACTIONS = 'actions';
/** Which window replays the queue, beside the actions it replays. */
const KEY_QUEUE_OWNER = 'queue-owner';
const KEY_LAYOUT = 'layout';

/**
 * What separates a task explorer's record key from its project's. A task id and a project id come from one
 * alphabet, so the project half is spelled out in the key rather than trusted to be unique.
 */
const TASK_KEY_SEP = ':task:';

const ALL_STORES = [
    STORE_COLLAPSED_TASKS,
    STORE_COLLAPSED_SECTIONS,
    STORE_DRAFTS,
    STORE_EDITOR_DRAFTS,
    STORE_EDITOR_HISTORY,
    STORE_EDITOR_TABS,
    STORE_UNSAVED_FILES,
    STORE_OFFLINE_QUEUE,
    STORE_EXPLORER_LAYOUT,
    STORE_COLLAPSED_DIFF_FILES,
    STORE_APP_SETTINGS,
    STORE_ATTACHMENTS,
    STORE_PENDING_CREATE_FILES,
    STORE_BOARD_CACHE,
];

// ─── Proxy-to-plain conversion ──────────────────────────────────────────────
// Svelte 5's $state() creates reactive proxies that IndexedDB cannot clone
// (structured clone algorithm rejects Proxy objects). Convert to plain values.

/** Convert a Svelte 5 $state proxy to a plain value for IndexedDB storage. */
function toPlain<T>(value: T): T {
    if (value === null || value === undefined) return value;
    const type = typeof value;
    if (type !== 'object') return value; // primitives (string, number, boolean)
    if (Array.isArray(value)) return value.map(toPlain) as unknown as T;
    if (value instanceof Set) return [...value].map(toPlain) as unknown as T;
    if (value instanceof Date) return value;
    // Blob and File values must remain structured-clone values.
    if (typeof Blob !== 'undefined' && value instanceof Blob) return value;
    // Plain object — recurse into values
    return Object.fromEntries(Object.entries(value).map(([k, v]) => [k, toPlain(v)])) as T;
}

// ─── Database access ─────────────────────────────────────────────────────────

let dbPromise: Promise<IDBDatabase> | null = null;

/** Open (or create) the kanban-storage IndexedDB database. */
function openDB(): Promise<IDBDatabase> {
    if (dbPromise) return dbPromise;

    dbPromise = new Promise((resolve, reject) => {
        if (typeof indexedDB === 'undefined') {
            reject(new Error(t('storage.unavailable')));
            return;
        }

        const request = indexedDB.open(DB_NAME, DB_VERSION);

        request.onupgradeneeded = (event: any) => {
            const db = event.target.result as IDBDatabase;
            // One loop creates what is missing, so it covers a first boot and a migration from any older
            // version alike. A per-version block naming a store the loop already covers is dead.
            for (const store of ALL_STORES) {
                if (!db.objectStoreNames.contains(store)) {
                    db.createObjectStore(store);
                }
            }
        };

        request.onsuccess = () => {
            resolve(request.result);
        };

        request.onerror = () => {
            reject(request.error);
            dbPromise = null; // Allow retry
        };
    });

    return dbPromise;
}

// ─── Generic IndexedDB helpers ───────────────────────────────────────────────

/** Get a raw value from an object store by key. Returns `null` if not found or on error. */
async function dbGetRaw(store: string, key: string): Promise<any> {
    try {
        const db = await openDB();
        return new Promise((resolve) => {
            const tx = db.transaction(store, 'readonly');
            const s = tx.objectStore(store);
            const req = s.get(key);
            req.onsuccess = () => resolve(req.result ?? null);
            req.onerror = () => resolve(null);
        });
    } catch {
        return null;
    }
}

/** Get a value typed as T. When `validate` is provided, returns `null` if the stored value
    doesn't pass validation (e.g., corrupted data). Without validator, returns raw value or null. */
async function dbGet<T>(store: string, key: string, validate?: (v: any) => v is T): Promise<T | null> {
    const raw = await dbGetRaw(store, key);
    if (raw === null) return null;
    if (validate && !validate(raw)) return null;
    return raw as T;
}

/** Type guard: value is a non-null array. */
function isArray(v: any): v is any[] {
    return Array.isArray(v);
}

/** Put a value into an object store by key. Converts Svelte 5 $state proxies to plain values. */
async function dbPut<T>(store: string, key: string, value: T): Promise<void> {
    try {
        const db = await openDB();
        return new Promise((resolve, reject) => {
            const tx = db.transaction(store, 'readwrite');
            tx.objectStore(store).put(toPlain(value), key);
            tx.oncomplete = () => resolve();
            tx.onerror = () => reject(tx.error);
        });
    } catch {
        // IndexedDB unavailable — silently ignore
    }
}

async function dbPutRequired<T>(store: string, key: string, value: T): Promise<void> {
    const db = await openDB();
    await new Promise<void>((resolve, reject) => {
        const tx = db.transaction(store, 'readwrite');
        tx.objectStore(store).put(toPlain(value), key);
        tx.oncomplete = () => resolve();
        tx.onerror = () => reject(tx.error);
        tx.onabort = () => reject(tx.error);
    });
}

/** Delete a key from an object store. */
async function dbDelete(store: string, key: string): Promise<void> {
    try {
        const db = await openDB();
        return new Promise((resolve) => {
            const tx = db.transaction(store, 'readwrite');
            tx.objectStore(store).delete(key);
            tx.oncomplete = () => resolve();
        });
    } catch { /* ignore */ }
}

/** Get all keys from an object store. */
async function dbGetAllKeys(store: string): Promise<string[]> {
    try {
        const db = await openDB();
        return new Promise((resolve) => {
            const tx = db.transaction(store, 'readonly');
            const req = tx.objectStore(store).getAllKeys();
            req.onsuccess = () => resolve(req.result as string[]);
            req.onerror = () => resolve([]);
        });
    } catch {
        return [];
    }
}

/** Delete multiple keys from an object store. */
async function dbDeleteKeys(store: string, keys: string[]): Promise<void> {
    try {
        const db = await openDB();
        return new Promise((resolve) => {
            const tx = db.transaction(store, 'readwrite');
            const s = tx.objectStore(store);
            for (const key of keys) {
                s.delete(key);
            }
            tx.oncomplete = () => resolve();
        });
    } catch { /* ignore */ }
}

// ─── Draft text (IndexedDB: drafts store) ────────────────────────────────────

/** Get saved draft text for a task. Returns `null` if no draft exists. */
export async function getDraftText(taskId: string): Promise<string | null> {
    return dbGet<string>(STORE_DRAFTS, taskId);
}

/** Save draft text for a task. Pass empty string to clear. */
export async function setDraftText(taskId: string, text: string): Promise<void> {
    if (!text) {
        return dbDelete(STORE_DRAFTS, taskId);
    }
    return dbPut(STORE_DRAFTS, taskId, text);
}

// ─── Branch editor drafts (IndexedDB: editor-drafts store) ──────────────────
// A draft is the buffer this browser left plus the file bytes it diverged from, because reopening a file
// whose content moved underneath it is a three-way merge, and a merge with no base can only pick a side.

export interface EditorDraft {
    /** The unsaved buffer. */
    text: string;
    /** What the file held when `text` diverged from it; null when that is unknown. */
    base: string | null;
}

/** Read one stored value as a draft, including the bare string an older build wrote. */
function asEditorDraft(raw: unknown): EditorDraft | null {
    if (typeof raw === 'string') return { text: raw, base: null };
    if (raw && typeof raw === 'object') {
        const rec = raw as Partial<EditorDraft>;
        if (typeof rec.text === 'string') {
            return { text: rec.text, base: typeof rec.base === 'string' ? rec.base : null };
        }
    }
    return null;
}

/** Get the saved draft for a file, with the bytes it diverged from. `null` when there is none. */
export async function getEditorDraft(path: string): Promise<EditorDraft | null> {
    return asEditorDraft(await dbGetRaw(STORE_EDITOR_DRAFTS, path));
}

/**
 * Store the buffer a file's editor holds, naming the file bytes it sits on. Pass what was last read from
 * or written to that file, never the buffer itself, which would make the merge do nothing.
 */
export async function setEditorDraft(path: string, text: string, base: string | null): Promise<void> {
    return dbPut(STORE_EDITOR_DRAFTS, path, { text, base } satisfies EditorDraft);
}

/** Remove draft content for a file. */
export async function clearEditorDraft(path: string): Promise<void> {
    return dbDelete(STORE_EDITOR_DRAFTS, path);
}

// ─── Editor undo/redo history (IndexedDB: editor-history store) ──────────────
// Stores a base snapshot + deltas (from/to/insert) so undo/redo survives refreshes.
// Max 1000 delta entries per file. FIFO. Entries older than 72h are discarded.

export interface EditorDelta {
    from: number;
    to: number;
    insert: string;
}

/**
 * The undo chain as it is written to IndexedDB. Distinct from `$lib/utils/editor-history`'s
 * `EditorHistory`, which is a live editor's undo stack as its chrome sees it.
 */
export interface PersistedEditorHistory {
    // Timestamp when this history was created (ms)
    ts: number;
    // Base document content (first snapshot)
    base: string;
    // Ordered list of deltas applied on top of base (and each other)
    deltas: EditorDelta[];
}

const MAX_HISTORY_DELTAS = 1000;
const HISTORY_MAX_AGE_MS = 72 * 60 * 60 * 1000; // 72 hours

/** Load persisted undo/redo history for a file. Returns `null` if none exists or expired. */
export async function loadEditorHistory(path: string): Promise<PersistedEditorHistory | null> {
    const history = await dbGet<PersistedEditorHistory>(STORE_EDITOR_HISTORY, path);
    if (history && Date.now() - history.ts > HISTORY_MAX_AGE_MS) {
        await clearEditorHistory(path);
        return null;
    }
    return history;
}

/** Save undo/redo history for a file. Appends a new delta. */
export async function saveEditorHistory(path: string, base: string, deltas: EditorDelta[]): Promise<void> {
    const trimmed = deltas.slice(-MAX_HISTORY_DELTAS);
    return dbPut(STORE_EDITOR_HISTORY, path, { ts: Date.now(), base, deltas: trimmed });
}

/** Clear undo/redo history for a file. */
export async function clearEditorHistory(path: string): Promise<void> {
    return dbDelete(STORE_EDITOR_HISTORY, path);
}

// ─── Unsaved files (IndexedDB: unsaved-files store) ─────────────────────────

/** Load the unsaved file paths one explorer screen recorded. */
export async function loadUnsavedFiles(recordKey: string): Promise<string[]> {
    const result = await dbGet<string[]>(STORE_UNSAVED_FILES, recordKey, isArray);
    return result ?? [];
}

/** Save the unsaved file paths one explorer screen recorded. */
export async function saveUnsavedFiles(recordKey: string, paths: string[]): Promise<void> {
    return dbPut(STORE_UNSAVED_FILES, recordKey, paths);
}

// ─── Explorer layout (IndexedDB: explorer-layout store) ─────────────────────

export interface ExplorerLayout {
    leftWidth: number;
    rightWidth: number;
    splitRatio: number;
}

const DEFAULT_EXPLORER_LAYOUT: ExplorerLayout = {
    leftWidth: 250,
    rightWidth: 180,
    splitRatio: 0.5,
};

/** Load saved explorer column layout. Returns defaults if none saved. */
export async function loadExplorerLayout(): Promise<ExplorerLayout> {
    const saved = await dbGet<Partial<ExplorerLayout>>(STORE_EXPLORER_LAYOUT, KEY_LAYOUT);
    if (saved) {
        return {
            leftWidth: saved.leftWidth ?? DEFAULT_EXPLORER_LAYOUT.leftWidth,
            rightWidth: saved.rightWidth ?? DEFAULT_EXPLORER_LAYOUT.rightWidth,
            splitRatio: saved.splitRatio ?? DEFAULT_EXPLORER_LAYOUT.splitRatio,
        };
    }
    return { ...DEFAULT_EXPLORER_LAYOUT };
}

/** Save explorer column layout. */
export async function saveExplorerLayout(layout: ExplorerLayout): Promise<void> {
    return dbPut(STORE_EXPLORER_LAYOUT, KEY_LAYOUT, layout);
}

// ─── Collapsed tasks (IndexedDB: collapsed-tasks store) ─────────────────────

/** Load collapsed task IDs. */
export async function loadCollapsedTasks(): Promise<Set<string>> {
    const ids = await dbGet<string[]>(STORE_COLLAPSED_TASKS, KEY_IDS, isArray);
    return ids ? new Set(ids) : new Set();
}

/** Save collapsed task IDs. */
// @knipignore Unit fixtures seed the collapsed-task record directly.
export async function saveCollapsedTasks(ids: Set<string>): Promise<void> {
    return dbPut(STORE_COLLAPSED_TASKS, KEY_IDS, [...ids]);
}

let collapsedUpdateTail: Promise<void> = Promise.resolve();

/** Serialize read-modify-write transactions so concurrent cleanup cannot lose an ID. */
export function updateCollapsedTasks(
    change: (collapsed: Set<string>) => void,
): Promise<Set<string>> {
    const result = collapsedUpdateTail.then(() => updateCollapsedTasksRecord(change));
    collapsedUpdateTail = result.then(() => undefined, () => undefined);
    return result;
}

async function updateCollapsedTasksRecord(
    change: (collapsed: Set<string>) => void,
): Promise<Set<string>> {
    try {
        const db = await openDB();
        return await new Promise<Set<string>>((resolve, reject) => {
            const tx = db.transaction(STORE_COLLAPSED_TASKS, 'readwrite');
            const store = tx.objectStore(STORE_COLLAPSED_TASKS);
            const request = store.get(KEY_IDS);
            request.onsuccess = () => {
                const collapsed = new Set<string>(isArray(request.result) ? request.result : []);
                try {
                    change(collapsed);
                } catch (error) {
                    tx.abort();
                    reject(error);
                    return;
                }
                store.put(toPlain([...collapsed]), KEY_IDS);
                tx.oncomplete = () => resolve(collapsed);
            };
            request.onerror = () => reject(request.error);
            tx.onerror = () => reject(tx.error);
            tx.onabort = () => reject(tx.error);
        });
    } catch {
        const collapsed = await loadCollapsedTasks();
        change(collapsed);
        await saveCollapsedTasks(collapsed);
        return collapsed;
    }
}

// ─── Collapsed board sections (IndexedDB: collapsed-sections store) ─────────

/** Load collapsed board section IDs. */
export async function loadCollapsedSections(): Promise<Set<string>> {
    const ids = await dbGet<string[]>(STORE_COLLAPSED_SECTIONS, KEY_IDS, isArray);
    return ids ? new Set(ids) : new Set();
}

/** Save collapsed board section IDs. */
export async function saveCollapsedSections(ids: Set<string>): Promise<void> {
    return dbPut(STORE_COLLAPSED_SECTIONS, KEY_IDS, [...ids]);
}

// ─── Offline queue (IndexedDB: offline-queue store) ─────────────────────────

export interface QueuedAction {
    id: string;
    type: string;
    params: Record<string, any>;
    timestamp: number;
}

/** Load offline queue. */
export async function loadQueue(): Promise<QueuedAction[]> {
    const result = await dbGet<QueuedAction[]>(STORE_OFFLINE_QUEUE, KEY_ACTIONS, isArray);
    return result ?? [];
}

let queueUpdateTail: Promise<void> = Promise.resolve();

/**
 * Read, change and write the queue in one transaction so updates from other windows are not overwritten.
 * Updates in this window are serialized; `heldElsewhere` is used only when no record can be read.
 */
export function updateQueue(
    change: (held: QueuedAction[]) => QueuedAction[],
    heldElsewhere: QueuedAction[] = [],
): Promise<QueuedAction[]> {
    const result = queueUpdateTail.then(() => updateQueueRecord(change, heldElsewhere));
    queueUpdateTail = result.then(() => undefined, () => undefined);
    return result;
}

async function updateQueueRecord(
    change: (held: QueuedAction[]) => QueuedAction[],
    heldElsewhere: QueuedAction[] = [],
): Promise<QueuedAction[]> {
    try {
        const db = await openDB();
        return await new Promise<QueuedAction[]>((resolve, reject) => {
            const tx = db.transaction(STORE_OFFLINE_QUEUE, 'readwrite');
            const store = tx.objectStore(STORE_OFFLINE_QUEUE);
            const request = store.get(KEY_ACTIONS);
            request.onsuccess = () => {
                const held: QueuedAction[] = isArray(request.result) ? request.result : [];
                const next = change(held);
                store.put(toPlain(next), KEY_ACTIONS);
                tx.oncomplete = () => resolve(next);
            };
            request.onerror = () => reject(request.error);
            tx.onerror = () => reject(tx.error);
        });
    } catch {
        return change(heldElsewhere);
    }
}

/** A stored claim on the replay, or null when the key holds nothing usable. */
function readOwner(raw: { windowId?: unknown; takenAt?: unknown } | null): QueueOwner | null {
    if (!raw || typeof raw.windowId !== 'string' || typeof raw.takenAt !== 'number') return null;
    return { windowId: raw.windowId, takenAt: raw.takenAt };
}

/** Which window replays the queue, and why only one window does: `utils/queue-ownership.ts`. */
async function loadQueueOwner(): Promise<QueueOwner | null> {
    return readOwner(await dbGet<{ windowId?: unknown; takenAt?: unknown }>(STORE_OFFLINE_QUEUE, KEY_QUEUE_OWNER));
}

/**
 * Read the claim, decide what it becomes, write it back — one `readwrite` transaction, so two windows booting
 * together cannot both be told the record is empty. `decide` returning null hands the key back.
 */
async function changeQueueOwner(decide: (held: QueueOwner | null) => QueueOwner | null): Promise<void> {
    try {
        const db = await openDB();
        await new Promise<void>((resolve, reject) => {
            const tx = db.transaction(STORE_OFFLINE_QUEUE, 'readwrite');
            const store = tx.objectStore(STORE_OFFLINE_QUEUE);
            const request = store.get(KEY_QUEUE_OWNER);
            request.onsuccess = () => {
                const next = decide(readOwner(request.result));
                if (next === null) store.delete(KEY_QUEUE_OWNER);
                else store.put(toPlain(next), KEY_QUEUE_OWNER);
                tx.oncomplete = () => resolve();
            };
            request.onerror = () => reject(request.error);
            tx.onerror = () => reject(tx.error);
        });
    } catch {
        // No IndexedDB: there is no record to share, so the asking window is the only window there is.
    }
}

/** Write the claim, then ask the record who owns it — two writers leave the later write's name there. */
async function takeReplay(decide: (held: QueueOwner | null) => QueueOwner, owner: QueueOwner): Promise<boolean> {
    await changeQueueOwner(decide);
    return holdsReplay(await loadQueueOwner(), owner.windowId);
}

/** Take the replay from whoever holds it: the boot move of the newest window. */
export function seizeQueue(owner: QueueOwner): Promise<boolean> {
    return takeReplay(() => owner, owner);
}

/** Take the replay while nobody holds it: what a window does once the owner has let go. */
export function claimQueue(owner: QueueOwner): Promise<boolean> {
    return takeReplay(held => held ?? owner, owner);
}

/** Give up the replay, and only if this window still holds it. */
export async function releaseQueue(windowId: string): Promise<void> {
    await changeQueueOwner(held => (held && held.windowId === windowId ? null : held));
}

// ─── Draft attachments (IndexedDB: attachments store) ───────────────────────

/** Serializable draft attachment (no File objects — only base64 data). */
export interface DraftAttachment {
    mimeType: string;
    data: string;   // base64-encoded image data
}

/** Save draft attachments for a task. Pass empty array to clear. */
export async function saveDraftAttachments(taskId: string, attachments: DraftAttachment[]): Promise<void> {
    if (attachments.length === 0) {
        return dbDelete(STORE_ATTACHMENTS, taskId);
    }
    return dbPut(STORE_ATTACHMENTS, taskId, attachments);
}

/** Load draft attachments for a task. Returns empty array if none exist. */
export async function loadDraftAttachments(taskId: string): Promise<DraftAttachment[]> {
    const result = await dbGet<DraftAttachment[]>(STORE_ATTACHMENTS, taskId, isArray);
    return result ?? [];
}

/** Remove draft attachments for a task. */
export async function clearDraftAttachments(taskId: string): Promise<void> {
    return dbDelete(STORE_ATTACHMENTS, taskId);
}

// ─── Files awaiting a create-task worktree (IndexedDB: pending-create-files) ─

export interface PendingCreateFile {
    id: string;
    name: string;
    file: File;
}

/** The client ID is the storage key; taskId is added after server creation. */
export interface PendingCreateFileBatch {
    clientTaskId: string;
    taskId?: string;
    files: PendingCreateFile[];
}

function asPendingCreateFileBatch(raw: unknown): PendingCreateFileBatch | null {
    if (!raw || typeof raw !== 'object') return null;
    const batch = raw as Partial<PendingCreateFileBatch>;
    if (typeof batch.clientTaskId !== 'string' || !Array.isArray(batch.files)) return null;
    return batch as PendingCreateFileBatch;
}

/** Save pending files; an empty list removes the record. */
export async function savePendingCreateFiles(clientTaskId: string, files: PendingCreateFile[]): Promise<boolean> {
    if (files.length === 0) {
        await clearPendingCreateFiles(clientTaskId);
        return true;
    }
    const held = asPendingCreateFileBatch(await dbGetRaw(STORE_PENDING_CREATE_FILES, clientTaskId));
    const batch: PendingCreateFileBatch = { clientTaskId, taskId: held?.taskId, files };
    try {
        await dbPutRequired(STORE_PENDING_CREATE_FILES, clientTaskId, batch);
        return true;
    } catch {
        return false;
    }
}

export async function loadPendingCreateFileBatch(clientTaskId: string): Promise<PendingCreateFileBatch | null> {
    return asPendingCreateFileBatch(await dbGetRaw(STORE_PENDING_CREATE_FILES, clientTaskId));
}

/** @knipignore The pending-file tests use this convenience reader for one batch's files. */
export async function loadPendingCreateFiles(clientTaskId: string): Promise<PendingCreateFile[]> {
    return (await loadPendingCreateFileBatch(clientTaskId))?.files ?? [];
}

// Keep the optimistic key when recording the server ID.
export async function setPendingCreateTaskId(clientTaskId: string, taskId: string): Promise<void> {
    const held = await loadPendingCreateFileBatch(clientTaskId);
    if (!held) return;
    await dbPut(STORE_PENDING_CREATE_FILES, clientTaskId, { ...held, taskId }).catch(() => {});
}

export async function clearPendingCreateFiles(clientTaskId: string): Promise<void> {
    return dbDelete(STORE_PENDING_CREATE_FILES, clientTaskId);
}

// Remove records keyed by the optimistic or server task ID.
// @knipignore Unit fixtures verify pending-file ID-alias cleanup directly.
export async function clearPendingCreateFilesForTask(taskId: string): Promise<void> {
    const keys = await dbGetAllKeys(STORE_PENDING_CREATE_FILES);
    for (const key of keys) {
        const held = asPendingCreateFileBatch(await dbGetRaw(STORE_PENDING_CREATE_FILES, key));
        if (key === taskId || held?.clientTaskId === taskId || held?.taskId === taskId) {
            await dbDelete(STORE_PENDING_CREATE_FILES, key);
        }
    }
}

// ─── App settings (IndexedDB: app-settings store) ───────────────────────────
// Generic key-value store for component-level settings (terminal height, panel ratios, sidebar, etc.)

/** Load an app setting by key. Returns `defaultValue` if not found. */
export async function loadAppSetting<T>(key: string, defaultValue: T): Promise<T> {
    const value = await dbGet<T>(STORE_APP_SETTINGS, key);
    return value ?? defaultValue;
}

/** Save an app setting by key. */
export async function saveAppSetting<T>(key: string, value: T): Promise<void> {
    return dbPut(STORE_APP_SETTINGS, key, value);
}

/**
 * Remove an app setting by key.
 *
 * Deleting is not the same as saving `null`: a cache that must stop being
 * readable (a language pack that is no longer enabled) has to leave no entry
 * behind, or the next boot can read what the user already turned off.
 */
export async function deleteAppSetting(key: string): Promise<void> {
    return dbDelete(STORE_APP_SETTINGS, key);
}

// ─── Collapsed diff files (IndexedDB: collapsed-diff-files store) ────────────

/**
 * One record per diff view, not one for the whole app: the working panel and a checkpoint's overlay can be
 * open at the same time over different comparisons, and each one prunes its record to the paths it shows —
 * shared, they erase each other. `working` takes the bare `ids` key, which is the record a browser already
 * holds, so a reader's collapsed files survive the split.
 */
function collapsedDiffKey(scope: string): string {
    return scope === 'working' ? KEY_IDS : `${KEY_IDS}:${scope}`;
}

/** Load collapsed diff file paths for one diff view. */
export async function loadCollapsedDiffFiles(scope: string): Promise<Set<string>> {
    const ids = await dbGet<string[]>(STORE_COLLAPSED_DIFF_FILES, collapsedDiffKey(scope), isArray);
    return ids ? new Set(ids) : new Set();
}

/** Save collapsed diff file paths for one diff view. */
export async function saveCollapsedDiffFiles(scope: string, ids: Set<string>): Promise<void> {
    return dbPut(STORE_COLLAPSED_DIFF_FILES, collapsedDiffKey(scope), [...ids]);
}

// ─── Garbage collection ─────────────────────────────────────────────────────

/**
 * Every path an editor can key a record by for the projects named: the checkout on the host, the container's
 * mount for a sandboxed project, and that project's task worktrees under the workspace. A root missing here
 * erases a buffer that is live, so an empty project list answers empty and the caller sweeps nothing.
 */
export function editorRecordRoots(
    projects: readonly Pick<Project, 'id' | 'path' | 'sandbox_enabled'>[],
    workspaceDir?: string,
): Set<string> {
    const roots = new Set<string>();
    for (const project of projects) {
        if (!project.path) continue;
        roots.add(project.path);
        const mount = project.sandbox_enabled ? sandboxMountFromPath(project.path) : '';
        if (mount) roots.add(mount);
        if (workspaceDir) roots.add(`${workspaceDir}/${project.id}`);
    }
    return roots;
}

/**
 * Sweep records whose project scope is authoritative. Task-keyed drafts, attachments, collapsed
 * state, pending files and queued writes are left for confirmed deletion cleanup.
 *
 * @param allProjectPaths Paths an editor record may legally be keyed by (`editorRecordRoots`); if provided,
 *                        also cleans the editor records of projects that are gone
 * @param allProjectIds Optional set of valid project IDs; if provided, also cleans stale project-owned caches
 */
export async function gc(allProjectPaths?: Set<string>, allProjectIds?: Set<string>): Promise<void> {
    if (allProjectPaths) {
        await cleanEditorRecordsByProject(allProjectPaths);
    }

    if (allProjectIds) {
        await cleanBoardCacheByProject(allProjectIds);
        await cleanExplorerRecordsByProject(allProjectIds);
    }
}

async function forgetCollapsedTask(taskId: string): Promise<void> {
    await updateCollapsedTasks(collapsed => {
        collapsed.delete(taskId);
    });
}

/** Match a queued action to the confirmed task in the same project. */
function actionReferencesTask(action: QueuedAction, projectId: string, taskId: string): boolean {
    const params = action.params ?? {};
    if (params.projectId !== projectId) return false;
    if (params.taskId === taskId) return true;
    if (action.type === 'createTask') {
        return params.taskData?.id === taskId || params.clientToken === taskId;
    }
    if (action.type === 'finalizeCreateTask') return params.clientTaskId === taskId;
    return false;
}

/** Remove queued work for one confirmed task; board absence never calls this. */
async function cleanQueueForTask(projectId: string, taskId: string): Promise<void> {
    await updateQueue(held => held.filter(action => !actionReferencesTask(action, projectId, taskId)));
}

/** Remove the editor records for files in projects that no longer exist: the buffer and the undo chain that
 *  rode with it, both keyed by the file's path. */
async function cleanEditorRecordsByProject(allProjectPaths: Set<string>): Promise<void> {
    const roots = [...allProjectPaths];
    const live = (path: string) => allProjectPaths.has(path) || roots.some(p => path.startsWith(p + '/'));
    for (const store of [STORE_EDITOR_DRAFTS, STORE_EDITOR_HISTORY]) {
        const toDelete = (await dbGetAllKeys(store)).filter(path => !live(path));
        if (toDelete.length > 0) {
            await dbDeleteKeys(store, toDelete);
        }
    }
}

/** The project an explorer record belongs to: a task's record carries its project in its own key. */
function recordOwnerProject(key: string): string {
    const sep = key.indexOf(TASK_KEY_SEP);
    return sep < 0 ? key : key.slice(0, sep);
}

/** Remove the explorer records of projects that no longer exist. A task's record goes with its project. */
async function cleanExplorerRecordsByProject(allProjectIds: Set<string>): Promise<void> {
    for (const store of [STORE_EDITOR_TABS, STORE_UNSAVED_FILES]) {
        const toDelete = (await dbGetAllKeys(store)).filter(key => !allProjectIds.has(recordOwnerProject(key)));
        if (toDelete.length > 0) await dbDeleteKeys(store, toDelete);
    }
}

/** The project named by a board or per-task content cache key. */
function boardCacheProject(key: string): string | null {
    if (key.startsWith('board:')) return key.slice(6);
    return taskContentCacheOwner(key)?.projectId ?? null;
}

async function cleanBoardCacheByProject(allProjectIds: Set<string>): Promise<void> {
    const keys = await dbGetAllKeys(STORE_BOARD_CACHE);
    const toDelete = keys.filter(key => {
        const projectId = boardCacheProject(key);
        return projectId !== null && !allProjectIds.has(projectId);
    });
    if (toDelete.length > 0) {
        await dbDeleteKeys(STORE_BOARD_CACHE, toDelete);
    }
}

const TASK_CONTENT_CACHE_TYPES = new Set(['messages', 'message-full', 'diff', 'done-stats', 'queued-failed']);

function taskContentCacheOwner(key: string): { projectId: string; taskId: string } | null {
    const parts = key.split(':');
    if (parts.length < 3 || !TASK_CONTENT_CACHE_TYPES.has(parts[0])) return null;
    return { projectId: parts[1], taskId: parts[2] };
}

/** Remove content caches for one confirmed-deleted task. */
async function cleanTaskContentCacheForTask(projectId: string, taskId: string): Promise<void> {
    const keys = await dbGetAllKeys(STORE_BOARD_CACHE);
    const toDelete = keys.filter(key => {
        const owner = taskContentCacheOwner(key);
        return owner?.projectId === projectId && owner.taskId === taskId;
    });
    if (toDelete.length > 0) await dbDeleteKeys(STORE_BOARD_CACHE, toDelete);
}

// ─── Board cache (IndexedDB: board-cache store) ─────────────────────────────
// Lightweight mirror of server state for offline rendering.
// Stores projects list, per-project board state, and app config.
// Also stores per-task content caches for offline viewing:
//   'messages:<projectId>:<taskId>',
//   'message-full:<projectId>:<taskId>:<messageId>',
//   'diff:<projectId>:<taskId>'
//   'queued-failed:<projectId>:<taskId>'

export interface BoardCacheEntry {
    data: unknown;
    cachedAt: number;  // epoch ms
}

/** Cache key for a project's board. */
export function boardCacheKey(projectId: string): string {
    return `board:${projectId}`;
}

/** Cache key for a task's message list. */
export function messagesCacheKey(projectId: string, taskId: string): string {
    return `messages:${projectId}:${taskId}`;
}

/** Cache key for a single message's full content. */
export function messageFullCacheKey(projectId: string, taskId: string, messageId: string): string {
    return `message-full:${projectId}:${taskId}:${messageId}`;
}

/** Cache key for a task's current worktree diff. */
export function diffCacheKey(projectId: string, taskId: string): string {
    return `diff:${projectId}:${taskId}`;
}

/** Cache key for a done task's immutable branch-tip diff (full REST response). */
export function doneDiffCacheKey(projectId: string, taskId: string, headRef: string): string {
    return `diff:${projectId}:${taskId}:${headRef}`;
}

/** Cache key for a done task's cached diff stats + the updated_at they were observed at. */
export function doneStatsCacheKey(projectId: string, taskId: string): string {
    return `done-stats:${projectId}:${taskId}`;
}

/** Cache key for the sends the server refused on one task. */
export function refusedSendsCacheKey(projectId: string, taskId: string): string {
    return `queued-failed:${projectId}:${taskId}`;
}

/** Save a value to the board cache. */
export async function setBoardCache(key: string, value: unknown): Promise<void> {
    return dbPut(STORE_BOARD_CACHE, key, { data: value, cachedAt: Date.now() });
}

/** Load a value from the board cache. Returns `null` if not found. */
export async function getBoardCache<T>(key: string): Promise<T | null> {
    const entry = await getBoardCacheEntry(key);
    return entry ? (entry.data as T) : null;
}

/** The cached value and the moment it was written, which `getBoardCache` throws away. */
export async function getBoardCacheEntry(key: string): Promise<BoardCacheEntry | null> {
    return (await dbGet<BoardCacheEntry>(STORE_BOARD_CACHE, key)) ?? null;
}

/** Remove a value from the board cache. */
export async function removeBoardCache(key: string): Promise<void> {
    return dbDelete(STORE_BOARD_CACHE, key);
}

/** Take a row the server deleted out of the task's mirrored conversation, its `message-full:` copy with it. */
export async function dropCachedMessage(projectId: string, taskId: string, id: string): Promise<void> {
    await pruneMessagesMirror(projectId, taskId, held => removeCachedRow(held, id));
}

/** Take a row and every mirrored row after it out of the task's mirrored conversation. */
export async function cutCachedMessagesFrom(projectId: string, taskId: string, fromId: string): Promise<void> {
    await pruneMessagesMirror(projectId, taskId, held => cutCachedRowsFrom(held, fromId));
}

/** Rewrite the mirrored conversation to what `cut` answers, or drop the entry when it answers `null`. The
 * rows that leave take their `message-full:` copies with them, which `getTaskMessageFull` falls back to.
 *
 * A delete has to reach this mirror and not only the screen: an open with no read draws these rows, and a
 * read only ever widens them — `docs/api-contract.md`. A storage fault stays in here, because a mirror the
 * browser cannot rewrite costs the offline view, not the delete. */
async function pruneMessagesMirror(
    projectId: string, taskId: string,
    cut: (held: Array<{ id: string }>) => Array<{ id: string }> | null,
): Promise<void> {
    const key = messagesCacheKey(projectId, taskId);
    try {
        const held = await getBoardCache<{ messages?: Array<{ id: string }> }>(key);
        const rows = held?.messages;
        if (!Array.isArray(rows)) return;
        const kept = cut(rows);
        const keptIds = new Set((kept ?? []).map(r => r.id));
        const gone = kept === null ? rows : rows.filter(r => !keptIds.has(r.id));
        for (const row of gone) await dbDelete(STORE_BOARD_CACHE, messageFullCacheKey(projectId, taskId, row.id));
        if (gone.length === 0) return;
        if (!kept || kept.length === 0) {
            await dbDelete(STORE_BOARD_CACHE, key);
            return;
        }
        await setBoardCache(key, { ...held, messages: kept });
    } catch { /* the next read writes the mirror again */ }
}

// ─── Explorer records (IndexedDB: editor-tabs + unsaved-files stores) ────────
// What one explorer screen remembers, under `explorerRecordKey`: the files it left open, where each pane and
// the file listing were scrolled, and which of those files held unsaved text. `docs/reconnection.md` owns the
// rules; a screen is the project's own explorer or one task's, never the two sharing one record.

interface EditorTabFile {
    path: string;
    targetLine: number;
}

export interface EditorTabState {
    openFiles: EditorTabFile[];
    activeFilePath: string;
    pinnedFiles: string[];
    scrollTops?: Record<string, number>;
    fileListScroll?: number;
}

/** The key of one explorer screen's records: the project's explorer keeps the bare project id, and a task's
 *  explorer hangs its record off that. */
export function explorerRecordKey(projectId: string, taskId?: string): string {
    return taskId ? `${projectId}${TASK_KEY_SEP}${taskId}` : projectId;
}

/** Load the tab state of one explorer screen. Returns `null` if none exists. */
export async function loadEditorTabs(recordKey: string): Promise<EditorTabState | null> {
    return dbGet<EditorTabState>(STORE_EDITOR_TABS, recordKey);
}

/** Save the tab state of one explorer screen. */
export async function saveEditorTabs(recordKey: string, state: EditorTabState): Promise<void> {
    return dbPut(STORE_EDITOR_TABS, recordKey, state);
}

/** What `forgetTaskExplorer` takes from its caller. */
export interface ForgetTaskExplorer {
    /** `config.workspace_dir`. Empty leaves only the paths the record itself names. */
    workspaceDir?: string;
    /** The paths a mounted explorer holds open; their buffers stay. */
    heldPaths?: ReadonlySet<string>;
}

/** The file paths the other live explorer records of this project name. */
async function pathsNamedByOtherRecords(projectId: string, exceptKey: string): Promise<Set<string>> {
    const prefix = `${projectId}${TASK_KEY_SEP}`;
    const keys = (await dbGetAllKeys(STORE_EDITOR_TABS))
        .filter(key => key !== exceptKey && (key === projectId || key.startsWith(prefix)));
    const named = new Set<string>();
    for (const key of keys) {
        for (const file of (await loadEditorTabs(key))?.openFiles ?? []) named.add(file.path);
    }
    return named;
}

/**
 * Forget everything one task's explorer left: its tabs with their scroll, its unsaved marker, and the buffer
 * and undo chain of the files it was holding. Those last two are keyed by file path — a sandboxed task's by the
 * container's mount, a spelling every task of that project shares — so what was the task's comes from its worktree
 * root and from the paths its own record names, and a path a live editor or another live record names is left.
 */
export async function forgetTaskExplorer(
    projectId: string,
    taskId: string,
    { workspaceDir = '', heldPaths }: ForgetTaskExplorer = {},
): Promise<void> {
    const key = explorerRecordKey(projectId, taskId);
    const named = new Set((await loadEditorTabs(key))?.openFiles.map(f => f.path) ?? []);
    const kept = await pathsNamedByOtherRecords(projectId, key);
    const root = taskWorktreeRoot(workspaceDir, projectId, taskId);
    const taken = (path: string) =>
        ((root !== '' && path.startsWith(root + '/')) || named.has(path))
        && !kept.has(path) && !heldPaths?.has(path);
    for (const store of [STORE_EDITOR_DRAFTS, STORE_EDITOR_HISTORY]) {
        const toDelete = (await dbGetAllKeys(store)).filter(taken);
        if (toDelete.length > 0) await dbDeleteKeys(store, toDelete);
    }
    await dbDelete(STORE_EDITOR_TABS, key);
    await dbDelete(STORE_UNSAVED_FILES, key);
}

/**
 * Forget persisted records after the server confirms deletion. Board absence is not evidence:
 * queued writes and pending files stay until then.
 */
export async function forgetDeletedTask(
    projectId: string,
    taskId: string,
    options: ForgetTaskExplorer = {},
): Promise<void> {
    await Promise.all([
        dbDelete(STORE_DRAFTS, taskId),
        dbDelete(STORE_ATTACHMENTS, taskId),
        forgetCollapsedTask(taskId),
        cleanTaskContentCacheForTask(projectId, taskId),
        forgetTaskExplorer(projectId, taskId, options),
        clearPendingCreateFilesForTask(taskId),
        cleanQueueForTask(projectId, taskId),
    ]);
}

// ─── Sign-out ────────────────────────────────────────────────────────────────

/**
 * Erase every store and the `kanban-*` localStorage hints, so a signed-out browser
 * keeps nothing: each store holds this session's work product — messages, diffs,
 * unsaved files, drafts, queued writes.
 *
 * The hints go by prefix, not by name, because this module must not import their
 * owners: `i18n/cache.ts` imports this one, and the loop would close.
 */
export async function clearAll(): Promise<void> {
    for (const store of ALL_STORES) {
        const keys = await dbGetAllKeys(store);
        if (keys.length > 0) await dbDeleteKeys(store, keys);
    }
    try {
        for (const key of Object.keys(localStorage)) {
            if (key.startsWith('kanban-')) localStorage.removeItem(key);
        }
    } catch { /* storage unavailable */ }
}
