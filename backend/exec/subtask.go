package exec

import (
	"fmt"
	"os"
	"strings"
	"time"

	"mike/backend/types"

	"mike/pkg/logging"
)

// ChildrenAllDone reports whether every child in the slice has the "done" status. An empty slice, which
// means no children, counts as done.
func ChildrenAllDone(children []types.Task) bool {
	for i := range children {
		if children[i].Status != types.StatusDone {
			return false
		}
	}
	return true
}

// AllChildrenDone reports whether the task's direct children are all done; ChildrenAllDone gives the
// rule, including that no children counts as done.
func (te *TaskExecutor) AllChildrenDone(taskID string) (bool, error) {
	children, err := te.store.Children(taskID)
	if err != nil {
		return false, err
	}
	return ChildrenAllDone(children), nil
}

// IsStartableNow reports whether the task can run its own execution now: a startable board state and all
// children done.
func (te *TaskExecutor) IsStartableNow(t types.Task) bool {
	if !isIncompleteForStart(t) {
		return false
	}
	done, err := te.AllChildrenDone(t.ID)
	return err == nil && done
}

// startableSubtask is a task able to run and the depth it was found at.
type startableSubtask struct {
	task  types.Task
	depth int
}

// startableSubtasks collects the tasks able to run now: a startable board state and all children done. A
// task with unfinished children is descended into instead of collected, so no member is an ancestor of
// another and starting the set cannot put a parent beside its own child.
func (te *TaskExecutor) startableSubtasks(tasks []types.Task) []startableSubtask {
	var found []startableSubtask
	var walk func(tasks []types.Task, depth int)
	walk = func(tasks []types.Task, depth int) {
		for _, t := range tasks {
			if !isIncompleteForStart(t) {
				// Not startable (review, failed, done) — its subtree contributes nothing.
				continue
			}
			children, err := te.store.Children(t.ID)
			if err != nil || len(children) == 0 {
				// A leaf, or children that cannot be read — startable as it stands.
				found = append(found, startableSubtask{t, depth})
				continue
			}
			if ChildrenAllDone(children) {
				found = append(found, startableSubtask{t, depth})
				continue
			}
			walk(children, depth+1)
		}
	}
	walk(tasks, 1)
	return found
}

// FindStartableSubtasks returns every startable descendant at any depth: a task once its children are
// done, otherwise the ready tasks inside it.
func (te *TaskExecutor) FindStartableSubtasks(tasks []types.Task) []types.Task {
	found := te.startableSubtasks(tasks)
	out := make([]types.Task, 0, len(found))
	for _, s := range found {
		out = append(out, s.task)
	}
	return out
}

// FindDeepestStartableSubtasks returns the startable subtasks at the deepest level, so a shallower
// sibling waits while a deeper branch still has work.
func (te *TaskExecutor) FindDeepestStartableSubtasks(tasks []types.Task) []types.Task {
	found := te.startableSubtasks(tasks)
	if len(found) == 0 {
		return nil
	}
	maxDepth := 0
	for _, s := range found {
		if s.depth > maxDepth {
			maxDepth = s.depth
		}
	}
	var deepest []types.Task
	for _, s := range found {
		if s.depth == maxDepth {
			deepest = append(deepest, s.task)
		}
	}
	return deepest
}

// isIncompleteForStart reports whether a task sits in a startable board state: backlog, or in_progress
// and not running, failed or paused — a paused row waits for the start that answers it (pause.go). Board
// state only. An unstartable row contributes no descendants, so a paused branch never enters the set.
func isIncompleteForStart(t types.Task) bool {
	if t.Status == types.StatusBacklog {
		return true
	}
	if t.Status == types.StatusInProgress {
		switch t.ExecutionState {
		case types.ExecStateRunning, types.ExecStateFailed, types.ExecStatePaused:
			return false
		}
		return true
	}
	return false
}

// SelectSubtaskToStart picks the subtask to start: the sole deepest startable one, or the LLM's choice
// when several tie, with the first as the fallback when the LLM call fails. It returns the empty string
// when none is startable.
//
// It does not honour the "run subtasks in parallel" setting; a start path that honours it uses
// StartReadySubtasks or subtasksToStart.
func (te *TaskExecutor) SelectSubtaskToStart(parent *types.Task, subtasks []types.Task) string {
	deepest := te.FindDeepestStartableSubtasks(subtasks)
	if len(deepest) == 0 {
		return ""
	}
	if len(deepest) == 1 {
		return deepest[0].ID
	}

	// Several deepest subtasks — the LLM picks one.
	var subtaskParts []string
	for i, s := range deepest {
		promptPreview := types.ClipMark(s.Prompt, 300, "...")
		subtaskParts = append(subtaskParts, fmt.Sprintf("Subtask %d (ID: %s):\n  Title: %s\n  Description: %s",
			i+1, s.ID, s.Title, promptPreview))
	}

	promptPreview := types.Clip(parent.Prompt, 500)
	prompt := fmt.Sprintf(`You are a task scheduler. Given a parent task and its deepest-level incomplete subtasks, select the ONE subtask that should be started first. Consider dependencies, complexity, and logical ordering.

Parent task:
  Title: %s
  Description: %s

Incomplete subtasks (deepest level):
%s

Return ONLY the subtask ID (e.g. "frost-amber-quartz"), nothing else.`,
		parent.Title, promptPreview, strings.Join(subtaskParts, "\n\n"))

	serverURL := parent.LlamaServerURL
	modelName := parent.ModelName
	if serverURL == "" || modelName == "" {
		logging.For(logging.Exec).With(logging.TaskID, parent.ID).Infof("no LLM config, using fallback")
		return deepest[0].ID
	}

	ctx, cancel := detachedTimeout(te.detached, 15*time.Second)
	defer cancel()

	messages := []types.ChatMessage{
		{Role: "system", Content: "You are a task scheduler. Return only a task ID."},
		{Role: "user", Content: prompt},
	}

	usage, response, err := te.ChatCompletion(ctx, serverURL, modelName, messages, nil)
	// The pick is the parent's decision, so the call is charged to the parent.
	te.PriceCall(parent.ID, serverURL, modelName, usage)
	if err != nil {
		logging.For(logging.Exec).With(logging.TaskID, parent.ID).Warnf("LLM call failed: %v, using fallback", err)
		return deepest[0].ID
	}

	selectedID := strings.TrimSpace(response)
	// Check the returned ID against the deepest subtasks.
	for _, s := range deepest {
		if s.ID == selectedID {
			logging.For(logging.Exec).With(logging.TaskID, parent.ID).Infof("LLM selected subtask %s", selectedID)
			return selectedID
		}
	}

	logging.For(logging.Exec).With(logging.TaskID, parent.ID).Warnf("LLM returned invalid ID %q, using fallback", selectedID)
	return deepest[0].ID
}

// inheritParentModelConfig fills only missing provider and model settings.
func (te *TaskExecutor) inheritParentModelConfig(projectID string, subtask, parent *types.Task) error {
	if subtask.LlamaServerURL == "" && parent.LlamaServerURL != "" {
		subtask.LlamaServerURL = parent.LlamaServerURL
	}
	if subtask.ModelName == "" && parent.ModelName != "" {
		subtask.ModelName = parent.ModelName
	}
	if subtask.LlamaServerURL != "" || subtask.ModelName != "" {
		if err := te.storeTask(subtask, projectID); err != nil {
			return fmt.Errorf("update subtask model config: %w", err)
		}
	}
	return nil
}

// StartSubtask starts the executor for one subtask, inheriting the parent's LLM config and ensuring the
// parent's branch. It does not move the parent or its siblings — the caller places the chain.
func (te *TaskExecutor) StartSubtask(projectID, subtaskID string, origin StartOrigin) error {
	subtask, err := te.store.TaskByID(subtaskID)
	if err != nil {
		return fmt.Errorf("get subtask: %w", err)
	}
	if subtask.ParentTaskID == "" {
		return fmt.Errorf("task has no parent")
	}

	parent, err := te.store.TaskByID(subtask.ParentTaskID)
	if err != nil {
		return fmt.Errorf("get parent: %w", err)
	}

	if err := te.inheritParentModelConfig(projectID, subtask, parent); err != nil {
		return err
	}

	// The parent needs a branch to act as the subtask's merge target. This does not change the
	// parent's status — it stays in its current column.
	previousBranch := parent.Branch
	if err := te.merge.EnsureParentBranch(projectID, parent); err != nil {
		return fmt.Errorf("ensure parent branch: %w", err)
	}
	parent, _ = te.store.TaskByID(subtask.ParentTaskID)
	if parent.Branch != previousBranch {
		te.appStreamMgr.BroadcastTaskUpdated(projectID, parent)
	}
	if parent.Branch != "" {
		// The stored branch may be stale, for example set before collision resolution, so sync it to
		// the branch the worktree actually holds.
		if parentWtPath, wtErr := te.worktreeMgr.WorktreePath(parent.ID); wtErr == nil {
			if _, statErr := os.Stat(parentWtPath); statErr == nil {
				if actualBranch, gitErr := te.worktreeMgr.GitRunInDirOutput(parentWtPath, "rev-parse", "--abbrev-ref", "HEAD"); gitErr == nil {
					actualBranch = strings.TrimSpace(actualBranch)
					if actualBranch != "" && actualBranch != parent.Branch {
						parent.Branch = actualBranch
						parent.UpdatedAt = time.Now().UTC()
						_ = te.storeTaskBranch(parent, projectID)
						te.appStreamMgr.BroadcastTaskUpdated(projectID, parent)
					}
				}
			}
		}
	}

	te.appStreamMgr.BroadcastTaskUpdated(projectID, subtask)

	return te.StartTask(projectID, subtaskID, origin)
}

// AutoStartNextSibling continues the autostart chain after a task finishes: it starts the subtasks
// subtasksToStart picks under the parent, or the parent itself once all its children are done and it was
// already in_progress. A child in review or failed halts that branch while the scheduler bubbles up to an
// ancestor's other branches, and so does a paused parent. A chain that did not continue is invisible on
// the board: the next sibling never starts.
func (te *TaskExecutor) AutoStartNextSibling(projectID, finishedTaskID, parentTaskID string) error {
	parent, err := te.store.TaskByID(parentTaskID)
	if err != nil {
		return fmt.Errorf("get parent task: %w", err)
	}
	// Only continue under an in_progress or backlog parent that has not completed.
	if parent.Status != types.StatusInProgress && parent.Status != types.StatusBacklog {
		return nil
	}
	if parent.ExecutionState == types.ExecStateCompleted {
		return nil
	}
	// A paused parent is a branch someone stopped: nothing starts under it, and it is not autostarted
	// once its children are done. Bubble up, because its siblings belong to another branch.
	if parent.ExecutionState == types.ExecStatePaused {
		return te.autoStartAncestorSiblings(projectID, parent, finishedTaskID)
	}

	children, err := te.store.Children(parent.ID)
	if err != nil {
		return fmt.Errorf("get children: %w", err)
	}

	// Pending siblings (startable board state; the finished task excluded).
	var pending []types.Task
	for _, c := range children {
		if c.ID == finishedTaskID {
			continue
		}
		// Skip a sibling that already has a live executor (running, or queued as "Pending"
		// in_progress+idle in parallel mode): restarting it would cancel its slot and drop its queue
		// position. Sequential mode never pre-starts siblings, so the check answers false there.
		if te.hasLiveExecutor(c.ID) {
			continue
		}
		if isIncompleteForStart(c) {
			pending = append(pending, c)
		}
	}

	allDone := ChildrenAllDone(children)

	if len(pending) > 0 {
		// A Backlog parent was never started by the user, so no sibling autostart.
		if parent.Status == types.StatusBacklog {
			logging.For(logging.Startup).Infof("parent %s is in backlog, skipping sibling auto-start (%d pending siblings)", parentTaskID, len(pending))
			return nil
		}

		ids := te.subtasksToStart(parent, pending)
		if len(ids) == 0 {
			// Nothing startable: the branch is blocked, for example by a child in review. Bubble up so
			// the ancestor's other branches can progress.
			return te.autoStartAncestorSiblings(projectID, parent, finishedTaskID)
		}
		_, err = te.startSubtasks(projectID, parent, ids, finishedTaskID)
		return err
	}

	if allDone {
		// All children are done: autostart the parent only if the user started it.
		if parent.Status == types.StatusInProgress {
			logging.For(logging.Startup).With(logging.TaskID, finishedTaskID).Infof("all children done, starting parent %s", parent.ID)
			if err := te.StartTask(projectID, parent.ID, StartedByServer); err != nil {
				logging.For(logging.Startup).With(logging.TaskID, finishedTaskID).Warnf("failed to start parent %s: %v", parent.ID, err)
			} else {
				started, _ := te.store.TaskByID(parent.ID)
				if started != nil {
					te.appStreamMgr.BroadcastTaskUpdated(projectID, started)
				}
			}
		} else {
			logging.For(logging.Startup).With(logging.TaskID, finishedTaskID).Infof("all children done, parent %s in backlog — waiting for user to start", parent.ID)
		}
		return nil
	}

	return te.autoStartAncestorSiblings(projectID, parent, finishedTaskID)
}

// subtasksToStart makes the scheduling decision under a parent: every startable descendant at any depth
// with "run subtasks in parallel", otherwise the single deepest pick. startSubtasks carries it out.
func (te *TaskExecutor) subtasksToStart(parent *types.Task, subtasks []types.Task) []string {
	if te.configStore.RunSiblingsParallel() {
		startable := te.FindStartableSubtasks(subtasks)
		ids := make([]string, 0, len(startable))
		for _, s := range startable {
			ids = append(ids, s.ID)
		}
		return ids
	}
	if id := te.SelectSubtaskToStart(parent, subtasks); id != "" {
		return []string{id}
	}
	return nil
}

// StartReadySubtasks starts the subtasks ready under a parent and reports which ones started. No result
// and no error means nothing is ready, which is not a failure: the caller decides whether the parent then
// runs. Every caller asks for this branch to run, so a pause on it is cleared here first.
func (te *TaskExecutor) StartReadySubtasks(projectID, parentID string) (started []string, firstErr error) {
	if err := te.resumeBranch(parentID); err != nil {
		return nil, fmt.Errorf("resume branch: %w", err)
	}
	parent, err := te.store.TaskByID(parentID)
	if err != nil {
		return nil, fmt.Errorf("get parent task: %w", err)
	}
	subtasks, err := te.store.Children(parentID)
	if err != nil {
		return nil, fmt.Errorf("get children: %w", err)
	}
	return te.startSubtasks(projectID, parent, te.subtasksToStart(parent, subtasks), "")
}

// startSubtasks starts the chosen subtasks autostarted; a failed start does not stop the others. It skips
// a task with a live executor: StartTask refuses only a running task, so restarting one queued for a slot
// would leave two executors for one task, and only the second reachable by StopTask.
func (te *TaskExecutor) startSubtasks(projectID string, parent *types.Task, ids []string, triggeredBy string) (started []string, firstErr error) {
	for _, id := range ids {
		if te.hasLiveExecutor(id) {
			continue
		}
		// Read the row again: it may have moved since the schedule was built. prepareTaskExecution
		// carries its own guard.
		fresh, err := te.store.TaskByID(id)
		if err != nil || !te.IsStartableNow(*fresh) {
			logging.For(logging.Startup).With(logging.TaskID, id).Infof("no longer startable, skipping (parent=%s)", parent.ID)
			continue
		}
		if err := te.StartSubtask(projectID, id, StartedByServer); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			logging.For(logging.Startup).With(logging.TaskID, id).Warnf("failed to start subtask (parent=%s): %v", parent.ID, err)
			continue
		}
		started = append(started, id)
	}

	if len(started) == 0 {
		return nil, firstErr
	}
	if triggeredBy != "" {
		logging.For(logging.Startup).With(logging.TaskID, triggeredBy).Infof("finished, starting %d subtask(s) %v (parent=%s)", len(started), started, parent.ID)
	} else {
		logging.For(logging.Startup).With(logging.TaskID, parent.ID).Infof("starting %d subtask(s) %v", len(started), started)
	}
	return started, firstErr
}

// autoStartAncestorSiblings bubbles up one level so the waiting parent's sibling branches can progress.
// The parent is passed as finishedTaskID to exclude it from its own sibling list. Bubbling stops at a
// Backlog ancestor, which the user never started.
func (te *TaskExecutor) autoStartAncestorSiblings(projectID string, parent *types.Task, finishedTaskID string) error {
	if parent.ParentTaskID == "" {
		return nil // root parent, no more levels
	}
	grandparent, err := te.store.TaskByID(parent.ParentTaskID)
	if err != nil {
		return nil
	}
	if grandparent.Status == types.StatusBacklog {
		logging.For(logging.Startup).Infof("ancestor %s is in backlog, skipping auto-start", grandparent.ID)
		return nil
	}
	logging.For(logging.Startup).With(logging.TaskID, finishedTaskID).Infof("parent %s starts nothing now, recursing up to %s", parent.ID, parent.ParentTaskID)
	return te.AutoStartNextSibling(projectID, parent.ID, parent.ParentTaskID)
}
