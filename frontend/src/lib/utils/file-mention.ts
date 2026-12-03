/**
 * file-mention.ts backs the @ file mention feature: it detects an @ trigger in the textarea, extracts
 * the search query, inserts an @path reference, and measures the input for the dropdown.
 */

/** MentionTrigger is an @ mention trigger detected at the cursor position. */
export interface MentionTrigger {
	/** Index in the textarea value where the @ appears. */
	atIndex: number;
	/** Text typed after the @, which may be empty. */
	query: string;
}

/**
 * detectMentionAtCursor returns the @ trigger the cursor sits inside or immediately after, or null when
 * no @ is active there.
 *
 * Rules:
 * - The @ is preceded by start-of-string, whitespace, or another @
 * - The cursor is at or after the @, within the word following it
 * - The word after the @ carries alphanumeric, /, -, _, . characters
 */
export function detectMentionAtCursor(value: string, cursorPos: number): MentionTrigger | null {
	let atIndex = -1;
	for (let i = Math.min(cursorPos, value.length - 1); i >= 0; i--) {
		if (value[i] === '@') {
			if (i === 0 || /\s/.test(value[i - 1]) || value[i - 1] === '@') {
				atIndex = i;
				break;
			}
		}
		if (i > 0 && /\s/.test(value[i])) {
			break;
		}
	}

	if (atIndex === -1) return null;

	const afterAt = value.slice(atIndex + 1, cursorPos);
	const match = afterAt.match(/^([a-zA-Z0-9/_\-.\s]*)$/);
	if (!match) return null;

	const query = match[1].trimEnd();
	// The cursor may sit one past the query, where the typed @ would have ended.
	const mentionEnd = atIndex + 1 + query.length;
	if (cursorPos < atIndex || cursorPos > mentionEnd + 1) return null;

	return { atIndex, query };
}

/** insertMention replaces the current @ trigger with @path, and returns the new value and the
 * cursor position at the end of the inserted text. */
export function insertMention(value: string, atIndex: number, query: string, path: string): { value: string; cursorPos: number } {
	const before = value.slice(0, atIndex);
	const after = value.slice(atIndex + 1 + query.length);
	const newValue = before + '@' + path + after;
	const newCursorPos = atIndex + 1 + path.length;
	return { value: newValue, cursorPos: newCursorPos };
}

/**
 * getInputRect returns the container's bounding rectangle in viewport coordinates, so the dropdown
 * aligns with the visible input boundary rather than the textarea's content.
 */
export function getInputRect(container: HTMLElement): { top: number; bottom: number; left: number; width: number } | null {
	try {
		const rect = container.getBoundingClientRect();
		return { top: rect.top, bottom: rect.bottom, left: rect.left, width: rect.width };
	} catch {
		return null;
	}
}
