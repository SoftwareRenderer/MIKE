// Package api holds the request-facing domain operations the API is made of — tasks, projects,
// board state, per-project git — between backend/server and the store, git and exec layers below.
// Long-running work belongs to backend/exec, not here.
package api

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"uuid"

	"mike/backend/config"
	"mike/backend/errs"
	"mike/backend/exec"
	"mike/backend/git"
	"mike/backend/httputil"
	"mike/backend/prompts"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/term"
	"mike/backend/types"
	"mike/pkg/logging"
)

// TaskHandler answers the task routes.
type TaskHandler struct {
	store          *store.Store
	boardStreamMgr *stream.AppStreamManager
	configStore    *config.ConfigStore
	terminalMgr    *term.TerminalManager
	executor       *exec.TaskExecutor
	worktreeMgr    *git.WorktreeManager
	commitQueue    *exec.CommitQueue
	sandboxMgr     taskSandboxOps
	// removes the loaded development copy a deleted task left in the extensions tree. Declared with the
	// task's teardown so the deletion stays one path; nil means no extensions to develop.
	devStagingPrune func(taskID string)
}

// SetDevStagingPrune aims a deleted task's teardown at the development namespace.
func (h *TaskHandler) SetDevStagingPrune(prune func(taskID string)) {
	h.devStagingPrune = prune
}

// taskSandboxOps is the sandbox operations used for port refresh.
type taskSandboxOps interface {
	GetContainerPorts(taskID string) ([]types.AssignedPort, error)
}

// TaskDeps is the dependencies for TaskHandler.
type TaskDeps struct {
	Store       *store.Store
	BoardStream *stream.AppStreamManager
	ConfigStore *config.ConfigStore
	TerminalMgr *term.TerminalManager
	Executor    *exec.TaskExecutor
	WorktreeMgr *git.WorktreeManager
	CommitQueue *exec.CommitQueue
	SandboxMgr  taskSandboxOps
}

// NewTaskHandler builds a TaskHandler from its dependencies.
func NewTaskHandler(deps TaskDeps) *TaskHandler {
	return &TaskHandler{
		store:          deps.Store,
		boardStreamMgr: deps.BoardStream,
		configStore:    deps.ConfigStore,
		terminalMgr:    deps.TerminalMgr,
		executor:       deps.Executor,
		worktreeMgr:    deps.WorktreeMgr,
		commitQueue:    deps.CommitQueue,
		sandboxMgr:     deps.SandboxMgr,
	}
}

// refreshTaskPorts updates AssignedPorts from the sandbox container.
func (h *TaskHandler) refreshTaskPorts(task *types.Task) {
	if h.sandboxMgr == nil {
		return
	}
	ports, err := h.sandboxMgr.GetContainerPorts(task.ID)
	if err == nil && ports != nil {
		task.AssignedPorts = ports
	}
}

// EnrichWorktreeExists sets WorktreeExists for each task from the worktree directories on disk.
func EnrichWorktreeExists(tasks []types.Task, workspaceDir string) {
	// One directory read per project, not one per task.
	listed := make(map[string]map[string]bool)
	for i := range tasks {
		names, ok := listed[tasks[i].ProjectID]
		if !ok {
			names = worktreeNames(filepath.Join(workspaceDir, tasks[i].ProjectID))
			listed[tasks[i].ProjectID] = names
		}
		tasks[i].WorktreeExists = names[tasks[i].ID]
	}
}

// worktreeNames returns the names of the worktree directories under projectDir. A worktree is always
// a directory, so other entry types do not count. An unreadable projectDir returns an empty set.
func worktreeNames(projectDir string) map[string]bool {
	entries, err := os.ReadDir(projectDir)
	if err != nil {
		return map[string]bool{}
	}
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			names[e.Name()] = true
		}
	}
	return names
}

// enrichTaskWorktree sets WorktreeExists for one task. It shares worktreeNames with
// EnrichWorktreeExists, so the two answer a path the same way.
func enrichTaskWorktree(task *types.Task, workspaceDir string) {
	task.WorktreeExists = worktreeNames(filepath.Join(workspaceDir, task.ProjectID))[task.ID]
}

// HandleList lists or creates tasks for a project.
func (h *TaskHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	switch r.Method {
	case http.MethodGet:
		tasks, err := h.store.GetTasksByProject(projectID)
		if err != nil {
			httputil.Fail(w, err, "get tasks", "project not found")
			return
		}
		if h.configStore != nil {
			EnrichWorktreeExists(tasks, h.configStore.WorkspaceDir())
		}
		for i := range tasks {
			h.refreshTaskPorts(&tasks[i])
		}
		httputil.JSONResponse(w, http.StatusOK, tasks)
	case http.MethodPost:
		body, ok := httputil.MessageBody(w, r)
		if !ok {
			return
		}
		var task types.Task
		// The body is decoded twice, on purpose: into types.Task for the values, and into the
		// still-encoded fields to answer "did the client send this key at all", which no struct
		// can tell (an omitted field and a zero one look the same once decoded).
		var rawBody fieldsPresent
		if err := json.Unmarshal(body, &rawBody); err != nil {
			httputil.JSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		if err := json.Unmarshal(body, &task); err != nil {
			httputil.JSONError(w, http.StatusBadRequest, "invalid JSON")
			return
		}
		// attachments is not a field on Task, so it is the one value read back out of the raw
		// fields — decoded rather than asserted, because `att.(string)` panics on a number.
		var attachments string
		if _, err := rawBody.decode("attachments", &attachments); err != nil {
			httputil.JSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		var clientToken string
		if _, err := rawBody.decode("client_token", &clientToken); err != nil {
			httputil.JSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		// A create whose answer was lost is answered by the task that exists; inserting it again would make two
		// cards for one click.
		if existing, claimed := h.store.ClaimedCreate(clientToken, projectID); claimed {
			claimedTask, err := h.store.GetTask(projectID, existing)
			if err != nil {
				httputil.Fail(w, err, "get created task", "task not found")
				return
			}
			httputil.JSONResponse(w, http.StatusCreated, claimedTask)
			return
		}
		// A mode nothing dispatches on must not reach the row: the tool-set switch falls through
		// to act, so the task would be offered write tools while reading as something else.
		if _, valid := types.ParseOperatingMode(string(task.OperatingMode)); task.OperatingMode != "" && !valid {
			httputil.JSONError(w, http.StatusBadRequest, "unknown operating mode")
			return
		}
		// plan_mode is the retired boolean spelling of operating_mode. Two spellings deciding one
		// mode is how the older one wins over an explicit operating_mode in the same body, so a
		// request that still carries it is refused rather than reinterpreted.
		if rawBody.has("plan_mode") {
			httputil.JSONError(w, http.StatusBadRequest, "plan_mode is not a task field: send operating_mode (act, plan or explore)")
			return
		}
		task.ID = ""
		task.ProjectID = projectID
		// The sandbox layer records these as a container is removed; a body cannot produce them.
		task.SandboxMemoryPeakMB = 0
		task.SandboxOOMKills = 0
		task.MemoryAlertAck = nil
		if task.Status == "" {
			task.Status = types.StatusBacklog
		}
		now := time.Now().UTC()
		task.CreatedAt = now
		task.UpdatedAt = now
		if task.Title == "" && task.Prompt != "" {
			task.Title = autoGenerateTitle(task.Prompt)
		}
		skipFields := make(map[string]struct{})
		for _, k := range []string{"auto_commit", "auto_merge", "subtasks_auto_merge", "operating_mode", "max_consecutive_failed_turns"} {
			if rawBody.has(k) {
				skipFields[k] = struct{}{}
			}
		}
		var parentTask *types.Task
		if task.ParentTaskID != "" {
			parent, err := h.store.GetTask(projectID, task.ParentTaskID)
			if err != nil {
				httputil.JSONError(w, http.StatusBadRequest, "parent task not found")
				return
			}
			if task.ParentTaskID == task.ID {
				httputil.JSONError(w, http.StatusBadRequest, "task cannot be its own parent")
				return
			}
			parentTask = parent
		}
		applyTaskDefaults(&task, h.configStore, parentTask, skipFields)
		if parentTask != nil {
			task.Status = types.SubtaskStatusFor(parentTask.Status)
			if task.Status == types.StatusInProgress {
				task.ExecutionState = types.ExecStateIdle
			}
		}
		types.ClearSubtaskBaseBranch(&task)
		if isShortTitle(task.Prompt) {
			task.TitleGenerating = false
		} else {
			task.TitleGenerating = true
		}
		if err := h.store.CreateTask(&task); err != nil {
			httputil.Fail(w, err, "create task", "project not found")
			return
		}
		if err := h.store.ClaimWrite(clientToken, projectID, task.ID, store.ClaimCreateTask, task.ID); err != nil {
			logging.For(logging.HTTP).With(logging.TaskID, task.ID).Warnf("created task went unclaimed: %v", err)
		}
		// CreateThread mints the thread's ID into mainThread.
		mainThread := &types.TaskThread{
			TaskID:    task.ID,
			Name:      "Main",
			IsActive:  true,
			GitBranch: task.Branch,
			CreatedAt: now,
		}
		if err := h.store.CreateThread(mainThread); err != nil {
			httputil.Fail(w, err, "create default thread", "task not found")
			return
		}
		task.CurrentThreadID = mainThread.ID
		if err := h.store.UpdateTask(&task); err != nil {
			httputil.Fail(w, err, "update task", "task not found")
			return
		}
		if task.Prompt != "" {
			tm := &types.TaskMessage{
				ID:        uuid.New().String(),
				TaskID:    task.ID,
				ThreadID:  mainThread.ID,
				Role:      "user",
				Content:   task.Prompt,
				CreatedAt: now,
			}
			if attachments != "" {
				tm.Attachments = attachments
			}
			// The task exists whatever this write costs; the log is the only signal its first prompt row
			// is missing.
			if err := h.store.CreateTaskMessage(tm); err != nil {
				logging.For(logging.HTTP).With(logging.TaskID, task.ID).Warnf("created task's prompt row went unwritten: %v", err)
			}
		}
		if task.TitleGenerating {
			h.startTitleGeneration(projectID, task.ID, task.Prompt)
		}
		h.boardStreamMgr.Broadcast(projectID)
		httputil.JSONResponse(w, http.StatusCreated, task)
	default:
		httputil.MethodNotAllowed(w)
	}
}

// HandleByID routes one task's request by method.
func (h *TaskHandler) HandleByID(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	if err := types.ValidateTaskID(taskID); err != nil {
		httputil.JSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	switch r.Method {
	case http.MethodGet:
		task, ok := resolveTask(w, r, h.store)
		if !ok {
			return
		}
		if h.configStore != nil {
			enrichTaskWorktree(task, h.configStore.WorkspaceDir())
		}
		h.refreshTaskPorts(task)
		httputil.JSONResponse(w, http.StatusOK, task)
	case http.MethodPut:
		task, ok := resolveTask(w, r, h.store)
		if !ok {
			return
		}
		var req *taskUpdateRequest
		if !httputil.DecodeJSON(w, r, &req) {
			return
		}
		if req == nil {
			httputil.JSONError(w, http.StatusBadRequest, "request body required")
			return
		}
		// Captured before any field moves: both are compared against the stored row
		// afterwards to decide what else has to change.
		originalSubtasksAutoMerge := task.SubtasksAutoMerge
		originalParentTaskID := task.ParentTaskID

		modeChanged, applyErr := req.apply(task)
		if applyErr != nil {
			httputil.JSONError(w, http.StatusBadRequest, applyErr.Error())
			return
		}
		// The remount applies a changed mount mode, and only a container that is not running can
		// be remounted.
		if modeChanged && task.ExecutionState != types.ExecStateRunning && h.executor != nil {
			h.executor.StopSandbox(task.ID)
		}

		// A parent change re-derives auto_merge and auto_commit, which follow the new parent's
		// "allow subtask to auto merge" preference.
		if req.ParentTaskID != nil && task.ParentTaskID != originalParentTaskID {
			skipFields := req.autoMergeFieldsSent()
			var parentTask *types.Task
			if task.ParentTaskID != "" {
				parent, err := h.store.GetTask(projectID, task.ParentTaskID)
				if err != nil {
					httputil.JSONError(w, http.StatusBadRequest, "parent task not found")
					return
				}
				parentTask = parent
			}
			var cfg *types.Config
			if h.configStore != nil {
				if c, err := h.configStore.GetConfig(); err == nil {
					cfg = c
				}
			}
			types.ApplyTaskCreationDefaults(task, cfg, parentTask, skipFields)
		}
		types.ClearSubtaskBaseBranch(task)
		task.UpdatedAt = time.Now()
		types.EnforceAutoMergePrerequisite(task)
		if err := h.store.UpdateTask(task); err != nil {
			httputil.Fail(w, err, "update task", "task not found")
			return
		}
		if task.SubtasksAutoMerge != originalSubtasksAutoMerge {
			h.propagateSubtasksAutoMerge(taskID, task.SubtasksAutoMerge)
		}
		if h.configStore != nil {
			enrichTaskWorktree(task, h.configStore.WorkspaceDir())
		}
		h.refreshTaskPorts(task)
		h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
		httputil.JSONResponse(w, http.StatusOK, task)
	case http.MethodDelete:
		if _, err := h.store.GetTask(projectID, taskID); err != nil {
			httputil.Fail(w, err, "get task", "task not found")
			return
		}
		h.deleteTaskTrees(projectID, taskID)
		w.WriteHeader(http.StatusNoContent)
	default:
		httputil.MethodNotAllowed(w)
	}
}

// HandleSync returns a digest of task state for synchronization.
func (h *TaskHandler) HandleSync(w http.ResponseWriter, r *http.Request) {
	if err := types.ValidateTaskID(r.PathValue("taskID")); err != nil {
		httputil.JSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	task, ok := resolveTask(w, r, h.store)
	if !ok {
		return
	}
	digest, err := h.syncDigest(task)
	if err != nil {
		httputil.Fault(w, "count task messages", err)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	httputil.JSONResponse(w, http.StatusOK, digest)
}

// HandleClearDone deletes all tasks with status 'done' for a project.
func (h *TaskHandler) HandleClearDone(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")

	tasks, err := h.store.GetTasksByProject(projectID)
	if err != nil {
		httputil.Fail(w, err, "list tasks", "project not found")
		return
	}

	// One read finds the rows that have a child, so a Done task with no child needs no subtree walk.
	parents, err := h.store.ParentTaskIDs()
	if err != nil {
		httputil.Fault(w, "list parents", err)
		return
	}

	var cleared []string
	for _, task := range tasks {
		if task.Status != types.StatusDone {
			continue
		}
		taskID := task.ID
		// Deleting a task deletes its whole subtree, so a Done parent that still holds
		// unfinished work stays on the board to be cleared deliberately.
		if parents[taskID] {
			if unfinished := h.unfinishedDescendants(taskID); unfinished > 0 {
				logging.For(logging.Managers).With(logging.TaskID, taskID).Infof("not cleared: %d descendant(s) still unfinished", unfinished)
				continue
			}
		}
		cleared = append(cleared, taskID)
	}

	h.deleteTaskTrees(projectID, cleared...)
	httputil.JSONResponse(w, http.StatusOK, map[string]any{"deleted": len(cleared)})
}

// HandleMove moves a task to a different column.
func (h *TaskHandler) HandleMove(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	var req types.MoveTaskRequest
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	task, ok := resolveTask(w, r, h.store)
	if !ok {
		return
	}
	// Status is the one field a client sends as free text: checked here, typed below. A
	// value outside the columns leaves the task in the database but on no column -
	// invisible, and unstuckable from the UI. The offending text is not echoed back.
	targetStatus, ok := types.ParseStatus(req.Status)
	if !ok {
		httputil.JSONError(w, http.StatusBadRequest, "unknown status")
		return
	}
	// Block subtasks from moving to Backlog when an ancestor is In Progress.
	if targetStatus == types.StatusBacklog && task.ParentTaskID != "" {
		if err := h.checkAncestorInProgress(task); err != nil {
			httputil.JSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	originalStatus := task.Status // save for revert on auto-start failure
	task.Status = targetStatus
	task.UpdatedAt = time.Now()

	// A task moved out of In Progress stops its executor, so the goroutine exits and
	// HasRunningTasks() reflects the new state.
	if originalStatus == types.StatusInProgress && targetStatus != types.StatusInProgress && h.executor != nil {
		wasTurn := task.ExecutionState.InFlight() || task.ExecutionState == types.ExecStatePaused
		_ = h.executor.StopTask(taskID)
		if wasTurn {
			task.ExecutionState = types.ExecStateIdle
			task.Output = ""
		}
	}
	if targetStatus == types.StatusDone {
		task.ExecutionState = types.ExecStateCompleted
		if h.executor != nil {
			h.executor.StopSandbox(taskID)
		}
		// Capture branch tip for post-commit diff comparison.
		if task.BranchTip == "" && task.Branch != "" {
			project, pErr := h.store.GetProject(projectID)
			if pErr == nil {
				c := git.Command("", "-C", project.Path, "rev-parse", task.Branch)
				if out, err := c.CombinedOutput(); err == nil {
					task.BranchTip = strings.TrimSpace(string(out))
				}
			}
		}
	} else if task.ExecutionState == types.ExecStateCompleted {
		// A task moved away from Done is idle again, so it can run.
		task.ExecutionState = types.ExecStateIdle
	}
	started := false
	// set when the start had nothing to run; the move must not cascade into children then
	awaitingUser := false
	if targetStatus == types.StatusInProgress && task.ExecutionState != types.ExecStateRunning {
		children, childErr := h.store.GetChildren(taskID)
		if childErr != nil {
			// An unreadable child list is not "no children". Starting here could run this
			// task next to its own subtasks, so the move stands and the auto-start does
			// not — a person starts it once the read works again.
			logging.For(logging.Startup).With(logging.TaskID, taskID).Infof("children unreadable — not auto-starting: %v", childErr)
		} else {
			out := h.startUnderSchedule(projectID, task, children)
			switch {
			case len(out.startedChildren) > 0:
				started = true
			case out.childStartErr != nil:
				// All subtask starts failed — the task stays in_progress, because a person
				// asked for this start; the error is recorded for visibility.
				task.ExecutionState = types.ExecStateIdle
				task.Output = out.childStartErr.Error()
			case out.selfStartErr != nil:
				logging.For(logging.Startup).With(logging.TaskID, taskID).Warnf("start failed: %v", out.selfStartErr)
				task.ExecutionState = types.ExecStateIdle
				task.Status = originalStatus
				task.Output = out.selfStartErr.Error()
			default:
				// Nothing failed: either this row's own turn started, or its children are
				// still finishing (review/failed) and it rests started-but-pending
				// (allowed Pending: waiting on the children).
				started = out.startedSelf
			}
		}
	}
	// Reload after a successful start so the final UpdateTask does not overwrite the
	// branch set by the start path. Re-apply the target status: starting a
	// subtask instead of this task leaves its row's status stale. Not when the start
	// found nothing to run and left the row in review — that is where it belongs.
	if started {
		reloaded, err := h.store.GetTask(projectID, taskID)
		if err == nil {
			if targetStatus == types.StatusInProgress && reloaded.Status == types.StatusReview {
				awaitingUser = true
			} else {
				reloaded.Status = targetStatus
			}
			task = reloaded
		}
	}
	if err := h.store.UpdateTask(task); err != nil {
		httputil.Fail(w, err, "update task", "task not found")
		return
	}

	// Use task.Status (actual final status) in case auto-start failed and reverted.
	// Skipped when nothing ran: dragging a parent whose children are all Done must not
	// pull those Done children into review.
	if !awaitingUser {
		h.moveAllDescendants(taskID, task.Status)
	}

	if task.ParentTaskID != "" && (targetStatus == types.StatusReview || targetStatus == types.StatusDone) {
		// A chain that did not continue is invisible on the board: the next sibling simply never starts.
		if err := h.executor.AutoStartNextSibling(projectID, taskID, task.ParentTaskID); err != nil {
			logging.For(logging.Startup).With(logging.TaskID, taskID).Warnf("next sibling not started: %v", err)
		}
	}

	h.refreshTaskPorts(task)
	h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
	httputil.JSONResponse(w, http.StatusOK, task)
}

// eachDescendant walks a row's descendants and saves every one mutate changed. reverse walks leaves
// first, the order a column move needs so a child is written before its parent. A row is broadcast to
// its own project's board: GetChildren selects by parent_task_id alone, so the row, not the request,
// names the board that has to repaint.
func (h *TaskHandler) eachDescendant(taskID string, reverse bool, mutate func(*types.Task) bool) {
	descendants, err := h.store.GetAllDescendants(taskID)
	if err != nil {
		logging.For(logging.Merge).Warnf("failed to get descendants of %s: %v", taskID, err)
		return
	}
	for n := range descendants {
		i := n
		if reverse {
			i = len(descendants) - 1 - n
		}
		d := &descendants[i]
		if !mutate(d) {
			continue
		}
		if err := h.store.UpdateTask(d); err != nil {
			logging.For(logging.Merge).Warnf("failed to update descendant %s: %v", d.ID, err)
		} else {
			h.boardStreamMgr.BroadcastTaskUpdated(d.ProjectID, d)
		}
	}
}

// moveAllDescendantsToInProgress recursively moves descendants to in_progress/idle.
func (h *TaskHandler) moveAllDescendantsToInProgress(taskID string) {
	h.eachDescendant(taskID, false, func(d *types.Task) bool {
		if d.Status == types.StatusBacklog || (d.Status == types.StatusInProgress && d.ExecutionState != types.ExecStateRunning && d.ExecutionState != types.ExecStateFailed) {
			d.Status = types.StatusInProgress
			d.ExecutionState = types.ExecStateIdle
			d.UpdatedAt = time.Now().UTC()
			return true
		}
		return false
	})
}

// moveAllDescendants recursively moves descendants to target status, leaves first.
func (h *TaskHandler) moveAllDescendants(taskID string, targetStatus types.Status) {
	h.eachDescendant(taskID, true, func(d *types.Task) bool {
		if d.ExecutionState.InFlight() {
			return false
		}
		// Moving to In Progress is a start: only backlog descendants join. Review
		// awaits a human, done work is complete, and in_progress tasks are managed
		// by the autostart chain — dragging them out would bypass the gates.
		if targetStatus == types.StatusInProgress && d.Status != types.StatusBacklog {
			return false
		}
		if d.Status == types.StatusInProgress && targetStatus != types.StatusInProgress && h.executor != nil {
			// StopTask's only error is the row read after the cancel, and this loop writes that row next.
			_ = h.executor.StopTask(d.ID)
		}
		d.Status = targetStatus
		d.UpdatedAt = time.Now().UTC()
		switch targetStatus {
		case types.StatusDone:
			d.ExecutionState = types.ExecStateCompleted
			if h.executor != nil {
				h.executor.StopSandbox(d.ID)
			}
		case types.StatusBacklog, types.StatusInProgress, types.StatusReview:
			if d.ExecutionState == types.ExecStateCompleted {
				d.ExecutionState = types.ExecStateIdle
			}
			// Keep existing state (failed, stopped, idle) if not overridden above
		}
		return true
	})
}

// unfinishedDescendants counts descendants not yet done.
func (h *TaskHandler) unfinishedDescendants(taskID string) int {
	descendants, err := h.store.GetAllDescendants(taskID)
	if err != nil {
		// An unreadable subtree is not an empty one: keep the parent.
		logging.For(logging.Managers).Warnf("descendants of %s unreadable: %v", taskID, err)
		return 1
	}
	n := 0
	for i := range descendants {
		if descendants[i].Status != types.StatusDone {
			n++
		}
	}
	return n
}

// checkAncestorInProgress reports whether any ancestor of the task is In Progress.
func (h *TaskHandler) checkAncestorInProgress(task *types.Task) error {
	visited := make(map[string]struct{})
	currentID := task.ParentTaskID
	for currentID != "" {
		if _, ok := visited[currentID]; ok {
			break // avoid infinite loop on circular references
		}
		visited[currentID] = struct{}{}
		ancestor, err := h.store.GetTaskByID(currentID)
		if err != nil {
			break // ancestor not found, stop walking
		}
		if ancestor.Status == types.StatusInProgress {
			return fmt.Errorf("cannot move to Backlog: parent task is In Progress")
		}
		currentID = ancestor.ParentTaskID
	}
	return nil
}

// propagateSubtasksAutoMerge recursively sets auto_merge on descendants.
func (h *TaskHandler) propagateSubtasksAutoMerge(taskID string, enabled bool) {
	h.eachDescendant(taskID, false, func(d *types.Task) bool {
		if d.AutoMerge == enabled {
			return false // already matches
		}
		d.AutoMerge = enabled
		types.EnforceAutoMergePrerequisite(d)
		d.UpdatedAt = time.Now().UTC()
		return true
	})
}

// HandleCommitPreviewStream streams commit message generation via SSE.
func (h *TaskHandler) HandleCommitPreviewStream(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	sse, ok := httputil.NewSSE(w)
	if !ok {
		httputil.JSONError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}
	task, err := h.store.GetTask(projectID, taskID)
	if err != nil {
		sse.EventJSON("error", map[string]string{"error": "task not found"})
		return
	}

	// Send metadata immediately (author + the branch the click hands the work to). A row that cannot be read
	// names nobody, so the dialog shows no author.
	var authorName, authorEmail string
	if project, err := h.store.GetProject(projectID); err == nil {
		authorName, authorEmail = gitAuthorOf(project)
	}
	publish := h.executor.PushesInsteadOfMerge(projectID, task)
	// Where the project publishes branches, the click hands over the task's own branch.
	mergeTarget := h.executor.ResolveMergeTarget(projectID, task)
	if publish {
		mergeTarget = task.Branch
	}
	sse.EventJSON("metadata", map[string]any{
		"author_name":  authorName,
		"author_email": authorEmail,
		"merge_target": mergeTarget,
		"publish":      publish,
	})

	h.executor.StreamCommitMessage(sse, taskID, task)
}

// handConflictToAgent handles merge conflicts by flagging the task and triggering the LLM.
func (h *TaskHandler) handConflictToAgent(w http.ResponseWriter, projectID, taskID string, task *types.Task) {
	if h.executor != nil {
		h.executor.ArmCommitAndDone(taskID)
	}
	// Already resolving a merge conflict: add no duplicate messages
	if task.ExecutionState == types.ExecStateRunning {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("already resolving merge conflict, skipping")
		h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
		httputil.JSONResponse(w, http.StatusOK, task)
		return
	}
	// The conflict is handed to the model as a user message.
	logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("merge conflict detected, triggering LLM resolution")

	worktreePath, _ := h.worktreeMgr.WorktreePath(taskID)
	conflictedFiles := exec.GetConflictedFiles(worktreePath)

	userContent, pErr := prompts.RenderMergeConflictPrompt(prompts.MergeConflictData{
		TaskBranch:      task.Branch,
		TargetBranch:    h.executor.ResolveMergeTarget(projectID, task),
		ReviewContext:   h.executor.ReviewContextFor(task),
		TaskTitle:       task.Title,
		TaskDescription: task.Prompt,
		ConflictedFiles: conflictedFiles,
	})
	if pErr != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("failed to render merge conflict prompt: %v", pErr)
		userContent = "Resolve the merge conflicts and complete the task"
	}

	// The executor loop's HasMergeConflict path handles the post-resolution
	// merge (stage resolved files, commit, pop stash, MergeBranch, mark done). A row that went unwritten
	// costs the transcript its explanation of the turn, not the turn itself, so the log is the report.
	if err := h.store.CreateTaskMessage(&types.TaskMessage{
		ID:        uuid.New().String(),
		TaskID:    taskID,
		ThreadID:  task.CurrentThreadID,
		Role:      "system",
		Content:   "Merge conflict detected during commit — resolving with agent",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("conflict notice row went unwritten: %v", err)
	}

	if err := h.store.CreateTaskMessage(&types.TaskMessage{
		ID:        uuid.New().String(),
		TaskID:    taskID,
		ThreadID:  task.CurrentThreadID,
		Role:      "user",
		Content:   userContent,
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("conflict prompt row went unwritten: %v", err)
	}

	// The board shows the row as In Progress while the resolver works; a write that failed leaves the
	// badge stale and the resolver running either way.
	task.Status = types.StatusInProgress
	task.UpdatedAt = time.Now()
	if err := h.store.UpdateTask(task); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("row did not move to In Progress: %v", err)
	}

	// Release commit lock BEFORE starting LLM (defer release handles this on return)
	if h.executor != nil {
		h.executor.ForwardUserMessage(projectID, taskID, stream.UserMessage{
			Content:   userContent,
			ModelName: task.ModelName,
			ServerURL: task.LlamaServerURL,
		})
	}

	h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
	httputil.JSONResponse(w, http.StatusOK, task)
}

// HandleCommitAndDone commits work, merges to origin, and marks task Done.
func (h *TaskHandler) HandleCommitAndDone(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	task, ok := resolveTaskWithWorktree(w, r, h.store, h.worktreeMgr)
	if !ok {
		return
	}

	var body struct {
		CommitMessage string `json:"commit_message"`
	}
	// A body that does not decode carries no message: the reader writes what it reached before it
	// fails, so a half-read one keeps its name out of the commit.
	if err := json.UnmarshalRead(io.LimitReader(r.Body, 1024*1024), &body); err != nil {
		body.CommitMessage = ""
	}

	// Serialize commit-and-done per project to prevent git race conditions
	h.boardStreamMgr.BroadcastCommitStatus(projectID, taskID, "queued")
	// A click made on a board card, in a second browser or replayed from the offline queue has no request
	// that finishes, so only this handler can free the project's commit slot.
	defer h.boardStreamMgr.BroadcastCommitStatus(projectID, taskID, "released")
	release := h.commitQueue.Acquire(projectID)
	defer release()
	h.boardStreamMgr.BroadcastCommitStatus(projectID, taskID, "processing")

	// Commit worktree changes, serialized against tool execution. The wait is announced because one that
	// lands behind a long tool call looks like a click that went nowhere, and it ends with the click: a
	// click that gave up commits nothing, and its defer releases the commit slot above.
	unlockWorktree, held := h.executor.LockWorktreeWatched(r.Context(), taskID, stream.LockWaitNoticeEvery,
		h.boardStreamMgr.LockWaitNotifier(projectID, taskID, "worktree"))
	if !held {
		httputil.Fail(w, r.Context().Err(), "commit and done", "task not found")
		return
	}
	// Released by hand below: the merge takes the project's merge lock, and the git-family order lets it go
	// only after this one.
	_, wtErr := h.worktreeMgr.GitRunInWorktreeOutput(taskID, "diff", "--stat")
	worktreeExists := wtErr == nil
	if !worktreeExists {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("worktree does not exist, skipping commit")
	}
	// A conflict left in the worktree is work the click asked for, not a reason to say no. It goes to
	// the resolver like any other; committing it instead would mean `git add`, which marks it resolved.
	var commitOut string
	var commitErr error
	// One project row read for this click: the commit below needs its identity, and the branch tip
	// further down needs its path. The identity comes from the row rather than being remembered,
	// because a person may have set it in Settings since this task started.
	project, projectErr := h.store.GetProject(projectID)
	var authorName, authorEmail string
	if projectErr == nil {
		authorName, authorEmail = project.GitAuthorName, project.GitAuthorEmail
	}
	if worktreeExists {
		if unmerged := h.worktreeMgr.StageIndexedFiles(taskID); len(unmerged) > 0 {
			unlockWorktree()
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("worktree has %d unmerged file(s) at commit: %s", len(unmerged), strings.Join(unmerged, ", "))
			if err := h.store.SetTaskMergeConflict(taskID, projectID, true); err != nil {
				httputil.Fail(w, err, "flag merge conflict", "task not found")
				return
			}
			conflicted, err := h.store.GetTask(projectID, taskID)
			if err != nil {
				httputil.Fail(w, err, "reload task", "task not found")
				return
			}
			h.handConflictToAgent(w, projectID, taskID, conflicted)
			return
		}
		commitMsg := body.CommitMessage
		if commitMsg == "" {
			commitMsg = h.executor.GenerateCommitMessage(r.Context(), task)
		}
		// --allow-empty is what lets a task whose work is already committed still reach Done.
		commitOut, commitErr = h.worktreeMgr.GitRunInWorktreeOutputAs(taskID,
			git.ProjectIdentity(authorName, authorEmail), "commit", "-m", commitMsg, "--allow-empty")
	}
	unlockWorktree()

	// A refused commit is not a no-op: merging on past it marks the task Done and deletes the
	// worktree holding the work.
	if commitErr != nil {
		// git's own words are the cause and stay the cause: errs.Operation answers the click with "commit
		// staged work failed" and logs this chain, so the cut here is what keeps commit output — paths, a
		// lock file's name — out of the browser.
		httputil.Fail(w, errs.Operation("commit staged work", fmt.Errorf("%s (%v)", strings.TrimSpace(commitOut), commitErr)), "commit staged work", "task not found")
		return
	}

	// The commit names the whole thread up to here, so the next message starts from the rows after it. A
	// missing boundary only costs a repeated message later, so it does not fail this click.
	if worktreeExists {
		committed := time.Now().UTC()
		if err := h.store.SetTaskCommittedAt(taskID, projectID, committed); err != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("commit boundary not recorded: %v", err)
		} else {
			task.CommittedAt = &committed
		}
	}

	if task.Branch != "" && projectErr == nil {
		c := git.Command("", "-C", project.Path, "rev-parse", task.Branch)
		if out, err := c.CombinedOutput(); err == nil {
			task.BranchTip = strings.TrimSpace(string(out))
		}
	}

	// A child task's branch needs its parent's branch to exist. ensureParentBranch normally makes it
	// at task start, so a subtask committed without being started is the case that finds it missing.
	if task.ParentTaskID != "" {
		parent, pErr := h.store.GetTaskByID(task.ParentTaskID)
		if pErr == nil && parent.Branch == "" {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("parent %s has no branch, creating it", task.ParentTaskID)
			if err := h.executor.EnsureParentBranch(projectID, parent); err != nil {
				logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("failed to ensure parent branch: %v", err)
			} else {
				reloaded, ok := h.reloadTask(w, projectID, taskID)
				if !ok {
					return
				}
				task = reloaded
			}
		}
	}

	// The click asked for commit + merge + done, and a landed merge delivered it — see MergedDelivered.
	if mergeErr := h.executor.MergeBranch(projectID, taskID, task); !exec.MergedDelivered(mergeErr) {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("merge failed: %v", exec.MergeCause(mergeErr))
		// Reload to check for merge conflict flag set by MergeBranch
		reloaded, ok := h.reloadTask(w, projectID, taskID)
		if !ok {
			return
		}
		task = reloaded
		if !task.HasMergeConflict {
			// Non-conflict merge failure (e.g., branch creation failed) — return error
			h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
			httputil.Fail(w, mergeErr, "merge branch", "task not found")
			return
		}
	}

	reloaded, ok := h.reloadTask(w, projectID, taskID)
	if !ok {
		return
	}
	task = reloaded
	if task.HasMergeConflict {
		h.handConflictToAgent(w, projectID, taskID, task)
		return
	}

	task.Status = types.StatusDone
	task.ExecutionState = types.ExecStateCompleted
	task.UpdatedAt = time.Now()
	if err := h.store.UpdateTask(task); err != nil {
		httputil.Fail(w, err, "update task", "task not found")
		return
	}

	if h.executor != nil {
		h.executor.StopSandbox(taskID)
	}

	if task.ParentTaskID != "" && h.executor != nil {
		// A chain that did not continue is invisible on the board: the next sibling simply never starts.
		if err := h.executor.AutoStartNextSibling(projectID, taskID, task.ParentTaskID); err != nil {
			logging.For(logging.Startup).With(logging.TaskID, taskID).Warnf("next sibling not started: %v", err)
		}
	}

	h.refreshTaskPorts(task)
	h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
	httputil.JSONResponse(w, http.StatusOK, task)
}

// taskTreeDeleter is the subtree deletion the task routes call.
type taskTreeDeleter interface {
	deleteTaskTrees(projectID string, taskIDs ...string)
}

// deleteTaskTrees is the one path that deletes a task: each row's whole subtree goes with it, the
// branches of every project its rows lived in are swept once for the batch, and every deleted row is
// broadcast.
func (h *TaskHandler) deleteTaskTrees(projectID string, taskIDs ...string) {
	projects := []string{projectID}
	for _, taskID := range taskIDs {
		// Read before anything is deleted: parent_task_id is ON DELETE SET NULL, so a descendant's row
		// goes only because cleanupSingleTask deletes it.
		descendants, _ := h.store.GetAllDescendants(taskID)
		h.broadcastTaskDeleted(projectID, taskID, descendants)
		h.cleanupTask(taskID, descendants)
		// A subtask may name a parent in another project, so its own project needs the sweep too.
		for _, d := range descendants {
			projects = append(projects, d.ProjectID)
		}
	}
	// Once per project the batch touched, not once per task: PruneOrphanedBranches scans the whole
	// project (three table reads plus a git run) and sees the branches the batch orphaned only once all
	// of its rows are gone.
	if len(taskIDs) > 0 && h.worktreeMgr != nil {
		slices.Sort(projects)
		for _, id := range slices.Compact(projects) {
			h.worktreeMgr.PruneOrphanedBranches(id)
		}
	}
	h.boardStreamMgr.Broadcast(projectID)
}

// broadcastTaskDeleted broadcasts task_deleted event for task and descendants.
func (h *TaskHandler) broadcastTaskDeleted(projectID, taskID string, descendants []types.Task) {
	for _, d := range descendants {
		h.boardStreamMgr.BroadcastTaskDeleted(projectID, d.ID)
	}
	h.boardStreamMgr.BroadcastTaskDeleted(projectID, taskID)
}

// cleanupTask tears down a task and its descendants.
func (h *TaskHandler) cleanupTask(taskID string, descendants []types.Task) {
	// Reverse of the depth-first order: subtasks before their parent.
	for i := len(descendants) - 1; i >= 0; i-- {
		h.cleanupSingleTask(&descendants[i])
	}
	task, err := h.store.GetTaskByID(taskID)
	if err != nil {
		// The row names the project and the branch, so an unreadable row cannot be torn down; what
		// needs no row still goes.
		h.stopTaskRun(taskID)
		logging.For(logging.Managers).With(logging.TaskID, taskID).Warnf("task delete: the row cannot be read, so its worktree and row stay: %v", err)
		return
	}
	h.cleanupSingleTask(task)
}

// stopTaskRun stops what a task runs and what it serves, none of which needs the row.
func (h *TaskHandler) stopTaskRun(taskID string) {
	// A development version loaded from this task is served from a copy under the extensions tree; the
	// task's own teardown is what removes it, so no served bytes outlive the task they came from.
	if h.devStagingPrune != nil {
		h.devStagingPrune(taskID)
	}
	if h.executor != nil {
		_ = h.executor.StopTask(taskID)
		h.executor.StopSandbox(taskID)
	}
	h.terminalMgr.RemoveSession(taskID)
}

// cleanupSingleTask tears down one task and deletes its row.
func (h *TaskHandler) cleanupSingleTask(task *types.Task) {
	taskID := task.ID
	h.stopTaskRun(taskID)
	if h.worktreeMgr != nil {
		// A rolled-back branch name still leaves a worktree and its registration, so nothing here asks
		// the branch column first (docs/git-operations.md → Removing a worktree).
		h.boardStreamMgr.UnwatchWorktree(taskID)
		if err := h.worktreeMgr.RemoveWorktree(task.ProjectID, taskID, task.Branch); err != nil {
			logging.For(logging.Managers).Warnf("task delete: worktree cleanup failed for %s: %v", taskID, err)
		}
		// Clean up fork thread branches (thread/<threadID>) before DB CASCADE deletes thread rows.
		threads, _ := h.store.GetThreadsByTask(taskID)
		for _, th := range threads {
			if th.GitBranch != "" {
				h.worktreeMgr.GitRunInProject(task.ProjectID, "branch", "-D", th.GitBranch)
			}
		}
	}
	// Drop the cached done-task diff snapshot (the FK cascade is a backstop).
	_ = h.store.DeleteTaskDiffSnapshot(taskID)
	if err := h.store.DeleteTask(task.ProjectID, taskID); err != nil {
		// The sweeps below belong to a task that exists, so a row that survived keeps its work.
		logging.For(logging.Managers).With(logging.TaskID, taskID).Warnf("task delete: the row survived: %v", err)
		return
	}
	// Clean up stash entries for all branches associated with this task.
	// A task may have stashes on its original branch (task/<taskID>), its current
	// branch (which may be a fork), and thread branches (thread/<threadID>).
	if h.worktreeMgr != nil {
		// Unpin this task's snapshots so git can reclaim their objects. These refs are MIKE's own
		// namespace; the stash sweep below still serves repos written before snapshots were refs.
		if n, err := h.worktreeMgr.DeleteTaskSnapshots(task.ProjectID, taskID); err != nil {
			logging.For(logging.Managers).Warnf("task delete: snapshot cleanup failed for %s: %v", taskID, err)
		} else if n > 0 {
			logging.For(logging.Managers).Infof("task delete: unpinned %d snapshot(s) for %s", n, taskID)
		}
		_ = h.worktreeMgr.DropStashEntriesForTask(task.ProjectID, taskID)
		// Also clean branch-labeled stashes (non-kanban stashes from agent operations).
		var branchesToClean []string
		originalBranch := fmt.Sprintf("task/%s", taskID)
		branchesToClean = append(branchesToClean, originalBranch)
		if task.Branch != "" && task.Branch != originalBranch {
			branchesToClean = append(branchesToClean, task.Branch)
		}
		for _, branch := range branchesToClean {
			_ = h.worktreeMgr.DropStashEntriesForBranch(task.ProjectID, branch)
		}
	}
}

// startTitleGeneration asks the model for a title in the background.
//
// The context is detached rather than the request's: the title belongs to the task, so the tab that
// posted the create must be able to close while the model is still thinking. The timeout is what keeps a
// provider that never answers from holding the goroutine.
func (h *TaskHandler) startTitleGeneration(projectID, taskID, prompt string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		// A handler can exist without an executor, as guarded everywhere else in this file.
		// finishTitleGeneration still has to run, or the task shows "title coming" forever.
		if h.executor == nil {
			logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("skipping: no executor configured")
			h.finishTitleGeneration(projectID, taskID)
			return
		}

		// Resolve the LLM config for title generation through the configured
		// Utility provider/model, falling back to the task's own values when
		// Utility is unset (same routing as commit messages, checkpoint labels,
		// and summarization).
		task, err := h.store.GetTask(projectID, taskID)
		if err != nil {
			logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("skipping: %v", err)
			h.finishTitleGeneration(projectID, taskID)
			return
		}
		serverURL, modelName := h.executor.ResolveUtilityTarget(task)
		if serverURL == "" || modelName == "" {
			logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("skipping: no LLM config on task")
			h.finishTitleGeneration(projectID, taskID)
			return
		}

		messages := []types.ChatMessage{
			{Role: "system", Content: "You are a title generator. Given a task description, generate a short, descriptive title (max 50 characters). Return only the title, nothing else. No quotes, no explanation."},
			{Role: "user", Content: prompt},
		}

		maxTokens := 50
		usage, title, err := h.executor.ChatCompletion(ctx, serverURL, modelName, messages, &exec.ChatCompletionOpts{MaxTokens: &maxTokens, ReasoningEffort: "off"})
		h.executor.PriceCall(taskID, serverURL, modelName, usage)
		if err != nil {
			logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("LLM call failed: %v", err)
			h.finishTitleGeneration(projectID, taskID)
			return
		}

		if title == "" {
			logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("empty title from LLM")
			h.finishTitleGeneration(projectID, taskID)
			return
		}

		// so it appears in project stats but not in the chat UI.
		if usage != nil {
			providerName := h.configStore.GetProviderIDByURL(serverURL)
			if err := h.store.CreateTaskMessage(&types.TaskMessage{
				ID:              uuid.New().String(),
				TaskID:          taskID,
				ThreadID:        task.CurrentThreadID,
				Role:            "title",
				Content:         title,
				ModelName:       modelName,
				ProviderName:    providerName,
				PromptTokens:    usage.PromptTokens,
				PredictedTokens: usage.CompletionTokens,
				CacheTokens:     usage.PromptTokensDetails.CachedTokens,
				PromptMs:        int(usage.PromptMs),
				PredictedMs:     int(usage.PredictedMs),
				CreatedAt:       time.Now().UTC(),
			}); err != nil {
				logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("failed to store usage message: %v", err)
			}
		}

		// Update only the title — a full-row UpdateTask would clobber
		// concurrent changes made since the row was read at creation time
		// (e.g. status: backlog → in_progress when the task was started
		// while the title call was still queued on the provider gate).
		if err := h.store.SetTaskTitle(projectID, taskID, title); err != nil {
			logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("update failed: %v", err)
			return
		}

		logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("title updated to: %q", title)
		if updated, err := h.store.GetTask(projectID, taskID); err == nil {
			h.boardStreamMgr.BroadcastTaskUpdated(projectID, updated)
		}
	}()
}

// finishTitleGeneration sets title_generating to false.
func (h *TaskHandler) finishTitleGeneration(projectID, taskID string) {
	task, err := h.store.GetTask(projectID, taskID)
	if err != nil {
		return
	}
	if !task.TitleGenerating {
		return // already finished
	}
	if err := h.store.ClearTitleGenerating(projectID, taskID); err != nil {
		logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("finish update failed: %v", err)
		return
	}
	if updated, err := h.store.GetTask(projectID, taskID); err == nil {
		h.boardStreamMgr.BroadcastTaskUpdated(projectID, updated)
	}
}

// HandleInit initializes worktree and branch for a task.
func (h *TaskHandler) HandleInit(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	if _, ok := resolveTask(w, r, h.store); !ok {
		return
	}
	task, err := h.executor.InitTask(projectID, taskID)
	if err != nil {
		httputil.Fail(w, err, "initialize task", "task not found")
		return
	}
	logging.For(logging.Startup).With(logging.TaskID, taskID).Infof("worktree ready")
	// The board needs worktree existence to know the terminal is available.
	if h.worktreeMgr != nil && h.configStore != nil {
		enrichTaskWorktree(task, h.configStore.WorkspaceDir())
	}
	h.refreshTaskPorts(task)
	h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
	httputil.JSONResponse(w, http.StatusOK, task)
}

// HandleStart starts a task and what the schedule picks under it.
func (h *TaskHandler) HandleStart(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	task, ok := resolveTask(w, r, h.store)
	if !ok {
		return
	}

	children, err := h.store.GetChildren(taskID)
	if err != nil {
		httputil.Fail(w, err, "list subtasks", "task not found")
		return
	}
	// User explicitly started this task: it goes to In Progress (started-but-pending) before
	// anything under it runs, so the board shows the row the click named.
	if len(children) > 0 && task.Status == types.StatusBacklog {
		task.ExecutionState = types.ExecStateIdle
		if !h.markRowInProgress(w, projectID, task) {
			return
		}
	}

	out := h.startUnderSchedule(projectID, task, children)
	h.respondScheduleOutcome(w, projectID, taskID, out, "start task")
}

// HandleStop pauses a task and its descendants.
func (h *TaskHandler) HandleStop(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")

	if err := h.executor.PauseTaskAndDescendants(taskID); err != nil {
		// The store's missing-row error is the 404; a database fault answers 500.
		httputil.Fail(w, err, "stop task", "task not found")
		return
	}

	h.respondWithTask(w, projectID, taskID)
}

// HandlePrioritize moves a queued task to the front of the provider queue it waits in.
func (h *TaskHandler) HandlePrioritize(w http.ResponseWriter, r *http.Request) {
	taskID := r.PathValue("taskID")
	if _, ok := resolveTask(w, r, h.store); !ok {
		return
	}
	httputil.JSONResponse(w, http.StatusOK, map[string]any{"promoted": h.executor.PrioritizeQueuedTask(taskID)})
}

// HandleDismissMemoryAlert records that a person dismissed the task's memory alert.
func (h *TaskHandler) HandleDismissMemoryAlert(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	// Decode before touching a task. A missing number would under-cover the alert, so all three are required.
	var raw fieldsPresent
	if !httputil.DecodeJSON(w, r, &raw) {
		return
	}
	var ack types.MemoryAlertAck
	for _, f := range []struct {
		key    string
		target *int64
	}{{"peak_mb", &ack.PeakMB}, {"oom_kills", &ack.OOMKills}, {"limit_mb", &ack.LimitMB}} {
		sent, err := raw.decode(f.key, f.target)
		switch {
		case err != nil:
			httputil.JSONError(w, http.StatusBadRequest, err.Error())
			return
		case !sent:
			httputil.JSONError(w, http.StatusBadRequest, f.key+" is required")
			return
		case *f.target < 0:
			httputil.JSONError(w, http.StatusBadRequest, f.key+" must not be negative")
			return
		}
	}
	task, ok := resolveTask(w, r, h.store)
	if !ok {
		return
	}
	if err := h.store.DismissTaskMemoryAlert(taskID, ack.PeakMB, ack.OOMKills, ack.LimitMB); err != nil {
		httputil.Fail(w, err, "dismiss memory alert", "task not found")
		return
	}
	task.MemoryAlertAck = &ack
	h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
	httputil.JSONResponse(w, http.StatusOK, task)
}

// startOutcome is what startUnderSchedule decided, so each entry point renders its own answer.
type startOutcome struct {
	// startedChildren are the descendants that started, deepest last; startedSelf is this row's own
	// turn running. No fault and neither set means the row rests on children still finishing, which
	// is a state, not a failure.
	startedChildren []string
	startedSelf     bool
	// A descendant that would not start and this row's own turn that would not start are two
	// faults, because the routes answer them with different sentences.
	childStartErr error
	selfStartErr  error
}

// startUnderSchedule starts what the schedule picks under a row: the descendants that are ready to
// run, or the row's own turn once nothing under it is left to run. Starting a row, retrying it and
// dragging it to In Progress all ask for this one thing, so the choice has one home; what each of
// them answers, and what a fault costs the row, stays with the entry point. The caller reads the
// child list, because it decides what an unreadable one means before anything starts.
//
// A row with a parent starts through StartSubtask, the starter that takes the parent's model config
// with it: a child written by plan-mode decomposition arrives without one, so which route the click
// arrived through would decide whether the row can run at all. backend/api/task_test.go holds that.
func (h *TaskHandler) startUnderSchedule(projectID string, task *types.Task, children []types.Task) startOutcome {
	var out startOutcome
	if len(children) > 0 {
		// The work is in these children, so they go first and this row waits for them.
		h.moveAllDescendantsToInProgress(task.ID)
		started, err := h.executor.StartReadySubtasks(projectID, task.ID)
		if len(started) > 0 {
			logging.For(logging.Startup).With(logging.TaskID, task.ID).Infof("started %d subtask(s): %v", len(started), started)
			out.startedChildren = started
			return out
		}
		if err != nil {
			out.childStartErr = err
			return out
		}
		if !exec.ChildrenAllDone(children) {
			return out
		}
	}

	var err error
	if task.ParentTaskID != "" {
		err = h.executor.StartSubtask(projectID, task.ID, false)
	} else {
		err = h.executor.StartTask(projectID, task.ID, false)
	}
	if err != nil {
		out.selfStartErr = err
		return out
	}
	out.startedSelf = true
	logging.For(logging.Startup).With(logging.TaskID, task.ID).Infof("started")
	return out
}

// HandleStartSubtask starts a subtask: the descendants the schedule picks under it run first, and
// the row starts its own turn once nothing under it is left to run.
func (h *TaskHandler) HandleStartSubtask(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	task, ok := resolveTask(w, r, h.store)
	if !ok {
		return
	}
	if task.Status == types.StatusBacklog {
		task.ExecutionState = types.ExecStateIdle
	}
	if !h.markRowInProgress(w, projectID, task) {
		return
	}

	children, err := h.store.GetChildren(taskID)
	if err != nil {
		httputil.Fail(w, err, "list subtasks", "task not found")
		return
	}
	out := h.startUnderSchedule(projectID, task, children)
	h.respondScheduleOutcome(w, projectID, taskID, out, "start subtask")
}

// respondScheduleOutcome answers a startUnderSchedule result: the child it started, the refusal that
// stopped a start, or the row resting on children still finishing. `operation` names the clicked row in
// the error sentence, because the row that failed to start is the one a person clicked.
func (h *TaskHandler) respondScheduleOutcome(w http.ResponseWriter, projectID, taskID string, out startOutcome, operation string) {
	if len(out.startedChildren) > 0 {
		h.respondWithTask(w, projectID, out.startedChildren[len(out.startedChildren)-1])
		return
	}
	if out.childStartErr != nil {
		// Both handlers land here on a child's failed start, so both name a subtask.
		httputil.Fail(w, out.childStartErr, "start subtask", "subtask not found")
		return
	}
	if out.selfStartErr != nil {
		// Already-running arrives as errs.ErrConflict and answers 409 with its own sentence;
		// a genuine fault answers 500 without echoing its text.
		httputil.Fail(w, out.selfStartErr, operation, "task not found")
		return
	}
	// Nothing started and nothing failed: the row rests on children that are still finishing.
	h.respondWithTask(w, projectID, taskID)
}

// markRowInProgress writes the clicked row as started-but-pending and tells the board. Which rows
// qualify stays with the route (AGENTS.md → Subtasks).
func (h *TaskHandler) markRowInProgress(w http.ResponseWriter, projectID string, task *types.Task) bool {
	task.Status = types.StatusInProgress
	task.UpdatedAt = time.Now().UTC()
	if err := h.store.UpdateTask(task); err != nil {
		httputil.Fail(w, err, "update task", "task not found")
		return false
	}
	h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
	return true
}

// reloadTask reads the row again after an operation that may have rewritten it. The row can be gone — a
// task deleted in another tab while the request ran — so the read and its refusal are one function: a
// caller that ignored the error and dereferenced the result answered 500 with a nil dereference.
func (h *TaskHandler) reloadTask(w http.ResponseWriter, projectID, taskID string) (*types.Task, bool) {
	task, err := h.store.GetTask(projectID, taskID)
	if err != nil {
		httputil.Fail(w, err, "reload task", "task not found")
		return nil, false
	}
	return task, true
}

// respondWithTask reloads the row and answers with it: dev ports refreshed, the board told, the JSON
// written. A click that changed a task ends here rather than answering from the copy it started with,
// because the executor writes the same row while the request is in flight.
func (h *TaskHandler) respondWithTask(w http.ResponseWriter, projectID, taskID string) {
	task, ok := h.reloadTask(w, projectID, taskID)
	if !ok {
		return
	}
	h.refreshTaskPorts(task)
	h.boardStreamMgr.BroadcastTaskUpdated(projectID, task)
	httputil.JSONResponse(w, http.StatusOK, task)
}

func autoGenerateTitle(prompt string) string {
	return types.ClipMark(types.FirstLine(prompt), 77, "...")
}

func isShortTitle(prompt string) bool {
	line := types.FirstLine(prompt)
	if line == "" {
		return false
	}
	return len(strings.Fields(line)) <= 5
}
