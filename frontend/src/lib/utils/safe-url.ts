/**
 * safeUrl is the only URL guard Settings → Extensions puts behind a link target. A manifest's
 * `license_url` and `homepage` are text that arrived from the registry, and a link target follows
 * whatever scheme it names, so an unsafe scheme yields no link rather than a link to `javascript:`.
 *
 * `frontend/html-sinks.py` re-reads the `u.protocol` marker from this module: the guard counts as a
 * guard only while it still checks the scheme.
 */
export function safeUrl(url: string): string {
    if (!url) return '#';
    try {
        const u = new URL(url);
        if (!['http:', 'https:'].includes(u.protocol)) return '#';
        return url;
    } catch {
        return '#';
    }
}
