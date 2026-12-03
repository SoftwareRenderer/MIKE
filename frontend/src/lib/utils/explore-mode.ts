/** ExploreModeState is the mode a task is in and how it got there. */
interface ExploreModeState {
    mode: string; // "act" | "plan" | "explore"
    modeChangedByUser: boolean; // user picked a mode explicitly
    autoExploreBase: string | null; // mode before auto-switch; null if not auto-set
}

/** applyExploreModeRule turns Explore mode on when the prompt holds a `?`, else back to `autoExploreBase`. */
export function applyExploreModeRule(prompt: string, prev: ExploreModeState): ExploreModeState {
    if (prev.modeChangedByUser) return prev;
    if (prompt.includes('?')) {
        if (prev.mode !== 'explore') {
            return { ...prev, mode: 'explore', autoExploreBase: prev.mode };
        }
        return prev;
    }
    if (prev.mode === 'explore' && prev.autoExploreBase !== null) {
        return { ...prev, mode: prev.autoExploreBase, autoExploreBase: null };
    }
    return prev;
}
