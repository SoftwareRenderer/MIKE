import { t } from '$lib/i18n';
import { randomUUIDv4 } from '$lib/utils/random';

const API_BASE = '/api';

/** generateId makes the id the server stores as a row's identity. It comes from
 *  `crypto.getRandomValues`, not `crypto.randomUUID`, which a plain-HTTP origin does not have. */
export function generateId(): string {
    return randomUUIDv4();
}

/** csrfToken holds the CSRF token, set on login or a session check. It lives in memory only. */
let csrfToken: string = '';

/** setCsrfToken records the token a finished ceremony or a session check answered. */
export function setCsrfToken(token: string): void {
    csrfToken = token;
}

/** clearCsrfToken drops the token. Sign-out calls it. */
export function clearCsrfToken(): void {
    csrfToken = '';
}

/** ensureCsrfToken answers the in-memory token, or fetches one once from the session endpoint. */
export async function ensureCsrfToken(): Promise<string> {
    if (csrfToken) return csrfToken;
    // The session route is public, so asking it for a token needs no token.
    try {
        const controller = new AbortController();
        const timeoutId = setTimeout(() => controller.abort(), 5000);
        try {
            const res = await fetch('/api/auth/session', { credentials: 'include', signal: controller.signal });
            const data = await res.json();
            if (data.authenticated && data.csrf_token) {
                csrfToken = data.csrf_token;
                return csrfToken;
            }
        } finally {
            clearTimeout(timeoutId);
        }
    } catch { /* ignore */ }
    return '';
}

/** The socket names whose unreadable frame was reported already, so the console says it once. */
const reportedBadFrame = new Set<string>();

/**
 * parseStreamFrame turns one WebSocket frame into the message object every handler expects.
 *
 * A frame the parser cannot read is dropped and reported once per socket, never thrown. A
 * `JSON.parse` throw inside `onmessage` is lost by the browser event loop: the frame vanishes,
 * the socket stays open, and the app believes itself current — a failure with nothing wrong to
 * observe. The server is not the adversary here: a frame it cannot serialize is a bug or a
 * truncated write, so the rule is to keep the live connection and to say so once.
 */
export function parseStreamFrame(data: unknown, source: string): any | null {
    const msg = asJsonObject(data);
    if (msg !== null) return msg;
    // Once per socket name, and the payload is never echoed: a frame carries repository content,
    // and the log outlives the moment it came from. The set is module-level, so a reconnect does
    // not re-arm it — one bad frame from `stream` says the thing once for the whole session.
    if (!reportedBadFrame.has(source)) {
        reportedBadFrame.add(source);
        console.warn(`[${source}] dropped a WebSocket frame that is not a JSON object; further bad frames are dropped silently`);
    }
    return null;
}

/**
 * asJsonObject returns the frame's JSON when it is an object. A truncated write, a plain-text
 * frame and a bare `null`, number or string are one failure to the caller, which needs only to
 * know that the frame carried no message.
 */
function asJsonObject(data: unknown): any | null {
    let parsed: unknown;
    try {
        parsed = JSON.parse(String(data));
    } catch {
        return null;
    }
    return parsed !== null && typeof parsed === 'object' ? parsed : null;
}

/** _setHttpReachable is held as a function value: `queue.ts` owns the flag and imports this module, so importing it
 *  back here would close a cycle. */
let _setHttpReachable: ((reachable: boolean) => void) | null = null;

/** registerSetHttpReachable takes the setter that reports an `apiFetch` outcome to the queue. */
export function registerSetHttpReachable(fn: (reachable: boolean) => void): void {
    _setHttpReachable = fn;
}

/**
 * RequestAborted is a request this app cancelled itself: the view unmounted, the reader navigated
 * away, or Stop or Cancel was pressed. It is a different fact from "the server did not answer",
 * and conflating the two makes a cancelled commit mark the whole app offline, which then queues
 * every later write into IndexedDB.
 *
 * `name` stays `AbortError` on purpose, and **the name is the test**: `instanceof DOMException` is
 * not, because this is an `Error` that carries the name. Call `isAborted(err)`, never either alone.
 *
 * @knipignore fetch-failure asserts the class `apiFetch` throws on a cancel; diff-cache throws one.
 */
export class RequestAborted extends Error {
    readonly name = 'AbortError';

    constructor(url: string, options?: ErrorOptions) {
        super(`${t('api.requestCancelled')}: ${url}`, options);
    }
}

/** isAborted reports whether the failure is this app cancelling its own request. A cancellation
 *  gets no toast and no offline mark: the reader asked for it. A check that misses a cancellation
 *  makes a loud toast, and one that over-matches makes a real outage silent. */
export function isAborted(err: unknown): boolean {
    return err instanceof RequestAborted || (err as any)?.name === 'AbortError';
}

/**
 * ConnectionFailure is a request that got no answer at all: the connection failed, so the server is
 * not running, not reachable, or restarted mid-request. Its message is the sentence the toast shows,
 * so it names what to check rather than quoting a `TypeError` nobody can act on.
 *
 * `name` stays `TypeError`, for the same reason `RequestAborted` keeps `AbortError`: the checks that
 * already exist (`isTransientError`, `isDisconnectedError`, the offline queue) read the DOM name, and
 * a class they do not recognise turns "queue it, the server never saw it" into "the request failed".
 * The original error is on `cause`.
 *
 * @knipignore fetch-failure and editor-save-failure assert the thrown class.
 */
export class ConnectionFailure extends Error {
    readonly name = 'TypeError';

    constructor(options?: ErrorOptions) {
        super(t('api.noAnswer'), options);
    }
}

/**
 * needsCsrf says whether a request needs the CSRF token. `CSRFMiddleware` skips GET, HEAD and
 * OPTIONS, so a safe request that asked for one would spend a round trip to `/api/auth/session` for
 * a header the server ignores — and that route is what supplies the token, so a safe method asks
 * the question and its answer in two trips.
 */
function needsCsrf(method: string | undefined): boolean {
    const m = (method ?? 'GET').toUpperCase();
    return m !== 'GET' && m !== 'HEAD' && m !== 'OPTIONS';
}

/**
 * apiFetch is fetch with credentials, and with the CSRF token for a method the middleware guards.
 *
 * It sets no deadline. A server that accepts a request and never answers leaves it waiting, and that is what
 * the person asked for by starting the operation. A bound would end the work, not the queue: a big task's
 * diff, a merge on commit-and-done, or a clone replayed from the offline queue would fail at the bound while
 * the server carried on with it. The server reports its own stalls (`subproc.Watch`, the lock slow-wait
 * reports). A caller that has something to cancel passes `init.signal` — the component's lifetime, or a Stop
 * button. `ensureCsrfToken` keeps its 5 s bound because it is best-effort and reports no failure. The bounded
 * reads are in `apiFetchWithin`.
 *
 * Three outcomes are reported, and they are not the same:
 *
 *   - aborted → `RequestAborted`, and neither offline reason is touched;
 *   - no connection → `ConnectionFailure` and the HTTP reason goes up, which is what the queue wants;
 *   - answered, whatever the status → the HTTP reason goes down, because a `404` is still a server.
 */
export async function apiFetch(url: string, init?: RequestInit & { signal?: AbortSignal }): Promise<Response> {
    const headers = new Headers(init?.headers);
    // The ceremony routes are public and have no token to send yet: the ceremony produces the
    // session the token belongs to. Asking would spend a round trip to /auth/session on every attempt.
    if (needsCsrf(init?.method) && !url.includes('/api/auth/passkey/')) {
        const token = await ensureCsrfToken();
        if (token) headers.set('X-CSRF-Token', token);
    }
    try {
        const res = await fetch(url, { ...init, credentials: 'include', headers, signal: init?.signal });
        _setHttpReachable?.(true);
        return res;
    } catch (e: any) {
        if (e?.name === 'AbortError') {
            // The reader cancelled this request. That is not an outage, and marking one queues every
            // later write into IndexedDB, where it outlives the tab.
            throw new RequestAborted(url, { cause: e });
        }
        _setHttpReachable?.(false);
        throw new ConnectionFailure({ cause: e });
    }
}

/**
 * apiFetchWithin is `apiFetch` for the reads a screen reconciles with. It ends the request when `timeoutMs`
 * passes with no answer.
 *
 * Those reads have an answer for "no answer": the mirror, or "nothing moved". Writes have none, so they keep
 * no deadline. A read that never settles is the one failure that answer cannot reach. The guard the read runs
 * behind is cleared after the `await`, so a hung read leaves it set for the life of the screen.
 * `docs/reconnection.md → Which reads are bounded, and which are not`.
 *
 * A timeout reports `ConnectionFailure` and raises the HTTP reason, as a request that never connected does.
 * This app ended the request, but the fact it states is that the server did not answer, and that is what the
 * offline queue reads. An abort through the caller's own signal stays a cancellation.
 */
export async function apiFetchWithin(
    timeoutMs: number,
    url: string,
    init?: RequestInit & { signal?: AbortSignal },
): Promise<Response> {
    const controller = new AbortController();
    const callerSignal = init?.signal;
    let timedOut = false;
    const timer = setTimeout(() => {
        timedOut = true;
        controller.abort();
    }, timeoutMs);
    const passThroughAbort = () => controller.abort();
    callerSignal?.addEventListener('abort', passThroughAbort);
    try {
        return await apiFetch(url, { ...init, signal: controller.signal });
    } catch (e) {
        if (timedOut && isAborted(e)) {
            _setHttpReachable?.(false);
            throw new ConnectionFailure({ cause: e });
        }
        throw e;
    } finally {
        clearTimeout(timer);
        callerSignal?.removeEventListener('abort', passThroughAbort);
    }
}

/** csrfHeaders builds the headers for a caller that opens its own response instead of going
 *  through `apiFetch` — the progress streams, whose early end is the caller's decision and never
 *  an outage. Nothing else about the request changes. Every such caller posts, so the token is
 *  asked for unless a safe method says otherwise. */
export async function csrfHeaders(init?: HeadersInit, method = 'POST'): Promise<Headers> {
    const headers = new Headers(init);
    if (needsCsrf(method)) {
        const token = await ensureCsrfToken();
        if (token) headers.set('X-CSRF-Token', token);
    }
    return headers;
}

/** apiError reads the response body's `error` field, or the caller's default when it carries none. */
export async function apiError(res: Response, defaultMsg: string): Promise<Error> {
    try {
        const body = await res.json();
        return new Error(body.error || defaultMsg);
    } catch {
        return new Error(defaultMsg);
    }
}

/**
 * EventFrame is one frame of a server progress stream: its `event:` name and its `data:` text.
 *
 * @knipignore The stream tests type the frames they collect.
 */
export interface EventFrame {
    /** The frame's `event:` field, or `'message'` when it carries none. */
    event: string;
    /** The frame's `data:` lines joined with `\n`; never a frame with no `data:` field at all. */
    data: string;
}

/**
 * readEventStream is the one reader of a server progress stream: a `Response` whose body the
 * server writes as blank-line-terminated frames. Every core consumer iterates it rather than
 * splitting the bytes itself — `grep -rn getReader frontend/src` is the count.
 *
 * The frame grammar is a contract with the Go writers: `data: %s\n\n`
 * (`backend/api/project.go`, `backend/extensions/handler.go`) and `event: %s\ndata: %s\n\n`
 * (`backend/exec/merge.go`). The split is on the blank line and never on a single newline — a
 * line split across two chunks is not a boundary. The tail of an unfinished frame is kept for the
 * next chunk, and a tail the stream never completes is dropped: half a frame is not a frame.
 * Whether an early end is a failure is the caller's question, because only it knows which frame it
 * needed (`done`, a build result, a cloned project).
 *
 * No deadline is applied here, and a long wait is not a stalled server. The caller's
 * `AbortSignal` ends a stream, and a rejected read propagates unchanged, so an abort stays a
 * cancellation and never becomes a connection failure.
 */
export async function* readEventStream(res: Response): AsyncGenerator<EventFrame> {
    const reader = res.body?.getReader();
    if (!reader) throw new Error(t('api.streamingNotSupported'));

    const decoder = new TextDecoder();
    let tail = '';
    try {
        while (true) {
            const { done, value } = await reader.read();
            if (done) break;
            tail += decoder.decode(value, { stream: true });

            let boundary = tail.indexOf('\n\n');
            while (boundary !== -1) {
                const frame = parseEventFrame(tail.slice(0, boundary));
                tail = tail.slice(boundary + 2);
                if (frame) yield frame;
                boundary = tail.indexOf('\n\n');
            }
        }
    } finally {
        reader.releaseLock();
    }
}

/**
 * parseEventFrame reads one frame's fields. A line that is neither `event:` nor `data:` is
 * ignored, which is also how a keep-alive comment reaches nothing. `data:` loses exactly one
 * leading space — the separator the writers add — and the payload keeps every other byte.
 */
function parseEventFrame(raw: string): EventFrame | null {
    let event = 'message';
    const data: string[] = [];
    for (const line of raw.split('\n')) {
        if (line.startsWith('event:')) {
            event = line.slice(6).trim();
        } else if (line.startsWith('data:')) {
            const value = line.slice(5);
            data.push(value.startsWith(' ') ? value.slice(1) : value);
        }
    }
    return data.length ? { event, data: data.join('\n') } : null;
}

/**
 * MASKED_SECRET is the placeholder the server answers in place of a stored secret —
 * `types.MaskedSecret` in Go, written there as `maskedAPIKey` for a provider key and reused for an
 * MCP header. Sending it back means "keep what is stored", so it is the only header value that is
 * not a secret. The value is written as escapes and compared, never displayed.
 */
export const MASKED_SECRET = '\u2022\u2022\u2022\u2022\u2022\u2022\u2022\u2022\u2022\u2022';

export { API_BASE };
