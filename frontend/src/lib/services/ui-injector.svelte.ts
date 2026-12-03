import type { Extension } from '$lib/types';
import { slugifyAuthor } from '$lib/utils/extension-identity';
import { computeGrants, CAP_THEME_UPDATE } from '$lib/extensions/capabilities';
import { readThemeVars } from '$lib/extensions/handlers/theme';
import { fileSuffixOf, registrationClaims } from '$lib/utils/binary-preview';
import { ExtensionHostChannel, mintChannelToken } from '$lib/extensions/channel';
import { dropExtensionAssetCache, extensionSetFingerprint } from './sw-cache';
import {
    INJECTION_POINTS,
    type InjectionPoint,
    type InjectionContext,
} from '$lib/extensions/types';

export { INJECTION_POINTS };
export type { InjectionPoint, InjectionContext };

/** @knipignore The pre-paint test finds the inline script in `index.html` by this key. */
export const THEME_CSS_KEY = 'kanban-theme-css';
const THEME_LINK_ID = 'kanban-theme-stylesheet';
// EXTENSIONS_PREFIX is the static prefix every extension asset is served under.
const EXTENSIONS_PREFIX = '/extensions/';

// extBaseURL returns the served base URL of an installed extension directory.
//
// The server's `served_url` wins when present: it is derived from the installed record, the same
// path the server reads, deletes and repairs the extension through. The author/name derivation is a
// fallback guess, right only when the install landed under <slug(manifest.author)>/<name> — the same
// slug `extension-identity` keys the installed and registry lists by, so the guessed directory cannot
// disagree with the identity of the extension it holds. `ext.name` is percent-encoded so a name cannot
// reshape the same-origin path; the Go static handler decodes it again.
export function extBaseURL(ext: Extension): string {
    return (
        servedBaseURL(ext.served_url) ??
        `${EXTENSIONS_PREFIX}${slugifyAuthor(ext.manifest.author)}/${encodeURIComponent(ext.name)}`
    );
}

/**
 * servedBaseURL returns the served directory the server reported, or null to fall back to the guess.
 *
 * Validated, not trusted: the value comes off the wire. A segment that could move the URL elsewhere —
 * a dot, a separator, a query or fragment marker, a control character — is refused, so a reported
 * base can neither leave the served tree nor smuggle an origin into a URL the app later hands to
 * `fetch`.
 *
 * Depth is not judged. `servedURLFromDir` (`backend/extensions/handler.go`) owns the layout, and a Try
 * Extension's loaded copy sits four segments deep.
 */
function servedBaseURL(served: unknown): string | null {
    if (typeof served !== 'string' || !served.startsWith(EXTENSIONS_PREFIX)) return null;
    const parts = served.slice(EXTENSIONS_PREFIX.length).split('/');
    const encoded: string[] = [];
    for (const part of parts) {
        let segment: string;
        try {
            segment = decodeURIComponent(part);
        } catch {
            return null; // a broken escape sequence is not a path
        }
        if (segment === '' || segment === '.' || segment === '..') return null;
        if (/[\\/?#\u0000-\u001f\u007f]/.test(segment)) return null;
        encoded.push(encodeURIComponent(segment));
    }
    return EXTENSIONS_PREFIX + encoded.join('/');
}

/**
 * extEntryURL returns the extension's entry document — the URL its iframe is mounted at.
 *
 * The served directory, never `<dir>/index.html`: Go's `FileServer` answers the file form with a 301
 * to `./`, so asking for the file puts a round trip in front of the document on every mount, and the
 * per-mount `?extch=` token means that redirect is never a cache hit. The directory is not a wider
 * ask — `noListingFS` opens it only when it holds an `index.html` (`backend/server/routes.go`).
 * Reaches the frame as `registrations[].moduleUrl`.
 */
function extEntryURL(ext: Extension): string {
    return `${extBaseURL(ext)}/`;
}

/** normalizePath resolves `.` and `..` in an absolute path, or returns '' when it climbs above the root. */
function normalizePath(path: string): string {
    const segments: string[] = [];
    for (const segment of path.split('/')) {
        if (segment === '' || segment === '.') continue;
        if (segment === '..') {
            if (segments.length === 0) return ''; // above the root: not a path we can load
            segments.pop();
            continue;
        }
        segments.push(segment);
    }
    return '/' + segments.join('/');
}

/**
 * isInsideExtensionTree is true when `path` names a file inside the installed-extension tree.
 *
 * Checked twice over, on the string and on its percent-decoded form: the Go static handler decodes
 * once before it routes, so `%2e%2e` and `%2F` are the same segments to it as to the browser's URL
 * parser. A query, a fragment, a backslash or a control character is a refusal as well — an
 * extension's asset is a file it shipped, not a request.
 */
function isInsideExtensionTree(path: string): boolean {
    if (!path.startsWith(EXTENSIONS_PREFIX) || /[\\?#\u0000-\u001f\u007f]/.test(path)) return false;
    let decoded: string;
    try {
        decoded = decodeURIComponent(path);
    } catch {
        return false; // a broken escape sequence is not a path
    }
    for (const candidate of [path, decoded]) {
        if (!candidate.startsWith(EXTENSIONS_PREFIX)) return false;
        const segments = candidate.slice(EXTENSIONS_PREFIX.length).split('/');
        if (segments.length < 2) return false; // the tree root and an extension directory are not files
        if (segments.some((s) => s === '' || s === '.' || s === '..')) return false;
    }
    return true;
}

// resolveAssetURL resolves a manifest asset path against the served directory the server derives from
// the installed record. A base guessed in the browser from the manifest's author field answers nothing
// for the catalog or sheet of an extension not laid down at <author-slug>/<name> — a flat local install
// is served at /extensions/<name>.
export function resolveAssetURL(ext: Extension, asset: string): string {
    if (!asset) return asset;
    if (/^[a-z][a-z0-9+.-]*:/i.test(asset) || asset.startsWith('//')) return ''; // external — reject
    const base = normalizePath(extBaseURL(ext));
    if (!base) return ''; // a base that is not a directory has no assets to resolve against
    const resolved = normalizePath(`${base}/${asset.replace(/^\.?\//, '')}`);
    if (!resolved.startsWith(`${base}/`) || !isInsideExtensionTree(resolved)) return '';
    return resolved;
}

/**
 * isPrepaintableThemeURL says whether a stored theme URL may be pre-painted as a stylesheet: a
 * same-origin path inside the extension tree, the shape resolveAssetURL produces. The inline script in
 * index.html repeats this test by hand (it runs before any module can be imported) — change both.
 *
 * @knipignore The pre-paint test runs this predicate over the same URL table as the shipped script.
 */
export function isPrepaintableThemeURL(url: string): boolean {
    return isInsideExtensionTree(url);
}

export interface InjectionRegistration {
    extensionId: string;
    extensionName: string;
    point: InjectionPoint;
    moduleUrl: string;
    order: number;
    config: any;
    granted: string[];
    /** fileSuffixes are the suffixes this extension declared it renders; empty means it never asked to
     * be a file viewer. */
    fileSuffixes: string[];
}

/** @knipignore The injector tests build one instance per case so no test inherits another's registrations or theme link. */
export class UIInjector {
    registrations = $state<InjectionRegistration[]>([]);
    // Channels are scoped per anchor element. One point, `fileEditor` for instance, mounts in many
    // instances at once (one open file each), and each instance's anchor gets its own channel.
    // Key: anchor element -> ( `${extensionId}::${point}` -> channel ).
    private channels = new Map<HTMLElement, Map<string, ExtensionHostChannel>>();
    private version = $state(0);
    private activeCSSUrl = $state<string | null>(null);
    /** extensionsFingerprint is the installed set these registrations were built from. */
    private extensionsFingerprint = '';
    private hasBaseline = false;

    registerFromExtensions(extensions: Extension[]) {
        this.destroyAll();

        // An updated or deleted extension leaves its previous bytes in the service worker's cache, and
        // that cache is the offline fallback for the frame the host arms. It is dropped when the
        // installed set moved since this browser last looked — not on the first list of a session,
        // where there is nothing to compare against and a delete would cost the offline fallback for
        // nothing.
        const fingerprint = extensionSetFingerprint(extensions);
        if (this.hasBaseline && fingerprint !== this.extensionsFingerprint) {
            void dropExtensionAssetCache();
        }
        this.extensionsFingerprint = fingerprint;
        this.hasBaseline = true;

        this.registrations = [];
        let cssUrl: string | null = null;

        for (const ext of extensions) {
            if (!ext.enabled) continue;

            if (ext.type === 'css' && ext.manifest.capabilities?.css?.css_url) {
                if (!cssUrl) {
                    cssUrl = resolveAssetURL(ext, ext.manifest.capabilities.css.css_url);
                    if (!cssUrl) {
                        // The failure is reported: a pack whose stylesheet cannot be resolved otherwise
                        // never paints, which reads as a broken theme.
                        console.error(
                            `[ui-injector] ${ext.name}: css_url ${JSON.stringify(ext.manifest.capabilities.css.css_url)} is not a file in the extension's own directory; no theme stylesheet loaded.`,
                        );
                    }
                }
                continue;
            }

            // The entry is the extension's own directory (see extEntryURL()); the iframe URL carries the
            // channel token as a query.
            if (ext.type !== 'ui' || !ext.manifest.capabilities?.ui) continue;
            const ui = ext.manifest.capabilities.ui;
            if (!ui.injection_points) continue;
            const moduleUrl = extEntryURL(ext);

            // Least privilege: only the manifest's requested capabilities that exist in the catalog are
            // granted.
            const granted = computeGrants(ui.permissions);

            for (let i = 0; i < ui.injection_points.length; i++) {
                this.registrations.push({
                    extensionId: ext.id,
                    extensionName: ext.name,
                    point: ui.injection_points[i] as InjectionPoint,
                    moduleUrl,
                    order: ext.manifest.priority ?? 0,
                    config: ext.config,
                    granted,
                    fileSuffixes: ui.file_suffixes ?? [],
                });
            }
        }

        this.setThemeCSS(cssUrl);

        this.version = this.version + 1;
    }

    private setThemeCSS(url: string | null) {
        const existing = document.getElementById(THEME_LINK_ID);
        if (url === this.activeCSSUrl && (!existing || url)) return;

        if (existing) {
            existing.remove();
        }

        if (!url) {
            this.activeCSSUrl = null;
            try { localStorage.removeItem(THEME_CSS_KEY); } catch {}
            return;
        }

        const link = document.createElement('link');
        link.rel = 'stylesheet';
        link.href = url;
        link.id = THEME_LINK_ID;
        // The theme variables resolve only after the stylesheet loads. Extensions read them with
        // theme.get() on init, which can race the sheet load, so they are pushed once the sheet is
        // applied. No immediate broadcast: registerFromExtensions() and clearCache() destroy every
        // channel before calling setThemeCSS, so none exist yet.
        link.addEventListener('load', () => this.broadcastTheme());
        document.head.appendChild(link);

        // The key feeds the pre-paint step, and is cleared when the injector would not load the sheet
        // itself: index.html trusts whatever is in there.
        try {
            if (isPrepaintableThemeURL(url)) localStorage.setItem(THEME_CSS_KEY, url);
            else localStorage.removeItem(THEME_CSS_KEY);
        } catch {}

        this.activeCSSUrl = url;
    }

    /**
     * broadcastTheme pushes the current host theme variables to every mounted extension channel, so
     * extension-rendered UI — the WYSIWYG markdown preview, for instance — follows the active theme
     * without the sandboxed iframe inheriting the host stylesheet.
     */
    private broadcastTheme(): void {
        const variables = readThemeVars();
        for (const ac of this.channels.values()) {
            for (const ch of ac.values()) {
                ch.forward(CAP_THEME_UPDATE, { variables });
            }
        }
    }

    /**
     * getRegistrations returns the registrations to mount at `point`, in load order. Building a frame is
     * what arms its channel and grants, so when the mount names a file, an extension that declared
     * suffixes is mounted only for one it said it renders (`registrationClaims`).
     */
    getRegistrations(point: InjectionPoint, context?: InjectionContext): InjectionRegistration[] {
        const suffix = fileSuffixOf(context);
        return this.registrations
            .filter(r => r.point === point && registrationClaims(r, suffix))
            .sort((a, b) => a.order - b.order);
    }

    renderSlot(point: InjectionPoint, context: InjectionContext, anchor: HTMLElement | null = null): void {
        const regs = this.getRegistrations(point, context);
        if (regs.length === 0) return;

        if (!anchor) {
            for (const reg of regs) {
                console.warn(`[ui-injector] ${reg.extensionName} at ${point}: no anchor element; skipping sandboxed extension`);
            }
            return;
        }

        let anchorChannels = this.channels.get(anchor);
        if (!anchorChannels) {
            anchorChannels = new Map();
            this.channels.set(anchor, anchorChannels);
        }

        for (const reg of regs) {
            const key = `${reg.extensionId}::${point}`;
            if (anchorChannels.has(key)) continue;

            try {
                const iframe = document.createElement('iframe');
                // Per-mount channel token, delivered through the document URL so only the document
                // being mounted can know it. The bridge echoes it back before the host sends `init` or
                // honours any capability call (see HostHello in types.ts).
                const channelToken = mintChannelToken();
                iframe.setAttribute('sandbox', 'allow-scripts');
                iframe.setAttribute('src', `${reg.moduleUrl}?extch=${channelToken}`);
                // Invisible by default — the extension surface makes itself visible through the ui.* API.
                iframe.style.cssText = 'width:100%;height:0;border:none;display:block;';
                anchor.appendChild(iframe);

                const channel = new ExtensionHostChannel({
                    extensionId: reg.extensionId,
                    extensionName: reg.extensionName,
                    point,
                    granted: reg.granted,
                    config: reg.config,
                    context,
                    anchor,
                    iframe,
                    channelToken,
                });
                anchorChannels.set(key, channel);
                // Every load asks for the handshake, and disarms and warns on a reload. The listener is
                // added after the sandbox attributes so nothing is missed.
                iframe.addEventListener('load', () => channel.notifyFrameLoad());
            } catch (e: any) {
                console.error(`[ui-injector] Failed to activate ${reg.extensionName} at ${point}:`, e);
            }
        }
    }

    refreshSlot(point: InjectionPoint, context: InjectionContext, anchor: HTMLElement | null = null): void {
        this.teardownSlot(point, anchor);
        this.renderSlot(point, context, anchor);
    }

    /**
     * forwardEvent sends an app event to the channel mounted at `anchor` for `point`, and to no other
     * instance: a content change from one editor reaches that editor's own extension, never a sibling
     * file's preview.
     */
    forwardEvent(point: InjectionPoint, cap: string, data: any, anchor: HTMLElement | null): void {
        const ac = anchor ? this.channels.get(anchor) : undefined;
        if (!ac) return;
        for (const ch of ac.values()) {
            if (ch.point === point) ch.forward(cap, data);
        }
    }

    /**
     * teardownSlot tears down the channels mounted at `point`. With `anchor` it destroys only that
     * instance's channels, which is what a single editor closing or changing file needs; without it,
     * every instance at the point goes.
     */
    teardownSlot(point: InjectionPoint, anchor?: HTMLElement | null): void {
        const teardownOne = (ac: Map<string, ExtensionHostChannel>) => {
            for (const [key, ch] of ac) {
                if (ch.point === point) {
                    ch.destroy();
                    ac.delete(key);
                }
            }
        };
        if (anchor) {
            const ac = this.channels.get(anchor);
            if (ac) {
                teardownOne(ac);
                // The anchor entry goes once it holds no channels, so the map stops holding an
                // unmounted anchor element and the browser can collect it.
                if (ac.size === 0) this.channels.delete(anchor);
            }
        } else {
            // A snapshot is iterated because empty inner maps are deleted during the pass.
            for (const [el, ac] of [...this.channels]) {
                teardownOne(ac);
                if (ac.size === 0) this.channels.delete(el);
            }
        }
    }

    getPointVersion(_point: InjectionPoint): number {
        return this.version;
    }

    clearCache() {
        this.destroyAll();
        this.setThemeCSS(null);
        this.hasBaseline = false;
        this.extensionsFingerprint = '';
    }

    private destroyAll() {
        for (const ac of this.channels.values()) {
            for (const ch of ac.values()) ch.destroy();
        }
        this.channels.clear();
    }
}

export const uiInjector = new UIInjector();
