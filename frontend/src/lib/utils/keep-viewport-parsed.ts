import { ViewPlugin, ViewUpdate, EditorView } from '@codemirror/view';
import { forceParsing, syntaxTreeAvailable, language } from '@codemirror/language';

/**
 * keepViewportParsed prevents "washed out" scrolling. CodeMirror parses only ~100KB ahead of the
 * viewport and defers the rest to idle-time slices throttled while input is pending, so a jump into an
 * unparsed region renders without syntax highlighting until the background parse catches up. This parses
 * the whole document (files up to `fullParseLimit`, the server's 1MB read cap) in bounded rAF slices from
 * creation and on viewport or document changes; a larger file gets a bounded viewport-only force-parse.
 * The work waits for a rAF because dispatching while a view update is in progress throws.
 */
export function keepViewportParsed(timeout = 16, fullParseLimit = 1_000_000) {
    return ViewPlugin.fromClass(
        class {
            raf: number | null = null;
            driving = false;
            driveIterations = 0;

            constructor(view: EditorView) {
                // The plugin parses the whole file up front, so a jump never lands unparsed.
                this.maybeDriveFullParse(view);
            }

            update(update: ViewUpdate) {
                // Plain-text files have no syntax tree.
                if (!update.state.facet(language)) return;
                if (update.docChanged || update.viewportChanged) {
                    if (update.state.doc.length <= fullParseLimit) {
                        this.maybeDriveFullParse(update.view);
                    } else {
                        this.schedule(update.view, update.view.viewport.to);
                    }
                }
            }

            /** maybeDriveFullParse drives a bounded background parse of the whole document. */
            maybeDriveFullParse(view: EditorView) {
                if (
                    this.driving ||
                    view.state.doc.length > fullParseLimit ||
                    !view.state.facet(language)
                ) {
                    return;
                }
                if (syntaxTreeAvailable(view.state, view.state.doc.length)) return;
                this.driving = true;
                this.driveIterations = 0;
                const drive = () => {
                    this.raf = null;
                    if (!view.dom.isConnected) {
                        this.driving = false;
                        return;
                    }
                    // A parser that makes no progress must not chain forever, so this loop stops at
                    // an iteration cap.
                    if (this.driveIterations++ > 100) {
                        this.driving = false;
                        return;
                    }
                    const done = forceParsing(view, view.state.doc.length, timeout);
                    // done means the parser finished the whole document.
                    if (!done) {
                        this.raf = requestAnimationFrame(drive);
                    } else {
                        this.driving = false;
                    }
                };
                this.raf = requestAnimationFrame(drive);
            }

            /** schedule force-parses the visible region of a file too large to parse whole. */
            schedule(view: EditorView, upto: number) {
                if (this.raf != null || this.driving) return;
                this.raf = requestAnimationFrame(() => {
                    this.raf = null;
                    if (view.dom.isConnected) {
                        forceParsing(view, upto, timeout);
                    }
                });
            }

            destroy() {
                if (this.raf != null) cancelAnimationFrame(this.raf);
                this.raf = null;
            }
        },
    );
}
