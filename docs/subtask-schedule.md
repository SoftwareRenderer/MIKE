# The subtask schedule

What the executor starts, and when. It owns the two decisions the scheduler and the routes must agree on:
a paused branch runs nothing, and a task with unfinished children never runs its own turn. It does not own
which rows a card draws — that is `docs/subtask-outline.md` — nor which stops a run answers from its parent,
which is `docs/auto-answer.md`.

## What must stay true

- **A paused row is a stop, not a schedule decision.** The scheduler starts nothing inside a paused branch,
  and it never restarts a paused row on its own. `backend/exec/pause.go` owns the ordering that makes this
  hold: rows are marked paused *before* the cancellation runs, so the scheduler cannot read a cancelling run
  as a finished branch and resume what waits below it.
- **A person's pause outranks the memory supervisor's promise.** `memory_supervisor_paused` arms the resume
  the supervisor owes a row it stopped. Pausing a branch clears it across every row, because `StopTask`
  clears it only for a row holding a run. And the resume reads `Store.HasPausedAncestor` first: a flag left
  on a branch someone else stopped is not the supervisor's to honour.
- **A task with unfinished children never runs its own turn.** A parent waits for its subtree, so a turn that
  started over an unfinished child would answer for work the children have not done.
- **One home for that decision.** `startUnderSchedule` (`backend/api/task.go`) is where a click decides
  between starting a child, starting the clicked row, or resting on rows that are still finishing. Every
  start route reaches it, so no caller states a subset of that choice.
- **A child starts through `StartSubtask`**, the one starter that inherits the parent's model config. A child
  started any other way runs on the worker default and reads as a provider difference on its card.

## How it is held

`StartReadySubtasks` asks `subtasksToStart` which rows are runnable now, and `IsStartableNow` answers it per
row; the schedule reads the same two functions the card's wave ordering mirrors
(`docs/subtask-outline.md → What must stay true`). A pause is stored on rows rather than in memory, so a
restart of the server cannot resurrect a branch a person stopped.

## Checking this

`go test ./backend/exec/` fails when the scheduler starts inside a paused branch or starts a parent over an
unfinished child — `TestSupervisorResumesNothingInsideAPausedBranch` and
`TestPauseTaskAndDescendants_RevokesTheSupervisorsResume` for the memory supervisor's half of it; `go test
./backend/api/` covers `startUnderSchedule`'s three answers.
`make check-race` over `./backend/server/` covers the same paths under contention. The card that offers the
pause reads the whole branch: `frontend/src/lib/components/__tests__/card-parent-pause.unit.svelte.ts`.