/**
 * notifications.ts shows browser notifications. Every entry point returns where `Notification` is absent — a
 * plain-http origin, a webview, Safari's page-context ban — and a browser that cannot notify still stores the flag.
 */

/** BrowserNotification carries a `tag`, which replaces the earlier notification for the same task. */
export interface BrowserNotification {
    title: string;
    body: string;
    tag?: string;
    /** Opened when the notification is clicked. */
    url?: string;
}

export type PermissionAnswer = 'unsupported' | 'default' | 'granted' | 'denied';

/**
 * WORKER_CLICK_MESSAGE names the message the worker posts when a notification it showed is clicked while a
 * window is open. It is named here and in `public/sw-notifications.js`, which cannot import this module.
 */
const WORKER_CLICK_MESSAGE = 'mike:notification-click';

let watchingClicks = false;

function api(): typeof Notification | null {
    return typeof Notification === 'undefined' ? null : Notification;
}

function parse(url: string): URL | null {
    try {
        return new URL(url, location.href);
    } catch {
        return null;
    }
}

/**
 * notificationTarget returns what a notification wants opened, as an absolute url of this origin, or `null` when
 * it carries no target or one of another origin. Whether this tab must move to reach it is the caller's question.
 *
 * @knipignore The same-origin rule is asserted on two urls; the posting paths need a Notification API.
 */
export function notificationTarget(current: string, url: string | undefined): string | null {
    if (!url) return null;
    const target = parse(url);
    const here = parse(current);
    if (!target || !here || target.origin !== here.origin) return null;
    return target.href;
}

/** openNotifiedTarget moves the app to what the notification named; the worker's click path and the page share it. */
function openNotifiedTarget(url: string | undefined): void {
    const target = notificationTarget(location.href, url);
    if (!target) return;
    window.focus();
    if (target !== location.href) location.href = target;
}

/**
 * held keeps the constructor-path notifications by tag, so one can be closed later: `getNotifications` answers
 * only for what `showNotification` showed, never for these. An entry leaves on the `close` event, which the
 * browser fires for its own timeout and the user's swipe as well as for a close this app asked for.
 */
const held = new Map<string, Set<Notification>>();

function hold(tag: string, notification: Notification): void {
    let byTag = held.get(tag);
    if (!byTag) {
        byTag = new Set();
        held.set(tag, byTag);
    }
    byTag.add(notification);
    notification.onclose = () => {
        const still = held.get(tag);
        if (!still) return;
        still.delete(notification);
        if (still.size === 0) held.delete(tag);
    };
}

export function notificationPermission(): PermissionAnswer {
    const n = api();
    return n ? n.permission : 'unsupported';
}

export async function requestNotificationPermission(): Promise<PermissionAnswer> {
    const n = api();
    if (!n) return 'unsupported';
    if (n.permission !== 'default') return n.permission;
    try {
        return await n.requestPermission();
    } catch {
        // Refused below the API (insecure context, webview): report what the API still answers.
        return notificationPermission() === 'granted' ? 'granted' : 'denied';
    }
}

/**
 * showBrowserNotification returns whether the notice was handed over. True on the service-worker path is
 * optimistic: the notice goes to the registration, and whether the browser puts it up is not answered back.
 */
export function showBrowserNotification(spec: BrowserNotification): boolean {
    const n = api();
    if (!n || n.permission !== 'granted') return false;
    const options: NotificationOptions = { body: spec.body };
    if (spec.tag) options.tag = spec.tag;
    try {
        const shown = new n(spec.title, options);
        if (spec.tag) hold(spec.tag, shown);
        const url = spec.url;
        if (url) shown.onclick = () => {
            shown.close();
            openNotifiedTarget(url);
        };
        return true;
    } catch {
        // The worker shows it here, so the worker is also the one that gets clicked: the target travels
        // in the notification's own data.
        const target = notificationTarget(location.href, spec.url ?? undefined);
        if (target) options.data = { url: target };
        const registration = navigator.serviceWorker?.getRegistration?.();
        if (!registration) return false;
        registration.then((r) => { void r?.showNotification(spec.title, options); }).catch(() => {});
        return true;
    }
}

/**
 * watchNotificationClicks receives the clicks the worker cannot answer on its own: `WindowClient.navigate` is
 * not available everywhere, so the worker focuses this window and posts it the target. It is called at boot
 * rather than at the first show, because a notification can outlive the reload of the page that opens it.
 */
export function watchNotificationClicks(): void {
    if (watchingClicks) return;
    const channel = navigator.serviceWorker;
    if (!channel) return;
    watchingClicks = true;
    channel.addEventListener('message', (event: MessageEvent) => {
        const frame = event.data as { type?: unknown; url?: unknown } | null;
        if (!frame || frame.type !== WORKER_CLICK_MESSAGE || typeof frame.url !== 'string') return;
        openNotifiedTarget(frame.url);
    });
}

/**
 * dismissBrowserNotification closes a notification this app showed under `tag`: the objects this page still
 * holds, plus whatever a live registration reports for that tag, which is how one that outlived a reload is
 * closed. It does nothing wherever the API is absent.
 */
export function dismissBrowserNotification(tag: string): void {
    const ours = held.get(tag);
    if (ours) {
        for (const notification of ours) notification.close();
        held.delete(tag);
    }
    const registration = navigator.serviceWorker?.getRegistration?.();
    if (!registration) return;
    registration
        .then((r) => r?.getNotifications?.({ tag }))
        .then((found) => { for (const notification of found || []) notification.close(); })
        .catch(() => {});
}
