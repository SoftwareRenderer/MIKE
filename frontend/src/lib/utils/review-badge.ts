/**
 * The number the board's menu button shows as its Review badge. The counts come from the `project_counts`
 * frame.
 */

/** BADGE_CAP is the largest number the badge's circle holds. */
const BADGE_CAP = 99;

/**
 * reviewTotal returns how many tasks wait in Review across every project. The menu the badge sits beside
 * opens every project, so the figure counts every project and not only the one on screen.
 */
export function reviewTotal(counts: Record<string, { review: number }>): number {
    let total = 0;
    for (const project of Object.values(counts)) {
        // The counts arrive as JSON: a project can be missing its Review figure.
        if (Number.isFinite(project.review)) total += project.review;
    }
    return total;
}

/** reviewBadgeText returns the badge's text: the total, or `99+` once the total passes BADGE_CAP. */
export function reviewBadgeText(total: number): string {
    return total > BADGE_CAP ? `${BADGE_CAP}+` : String(total);
}
