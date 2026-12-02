import { describe, it, expect, vi, beforeAll, beforeEach, afterEach } from 'vitest';
import { render, cleanup } from '@testing-library/svelte';

// Mocks needed by Card (same shape as card-action-padding.unit.svelte.ts).
vi.mock('svelte/transition', () => ({ slide: vi.fn(), fade: vi.fn() }));
vi.mock('$lib/assets/icons/commit-push.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/shield.svg?raw', () => ({ default: '' }));
vi.mock('$lib/assets/icons/shield-off.svg?raw', () => ({ default: '' }));
vi.mock('$lib/components/Icon.svelte', () => ({ default: () => '' }));

vi.mock('$lib/stores', () => ({
    appStore: {
        selectedTask: null,
        board: null,
        projects: [],
        config: { providers: [] },
        editTaskData: null,
        showEditTask: false,
        selectedProject: null,
    },
    uiStore: { showCardDetail: false },
    dialogStore: { showToast: vi.fn(), showConfirm: vi.fn() },
    updateTaskInBoard: vi.fn(),
    removeTaskFromBoard: vi.fn(),
}));

import Card from '$lib/components/Card.svelte';
import { MultiSelect } from '$lib/composables/use-multi-select.svelte';
import type { Task } from '$lib/types';

// Touch toggling is the card's mobile branch, so every case here renders on a phone viewport. The
// matchMedia polyfill is read when the card mounts, which is why `mobileMatches` is set before rendering.
let mobileMatches = false;
beforeAll(() => {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: mobileMatches,
        media: query,
        onchange: null,
        addEventListener: () => {},
        removeEventListener: () => {},
        addListener: () => {},
        removeListener: () => {},
        dispatchEvent: () => false,
    }));
});

const TASK_ID = 'frost-amber-quartz';
const OTHER_ID = 'other-1';
const ORIGIN: [number, number] = [100, 400];

function makeTask(): Task {
    return {
        id: TASK_ID,
        project_id: 'proj-1',
        title: 'Scroll should not select',
        prompt: 'do it',
        status: 'backlog',
        execution_state: '',
        has_merge_conflict: false,
        max_consecutive_failed_turns: 0,
        auto_commit: true,
        auto_merge: true,
        subtasks_auto_merge: true,
        operating_mode: 'act',
        title_generating: false,
        summarizing: false,
        created_at: new Date().toISOString(),
        updated_at: new Date().toISOString(),
        moved_at: new Date().toISOString(),
    } as Task;
}

interface Gesture {
    multiSelect: MultiSelect;
    /** Press at {@link ORIGIN}, travelling to `to` when it is given, then lift — unless `end` is false,
     *  which is the gesture the browser never finishes. */
    press(to?: [number, number], end?: boolean): void;
    /** Hold at the origin past the long-press, without travelling. */
    hold(): void;
    /** A press the browser takes over. `thenLift` is the finger coming up anyway, as it does when the
     *  browser claims one finger of a multi-touch press and another finger is still on the card. */
    cancel(thenLift?: boolean): void;
}

function renderCard(multiSelect: MultiSelect): Gesture {
    const { container } = render(Card, {
        task: makeTask(),
        columnId: 'backlog',
        projectId: 'proj-1',
        childrenMap: new Map<string, Task[]>(),
        expandedTasks: new Set<string>(),
        onToggleExpanded: vi.fn(),
        onCreateChildTask: vi.fn(),
        columnColor: '#888888',
        inline: false,
        onSelect: vi.fn(),
        parentSelected: false,
        onRefreshBoard: vi.fn(),
        multiSelect,
    });
    // A real finger lands on the full-cover overlay, which the card counts as its own body.
    const finger = container.querySelector('a.card-open-link');
    if (!finger) throw new Error('expected the card to render its link overlay');

    /** jsdom has no `Touch`, so a TouchEvent built there carries empty lists: these are plain events
     *  carrying the two the card reads — the live `touches`, and `changedTouches` for a lift. */
    const dispatch = (type: string, point: [number, number] | null) => {
        const event = new Event(type, { bubbles: true, cancelable: true });
        const touch = point ? [{ clientX: point[0], clientY: point[1] }] : [];
        const lifted = type === 'touchend' || type === 'touchcancel';
        Object.assign(event, { touches: lifted ? [] : touch, changedTouches: touch });
        finger.dispatchEvent(event);
    };
    const start = () => dispatch('touchstart', ORIGIN);

    return {
        multiSelect,
        press(to, end = true) {
            start();
            if (to) dispatch('touchmove', to);
            if (end) dispatch('touchend', to ?? ORIGIN);
        },
        hold() {
            start();
            vi.advanceTimersByTime(400);
        },
        cancel(thenLift) {
            start();
            dispatch('touchcancel', ORIGIN);
            if (thenLift) dispatch('touchend', ORIGIN);
        },
    };
}

/** A board already in multi-select mode: one card selected, this card not among them. */
function selection(): MultiSelect {
    const multiSelect = new MultiSelect();
    multiSelect.selectAll([OTHER_ID]);
    return multiSelect;
}

beforeEach(() => {
    mobileMatches = true;
    // The long-press is a 400ms timer; a test that holds a finger advances it deliberately.
    vi.useFakeTimers();
});
afterEach(() => {
    vi.useRealTimers();
    mobileMatches = false;
    cleanup();
});

describe('A scroll that starts on a card selects nothing', () => {
    it.each([
        ['down', 0, 120],
        ['up', 0, -120],
        ['to the next column', 220, 0],
        ['to the previous column', -220, 0],
        ['diagonally', 40, 90],
    ])('leaves the selection alone on a swipe %s', (_name, dx, dy) => {
        const gesture = renderCard(selection());
        gesture.press([ORIGIN[0] + dx, ORIGIN[1] + dy]);
        expect(gesture.multiSelect.toArray()).toEqual([OTHER_ID]);
    });

    it('does not undo the card a long-press selected when the finger then scrolls away', () => {
        const gesture = renderCard(new MultiSelect());
        gesture.hold();
        expect(gesture.multiSelect.toArray()).toEqual([TASK_ID]);
        gesture.press([ORIGIN[0], ORIGIN[1] + 120]);
        expect(gesture.multiSelect.toArray()).toEqual([TASK_ID]);
    });

    it('arms no hold on a swipe, even one whose gesture never reports an end', () => {
        const gesture = renderCard(new MultiSelect());
        gesture.press([ORIGIN[0], ORIGIN[1] + 120], false);
        vi.advanceTimersByTime(400);
        expect(gesture.multiSelect.hasSelection).toBe(false);
    });

    it('selects nothing when the browser takes the gesture mid-press', () => {
        const gesture = renderCard(selection());
        gesture.cancel();
        vi.advanceTimersByTime(400);
        expect(gesture.multiSelect.toArray()).toEqual([OTHER_ID]);
    });

    it('drops a pending long-press when the browser cancels it before the hold completes', () => {
        const gesture = renderCard(new MultiSelect());
        gesture.cancel();
        vi.advanceTimersByTime(400);
        expect(gesture.multiSelect.hasSelection).toBe(false);
    });

    it('selects nothing when a press the browser claimed still lifts', () => {
        const gesture = renderCard(selection());
        gesture.cancel(true);
        expect(gesture.multiSelect.toArray()).toEqual([OTHER_ID]);
    });
});

describe('A tap on a card still toggles it', () => {
    it('toggles a card the finger stayed on', () => {
        const gesture = renderCard(selection());
        gesture.press();
        expect(gesture.multiSelect.isSelected(TASK_ID)).toBe(true);
    });

    it('a tap too quick to be a hold selects nothing', () => {
        const gesture = renderCard(new MultiSelect());
        gesture.press();
        vi.advanceTimersByTime(400);
        expect(gesture.multiSelect.hasSelection).toBe(false);
    });

    it('toggles a card under a finger that only jittered', () => {
        const gesture = renderCard(selection());
        gesture.press([ORIGIN[0] + 3, ORIGIN[1] + 4]);
        expect(gesture.multiSelect.isSelected(TASK_ID)).toBe(true);
    });

    it('selects the first card on a long-press with nothing selected yet', () => {
        const gesture = renderCard(new MultiSelect());
        gesture.hold();
        expect(gesture.multiSelect.toArray()).toEqual([TASK_ID]);
    });

    it('toggles again on a second tap, leaving nothing selected', () => {
        const gesture = renderCard(selection());
        gesture.press();
        gesture.press();
        expect(gesture.multiSelect.toArray()).toEqual([OTHER_ID]);
    });

    it('toggles on a tap that follows a swipe over the same card', () => {
        const gesture = renderCard(selection());
        gesture.press([ORIGIN[0], ORIGIN[1] + 120]);
        gesture.press();
        expect(gesture.multiSelect.isSelected(TASK_ID)).toBe(true);
    });

    it('deselects on a tap after a hold selected the card', () => {
        const gesture = renderCard(new MultiSelect());
        gesture.hold();
        gesture.press();
        expect(gesture.multiSelect.toArray()).toEqual([]);
    });
});
