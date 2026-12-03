/**
 * keyboard.ts holds the shortcut grammar. A normalized binding is the modifiers in the fixed order
 * control, meta, shift, alt, joined with "+" then the key ("c", "shift+k", "control+k"). The key may be
 * the pseudo-key "click" for a mouse binding ("meta+click"). Binding semantics for every
 * effective* reader below: undefined = default, "" = disabled, non-empty = custom.
 */
import type { Config } from '$lib/types';
import { t, type MessageKey } from '$lib/i18n';

export const DEFAULT_SHORTCUTS: Record<string, string> = {
    create_task: 'c',
    // Ctrl+backtick — classic terminal shortcut (VS Code, iTerm); not reserved
    // by browsers on any platform (Cmd+backtick is macOS window-cycling, so
    // the default always uses control, not meta).
    'open_terminal': 'control+`',
    // Ctrl+Up — maximize/minimize the focused area (chat, diff, editor, terminal).
    'toggle_fullscreen': 'control+arrowup',
};

const MODIFIERS = ['control', 'meta', 'shift', 'alt'] as const;
type Modifier = (typeof MODIFIERS)[number];

/** Browser-reserved combos that must not be rebindable. */
const RESERVED_COMBOS = new Set(['control+w', 'control+q', 'control+n', 'control+t']);

/**
 * The legend a keycap hint shows for a modifier. Catalog keys, never legends —
 * a key name is copy like any other ('Entrée', 'Rücktaste'), and the binding
 * itself stays the normalized `control+k` form no matter the locale.
 */
const MODIFIER_LABEL_KEYS: Record<Modifier, MessageKey> = {
    control: 'app.key.control',
    meta: 'app.key.meta',
    shift: 'app.key.shift',
    alt: 'app.key.alt',
};

/** Modifier key names — pressing one alone is not a binding. */
const MODIFIER_KEYS = new Set([
    'control', 'meta', 'shift', 'alt', 'os', 'hyper', 'super', 'fn', 'fnlock',
    'capslock', 'numlock', 'scrolllock',
]);

/** Pseudo-key used by mouse bindings (e.g. `meta+click` = Cmd+Click). */
const CLICK_KEY = 'click';

/** Legend per named key; anything unlisted is displayed uppercased. */
const KEY_LABEL_KEYS: Record<string, MessageKey> = {
    ' ': 'app.key.space',
    [CLICK_KEY]: 'app.key.click',
    enter: 'app.key.enter',
    tab: 'app.key.tab',
    backspace: 'app.key.backspace',
    delete: 'app.key.delete',
    arrowup: 'app.key.up',
    arrowdown: 'app.key.down',
    arrowleft: 'app.key.left',
    arrowright: 'app.key.right',
};

/** normalizeKey turns a keydown into a normalized shortcut string, or null when it is not a valid binding. */
export function normalizeKey(e: KeyboardEvent): string | null {
    const { key } = e;
    if (key === 'Escape' || key === 'Dead' || key === 'Unidentified') return null;
    if (MODIFIER_KEYS.has(key.toLowerCase())) return null;
    const hasModifier = e.ctrlKey || e.metaKey || e.shiftKey || e.altKey;
    if (key.length !== 1 && !hasModifier) return null;
    // Space behaves like a named key — require a modifier.
    if (key === ' ' && !hasModifier) return null;
    const combo = buildCombo(e, key.toLowerCase());
    return RESERVED_COMBOS.has(combo) ? null : combo;
}

/** modifierParts returns the modifier names held on a keyboard or mouse event, in canonical order. */
function modifierParts(e: MouseEvent | KeyboardEvent): string[] {
    const parts: string[] = [];
    if (e.ctrlKey) parts.push('control');
    if (e.metaKey) parts.push('meta');
    if (e.shiftKey) parts.push('shift');
    if (e.altKey) parts.push('alt');
    return parts;
}

function buildCombo(e: KeyboardEvent, key: string): string {
    return [...modifierParts(e), key].join('+');
}

/** formatShortcut renders a normalized shortcut for display: `c` → `C`, `shift+k` → `Shift+K`. */
export function formatShortcut(key: string): string {
    const parts = key.split('+');
    const keyPart = parts.pop() ?? key;
    const labels = parts.map(m => {
        const labelKey: MessageKey | undefined = MODIFIER_LABEL_KEYS[m as Modifier];
        return labelKey ? t(labelKey) : m;
    });
    const keyLabel: MessageKey | undefined = KEY_LABEL_KEYS[keyPart];
    labels.push(keyLabel ? t(keyLabel) : keyPart.toUpperCase());
    return labels.join('+');
}

/**
 * Parse a normalized shortcut into its modifier set and key.
 *
 * @knipignore The canonical spelling is parsed back into its parts; `formatShortcut` answers the other way.
 */
export function parseShortcut(key: string): { modifiers: Set<string>; key: string } {
    const parts = key.split('+');
    const keyPart = parts.pop() ?? key;
    return { modifiers: new Set(parts), key: keyPart };
}

/** matchShortcut is true when a KeyboardEvent carries exactly the modifiers and the key of a normalized shortcut. */
export function matchShortcut(key: string, e: KeyboardEvent): boolean {
    if (!key) return false;
    const { modifiers, key: expectedKey } = parseShortcut(key);
    const actual = new Set<string>(modifierParts(e));
    if (expectedKey !== e.key.toLowerCase()) return false;
    if (modifiers.size !== actual.size) return false;
    for (const m of modifiers) {
        if (!actual.has(m)) return false;
    }
    return true;
}

export function effectiveCreateTaskKey(config: Config | null | undefined): string {
    return config?.keyboard_shortcuts?.create_task ?? DEFAULT_SHORTCUTS.create_task;
}

export function effectiveOpenTerminalKey(config: Config | null | undefined): string {
    return config?.keyboard_shortcuts?.open_terminal ?? DEFAULT_SHORTCUTS.open_terminal;
}

export function defaultStartTaskKey(): string {
    return isMac() ? 'meta+enter' : 'control+enter';
}

export function effectiveStartTaskKey(config: Config | null | undefined): string {
    return config?.keyboard_shortcuts?.start_task ?? defaultStartTaskKey();
}

/** normalizeClick turns a mouse event into a normalized click binding (`meta+click`), or null when it is not one. */
export function normalizeClick(e: MouseEvent): string | null {
    // Middle/right clicks belong to the browser.
    if (e.button !== 0) return null;
    const parts = modifierParts(e);
    // A bare click is the element's own action, never a binding.
    if (parts.length === 0) return null;
    return [...parts, CLICK_KEY].join('+');
}

/** matchesClickBinding is true when a mouse event carries the binding's modifier set on the primary button. */
export function matchesClickBinding(binding: string, e: MouseEvent): boolean {
    if (!binding) return false;
    if (e.button !== 0) return false;
    const { modifiers, key } = parseShortcut(binding);
    if (key !== CLICK_KEY) return false;
    const actual = new Set<string>(modifierParts(e));
    if (modifiers.size !== actual.size) return false;
    for (const m of modifiers) {
        if (!actual.has(m)) return false;
    }
    return true;
}

/**
 * isBrowserLinkClick is true when the browser should keep the click and its link opens in a new
 * tab or window: a modifier is held that the binding does not claim. Such a click is never
 * `preventDefault()`-ed.
 */
export function isBrowserLinkClick(e: MouseEvent, binding: string): boolean {
    const hasModifier = e.ctrlKey || e.metaKey || e.shiftKey || e.altKey;
    return hasModifier && !matchesClickBinding(binding, e);
}

/**
 * handleLinkClick is the click of a link-like button: an unmodified click runs `action` in this
 * document, and a modifier click is left uncancelled so the browser opens the href in a new tab or window.
 */
export function handleLinkClick(e: MouseEvent, action: () => void): void {
    if (e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return;
    e.preventDefault();
    action();
}

/** handleLinkKeydown is the keydown of a link-like button: `role="button"` costs an explicit Space activation. */
export function handleLinkKeydown(e: KeyboardEvent, action: () => void): void {
    if (e.key !== ' ') return;
    e.preventDefault();
    action();
}

export function defaultMultiSelectClick(): string {
    return isMac() ? 'meta+click' : 'control+click';
}

export function effectiveMultiSelectClick(config: Config | null | undefined): string {
    return config?.keyboard_shortcuts?.multi_select_click ?? defaultMultiSelectClick();
}

export function effectiveToggleFullscreenKey(config: Config | null | undefined): string {
    return config?.keyboard_shortcuts?.toggle_fullscreen ?? DEFAULT_SHORTCUTS.toggle_fullscreen;
}

/** fullscreenToggleTitle is the fullscreen-toggle tooltip: the binding, or plain text when the shortcut is off. */
export function fullscreenToggleTitle(config: Config | null | undefined): string {
    const key = effectiveToggleFullscreenKey(config);
    return key
        ? t('app.shortcut.toggleFullscreenWithKey', { key: formatShortcut(key) })
        : t('app.shortcut.toggleFullscreen');
}

/** openTerminalTitle is the tooltip of the open-terminal button: the binding, or plain text when disabled. */
export function openTerminalTitle(config: Config | null | undefined): string {
    const key = effectiveOpenTerminalKey(config);
    return key
        ? t('app.shortcut.openTerminalWithKey', { key: formatShortcut(key) })
        : t('app.shortcut.openTerminal');
}

/**
 * isMac is true on Apple platforms, where the modifier is Cmd rather than Ctrl.
 *
 * @knipignore The platform read is asserted against a mocked user agent.
 */
export function isMac(): boolean {
    if (typeof navigator === 'undefined') return false;
    return /Mac|iPhone|iPad|iPod/i.test(navigator.userAgent);
}

export function defaultCreateTaskSubmitKey(): string {
    return isMac() ? 'meta+enter' : 'control+enter';
}

export function effectiveCreateTaskSubmitKey(config: Config | null | undefined): string {
    return config?.keyboard_shortcuts?.create_task_submit ?? defaultCreateTaskSubmitKey();
}

/**
 * matchesCreateTaskSubmitKey matches a keydown against the create-task submit binding. While
 * unset, both Ctrl+Enter and Cmd+Enter trigger on any platform; an explicit binding matches
 * exactly; `""` never matches.
 */
export function matchesCreateTaskSubmitKey(config: Config | null | undefined, e: KeyboardEvent): boolean {
    const stored = config?.keyboard_shortcuts?.create_task_submit;
    if (stored === undefined) return matchShortcut('control+enter', e) || matchShortcut('meta+enter', e);
    if (!stored) return false;
    return matchShortcut(stored, e);
}

/** shortcutHintsHidden is true when the user hid the keycap hints (Settings → Preferences). */
export function shortcutHintsHidden(config: Config | null | undefined): boolean {
    return config?.keyboard_shortcuts?.hide_hints === true;
}

/** isEditableTarget is true when the element takes text input, where shortcuts and arrow navigation must not fire. */
export function isEditableTarget(el: EventTarget | null): boolean {
    if (!(el instanceof HTMLElement)) return false;
    if (el.isContentEditable) return true;
    const tag = el.tagName;
    return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT';
}
