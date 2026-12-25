/**
 * MultiSelect holds the task ids the board's multi-select carries. Every change replaces the set, so a
 * reader sees the new one.
 */
export class MultiSelect {
    public selectedIds: Set<string> = $state.raw(new Set());

    get count(): number {
        return this.selectedIds.size;
    }

    get hasSelection(): boolean {
        return this.selectedIds.size > 0;
    }

    toggle(taskId: string): void {
        const next = new Set(this.selectedIds);
        if (next.has(taskId)) {
            next.delete(taskId);
        } else {
            next.add(taskId);
        }
        this.selectedIds = next;
    }

    add(taskId: string): void {
        const next = new Set(this.selectedIds);
        next.add(taskId);
        this.selectedIds = next;
    }

    remove(taskId: string): void {
        const next = new Set(this.selectedIds);
        next.delete(taskId);
        this.selectedIds = next;
    }

    isSelected(taskId: string): boolean {
        return this.selectedIds.has(taskId);
    }

    clear(): void {
        this.selectedIds = new Set();
    }

    selectAll(ids: Iterable<string>): void {
        this.selectedIds = new Set(ids);
    }

    toArray(): string[] {
        return [...this.selectedIds];
    }
}
