import { SvelteSet } from 'svelte/reactivity';

/**
 * IdSet is a set of ids a reactive reader can depend on. `SvelteSet` tracks membership itself, so a
 * reader wakes on the ids it read and an in-place add is enough; a subclass adds whatever its domain
 * means by membership — nothing here knows what an id is.
 */
export class IdSet {
    protected ids = new SvelteSet<string>();

    /** The set as it stands. Mutate through the methods. */
    get all(): Set<string> {
        return this.ids;
    }

    has(id: string): boolean {
        return this.ids.has(id);
    }

    add(id: string): void {
        this.ids.add(id);
    }

    delete(id: string): void {
        this.ids.delete(id);
    }
}
