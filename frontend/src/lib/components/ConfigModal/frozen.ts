import { t } from '$lib/i18n';

/**
 * The attributes a frozen control carries when the operator's provider file is in force: dead, titled with
 * the one reason, and pointing at the page's notice for it. Empty when nothing is frozen, so spreading it
 * leaves an ordinary control.
 */
export function frozenAttrs(locked: boolean, noticeId: string): Record<string, string | boolean> {
    if (!locked) return {};
    return { disabled: true, title: t('settings.provider.lockedHint'), 'aria-describedby': noticeId };
}
