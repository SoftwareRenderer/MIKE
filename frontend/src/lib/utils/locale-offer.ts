import type { Extension, RegistryEntry } from '$lib/types';
import { resolveI18NPack } from '$lib/i18n/load-pack';
import { DEFAULT_LOCALE } from '$lib/i18n/en';
import { identityKey } from './extension-identity';

/**
 * locale-offer.ts decides the first-run language offer: whether to ask a browser whose language is not the
 * fallback locale to install the registry's pack for it. The resolver is pure; the service gathers the
 * facts and owns the install. Four conditions must all hold, and silence answers every other case:
 *  1. no i18n pack is enabled;
 *  2. the browser's primary subtag is not the fallback locale;
 *  3. the registry carries a pack whose `capabilities.i18n.locale` answers that subtag — one bare subtag,
 *     so one language can be offered;
 *  4. nothing has been asked before — a dismissed, installed *or failed* record ends it, so an unreachable
 *     registry cannot ask again on every boot.
 * Core holds one tag (`DEFAULT_LOCALE`) and the shape of a BCP 47 tag, and no language names.
 */

/** LOCALE_OFFER_SETTING_KEY is the key in the IndexedDB `app-settings` store, reached through `$lib/storage`. */
export const LOCALE_OFFER_SETTING_KEY = 'locale-offer';

/** LocaleOfferOutcome is why the record exists. All three suppress the offer; only `installed` is a success. */
export type LocaleOfferOutcome = 'dismissed' | 'installed' | 'failed';

/** LocaleOfferRecord is what was remembered about the last ask. */
export interface LocaleOfferRecord {
    /** Identity key (`author/name`) of the pack the user was asked about. */
    pack: string;
    outcome: LocaleOfferOutcome;
}

/**
 * LocaleOfferReason names why nothing is offered. A refusal is named, not shown: nothing renders or logs
 * it, and the resolver's tests assert against it.
 *
 * @knipignore A refusal is asserted by its reason, which the decision narrows to this set.
 */
export type LocaleOfferReason =
    | 'already-asked'
    | 'pack-enabled'
    | 'english-browser'
    | 'no-matching-pack'
    | 'installed-entry';

type LocaleOfferDecision =
    | { offer: true; entry: RegistryEntry; locale: string; displayName: string }
    | { offer: false; reason: LocaleOfferReason };

export interface LocaleOfferInput {
    /** `navigator.language`; null, `''` and unreadable text read as "no language". */
    browserLanguage: string | null | undefined;
    registry: RegistryEntry[] | null | undefined;
    /** The installed extensions, exactly as `GET /api/extensions` answered. */
    extensions: Extension[];
    record?: LocaleOfferRecord | null;
}

/**
 * primarySubtag is the primary subtag of a language tag, lowercased: `sr-Latn-RS` → `sr`, `de-AT` → `de`,
 * `pt_BR` → `pt`. It is strict about garbage on purpose — a wildcard (`*`), a private-use singleton
 * (`x-pig`), digits and an empty string all answer `''` — because `navigator.language` is
 * user-agent-controlled. A caller reads `''` as "there is no language to offer against".
 */
export function primarySubtag(tag: unknown): string {
    if (typeof tag !== 'string') return '';
    const first = tag.trim().toLowerCase().split(/[-_]/)[0] ?? '';
    return /^[a-z]{2,8}$/.test(first) ? first : '';
}

/**
 * offeredLocale is the locale a registry entry offers, or `''` when the entry is not an offerable
 * translation pack. Two readers: the first-run offer here, and the Browse list promotion
 * (`use-browse-order`). It is keyed on the capability *declaration*, not on `type === 'i18n'`;
 * `resolveI18NPack` and `Extension.GetI18N` use the same rule, so the ends cannot disagree about what a
 * pack is.
 */
export function offeredLocale(entry: RegistryEntry): string {
    const cfg = entry.capabilities?.i18n as { locale?: unknown } | undefined;
    if (!cfg || typeof cfg.locale !== 'string') return '';
    return cfg.locale.trim();
}

/**
 * isPinned is true when the install path can install the entry. `installExtension(name)` clones `repo` at
 * `commit` and refuses anything unpinned (`validateGitSource`), so an entry without a pin would be a
 * button that can only fail.
 */
function isPinned(entry: RegistryEntry): boolean {
    return !!entry.repo && !!entry.commit;
}

/**
 * resolveLocaleOffer decides whether to offer a language pack; the header holds the four rules. The checks
 * run in the order of the reasons: the record is the cheapest answer and the one the user gave.
 */
export function resolveLocaleOffer(input: LocaleOfferInput): LocaleOfferDecision {
    if (input.record) return { offer: false, reason: 'already-asked' };

    // Rule 1. The enabled-pack rule is the one the language loader resolves with, not "an i18n-typed
    // extension": an app that already has a pack must not be offered a second language.
    if (resolveI18NPack(input.extensions)) return { offer: false, reason: 'pack-enabled' };

    // Rule 2. A browser with no readable language gets nothing: the fallback locale is what it renders.
    const want = primarySubtag(input.browserLanguage);
    if (!want || want === DEFAULT_LOCALE) return { offer: false, reason: 'english-browser' };

    // Rule 3. A missing or unreachable registry is common offline; it is silence, never an error.
    const installed = new Set(input.extensions.map((e) => identityKey(e.author, e.name)));
    // One comparison, with the primary subtag on both sides: `validateLocale` lets a pack declare a bare
    // subtag only, because "pt-BR" and "pt-PT" are not one language to the reader, and a `pt_BR` or
    // `sr-Latn-RS` browser reduces to the same thing. The index is a published file, not a validated one,
    // so the entry is read through this same function rather than quieting the offer.
    const matches = (entry: RegistryEntry): boolean => {
        const locale = offeredLocale(entry);
        return !!locale && primarySubtag(locale) === want;
    };

    let best: RegistryEntry | null = null;
    /** The language has a pack, but the user already has it installed. */
    let matchedInstalled = false;

    for (const entry of input.registry ?? []) {
        if (!offeredLocale(entry) || !isPinned(entry) || !matches(entry)) continue;
        // Installing a pack that is already installed answers 409, and a pack the user *disabled* is a
        // decision, not an accident: they chose the fallback language, so nothing here re-offers it.
        if (installed.has(identityKey(entry.author, entry.name))) {
            matchedInstalled = true;
            continue;
        }
        // Two entries answering one language is a duplicate in the registry, not a choice to make: the
        // first by name wins, so the order the index arrived in cannot change the offer.
        if (!best || entry.name < best.name) best = entry;
    }

    if (!best) {
        return { offer: false, reason: matchedInstalled ? 'installed-entry' : 'no-matching-pack' };
    }
    return {
        offer: true,
        entry: best,
        locale: offeredLocale(best),
        // The pack's own name for itself, from the registry index. Core holds no language table to
        // translate from, and a name it invented would be a name nobody chose.
        displayName: entryDisplayName(best),
    };
}

/** entryDisplayName is the name to show for a registry entry — the pack's, never one Core invented. */
export function entryDisplayName(entry: RegistryEntry): string {
    return entry.display_name?.trim() || entry.name;
}
