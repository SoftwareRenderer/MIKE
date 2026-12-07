/** Which model names a conversation prints under its rows. */

/** NamedRow is the part of a chat row this rule reads. */
export interface NamedRow {
    stats?: { model_name?: string } | null;
}

/**
 * modelNamesToDraw returns the model names to print, or an empty set to print none.
 *
 * A name is printed only when it says more than the selector does. While every row names the current
 * selection nothing is printed. Once one row names something else every row prints its own, so a model
 * switched mid-task is visible where it was switched.
 *
 * The selection holds the provider display name beside the model name, because a row can be called either:
 * an agent with no static model list is labelled by its display name, and an agent's compaction row names
 * its provider, not a model. Without that second name, one compaction labels every row of the task.
 */
export function modelNamesToDraw(
    rows: NamedRow[],
    selectedModel: string,
    selectedProviderName: string,
): Set<string> {
    const names = new Set<string>();
    for (const row of rows) {
        const name = row.stats?.model_name;
        if (name) names.add(name);
    }
    const selection = new Set([selectedModel, selectedProviderName].filter(Boolean));
    for (const name of names) {
        if (!selection.has(name)) return names;
    }
    return new Set();
}
