package server

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"mike/backend/exec"
	"mike/backend/git"
	"mike/backend/httputil"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/types"
	"mike/pkg/logging"
	"mike/pkg/subproc"
)

func (s *Server) handleThreads(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	switch r.Method {
	case http.MethodGet:
		if _, ok := s.taskInPath(w, projectID, taskID); !ok {
			return
		}
		threads, err := s.store.ThreadsByTask(taskID)
		if err != nil {
			Fail(w, err, "get threads", "task not found")
			return
		}
		JSONResponse(w, http.StatusOK, threads)
	case http.MethodDelete:
		s.handleThreadDelete(w, r, projectID, taskID)
	default:
		httputil.MethodNotAllowed(w)
	}
}

// releaseThreadSnapshots unpins the worktree state a thread owns: its handoff snapshot plus the checkpoint
// each of its messages captured. Call it before deleting the thread — the message ids are what name those
// snapshots. It is safe for threads forked from this one, because a fork re-pins what it inherited under
// its own message ids (see `CopyMessagesToThread()`).
func (s *Server) releaseThreadSnapshots(taskID, threadID string) {
	wm := s.executor.WorktreeMgr()
	var ids []string
	if msgs, err := s.store.TaskMessages(taskID, threadID); err == nil {
		for i := range msgs {
			if msgs[i].GitCommitHash != "" {
				ids = append(ids, msgs[i].ID)
			}
		}
	} else {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("thread=%s could not list its messages: %v", threadID, err)
	}
	s.releaseMessageSnapshots(taskID, ids)
	if err := wm.DeleteThreadSnapshot(taskID, threadID); err != nil && !errors.Is(err, git.ErrWorktreeNotFound) {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("thread=%s could not release its handoff snapshot: %v", threadID, err)
	}
}

// releaseMessageSnapshots unpins the snapshots the given messages captured. Call it with ids whose rows
// are deleted: an unnamed snapshot is a copy of the worktree that git can never reclaim.
func (s *Server) releaseMessageSnapshots(taskID string, messageIDs []string) {
	if len(messageIDs) == 0 {
		return
	}
	if err := s.executor.WorktreeMgr().UnpinMessageSnapshots(taskID, messageIDs); err != nil && !errors.Is(err, git.ErrWorktreeNotFound) {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("could not release %d checkpoint snapshot(s): %v", len(messageIDs), err)
	}
}

func (s *Server) handleThreadDelete(w http.ResponseWriter, r *http.Request, projectID, taskID string) {
	var req struct {
		ThreadID string `json:"thread_id"`
	}
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	if req.ThreadID == "" {
		JSONError(w, http.StatusBadRequest, "thread_id required")
		return
	}
	task, ok := s.taskInPath(w, projectID, taskID)
	if !ok {
		return
	}
	// The thread a task is on cannot be deleted when it is the only one.
	if task.CurrentThreadID == req.ThreadID {
		threads, _ := s.store.ThreadsByTask(taskID)
		if len(threads) <= 1 {
			JSONError(w, http.StatusBadRequest, "cannot delete the last thread")
			return
		}
	}

	// Delete may checkout a replacement branch and reset the worktree.
	unlockDelete, ok := s.lockWorktreeWatched(r.Context(), projectID, taskID)
	if !ok {
		return // The person went away while the worktree was busy, and nothing was deleted.
	}
	defer unlockDelete()

	task, ok = s.taskInPath(w, projectID, taskID)
	if !ok {
		return
	}

	// Release the thread's saved worktree state while its rows still exist to name it.
	s.releaseThreadSnapshots(taskID, req.ThreadID)

	// One store call: the messages and the thread row go together, and the deleted row names the branch
	// to remove afterwards.
	deletedThread, err := s.store.DeleteThreadWithMessages(req.ThreadID)
	if err != nil {
		Fail(w, err, "delete thread", "thread not found")
		return
	}
	deletedBranch := ""
	if deletedThread != nil {
		deletedBranch = deletedThread.GitBranch
	}
	if task.CurrentThreadID == req.ThreadID {
		remaining, _ := s.store.ThreadsByTask(taskID)
		if len(remaining) > 0 {
			targetThread, _ := s.store.Thread(remaining[0].ID)
			branch := s.checkoutThreadBranch(projectID, taskID, task, targetThread)
			if err := s.applyThreadSwitch(task, remaining[0].ID, branch); err != nil {
				httputil.Fault(w, "switch active thread", err)
				return
			}
			lastCommit := s.getLastCommitHashInThread(remaining[0].ID)
			s.resetWorktreeToCommit(taskID, lastCommit)
			s.broadcastTaskDiff(taskID)
			s.deleteThreadBranch(taskID, deletedBranch)
		}
	} else if deletedBranch != "" {
		// The thread was not active; only its own branch is removed.
		s.deleteThreadBranch(taskID, deletedBranch)
	}
	task, _ = s.store.Task(projectID, taskID)
	if task != nil {
		s.appStreamMgr.BroadcastTaskUpdated(projectID, task)
	}
	JSONResponse(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleThreadSwitch(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	var req struct {
		ThreadID string `json:"thread_id"`
	}
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	if req.ThreadID == "" {
		JSONError(w, http.StatusBadRequest, "thread_id required")
		return
	}
	if _, ok := s.taskInPath(w, projectID, taskID); !ok {
		return
	}
	thread, err := s.store.Thread(req.ThreadID)
	if err != nil || thread.TaskID != taskID {
		JSONError(w, http.StatusBadRequest, "thread not found")
		return
	}

	task, ok := s.taskInPath(w, projectID, taskID)
	if !ok {
		return
	}

	// A switch to the thread already active (a page load with a thread URL) leaves the worktree alone: its
	// content is already there, and a checkout or stash would wipe uncommitted work. The diff is refreshed
	// and nothing is stopped: opening a page must not be able to pause a run.
	if task.CurrentThreadID == req.ThreadID {
		s.appStreamMgr.BroadcastTaskUpdated(projectID, task)
		s.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeThreadSwitch, Data: map[string]string{"thread_id": req.ThreadID, "task_id": taskID}})
		s.broadcastTaskDiff(taskID)
		JSONResponse(w, http.StatusOK, thread)
		return
	}

	// Switch stashes the outgoing thread's work, then checks out the target's branch. The run is stopped first,
	// and the task comes back as the lock found it.
	quieted, wasRunning, unlockWorktree := s.quietWorktree(r.Context(), w, projectID, taskID)
	if quieted == nil {
		return
	}
	task = quieted
	defer unlockWorktree()

	// Stopping is real, so a refusal that follows has to say so rather than leave the UI showing a running task.
	if wasRunning {
		task.ExecutionState = types.ExecStateIdle
		task.Output = ""
	}
	// Save the current thread's worktree state, then move to the target thread's branch and restore its
	// own state there.
	if task.Branch != "" {
		oldThreadID := task.CurrentThreadID
		if oldThreadID != "" && oldThreadID != req.ThreadID {
			oldThread, _ := s.store.Thread(oldThreadID)
			oldBranch := oldThread.GitBranch
			if oldBranch == "" {
				oldBranch = task.Branch
			}
			// The checkout moves the worktree to the branch whose state is about to be saved; a refusal
			// is named here because the stash below then captures this branch instead.
			s.runInWorktreeOrLog(taskID, "checkout", oldBranch)
			// Save the worktree as it is so switching back can restore it — and if it cannot be saved,
			// leave both threads exactly as they are.
			stashHash, err := s.stashWorktreeState(r.Context(), projectID, taskID, oldThreadID, git.StashMessageForSwitch(taskID))
			if err != nil {
				s.refuseUnsavedWork(w, projectID, task, "switched", err, wasRunning)
				return
			}
			if stashHash != "" {
				// A lost hash is a worktree state nobody can restore, so it is said out loud.
				if err := s.store.UpdateThreadWorktreeStashHash(oldThreadID, stashHash); err != nil {
					logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("thread=%s saved %.12s but the row did not record it: %v", oldThreadID, stashHash, err)
				}
			}
		}
		// Check out the thread's branch — resolving it for Main, whose branch is slug-named for a
		// titled task — and clean the worktree. The next step discards the working state either way, so
		// there is nothing to protect by checking out unforced.
		if branch := s.checkoutThreadBranch(projectID, taskID, task, thread); branch != "" {
			task.Branch = branch
		}
		// A thread's saved worktree snapshot is its working state; without one the branch HEAD is all
		// there is (do not reset to the base commit — that would discard committed fork work).
		if thread.WorktreeStashHash != "" {
			if err := s.executor.WorktreeMgr().ResetWorktreeTo(taskID, thread.WorktreeStashHash); err != nil {
				logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("thread=%s could not restore its saved worktree (%.12s): %v", req.ThreadID, thread.WorktreeStashHash, err)
			}
		} else if last := s.getLastCommitHashInThread(req.ThreadID); last != "" && s.executor.WorktreeMgr().IsHeadAncestor(taskID, last) {
			// Uncommitted work not yet on the branch, still sitting on top of HEAD.
			s.resetWorktreeToCommit(taskID, last)
		}
	}
	if err := s.store.SetActiveThread(req.ThreadID); err != nil {
		Fail(w, err, "set active thread", "thread not found")
		return
	}
	task.CurrentThreadID = req.ThreadID
	task.UpdatedAt = time.Now().UTC()
	if err := s.store.UpdateTask(task); err != nil {
		Fail(w, err, "update task", "task not found")
		return
	}
	// The board's copy needs the new currentThreadID before the diff loads.
	s.appStreamMgr.BroadcastTaskUpdated(projectID, task)
	s.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeThreadSwitch, Data: map[string]string{"thread_id": req.ThreadID, "task_id": taskID}})
	// The fresh diff makes the Changes panel show the new thread's branch.
	s.broadcastTaskDiff(taskID)
	JSONResponse(w, http.StatusOK, thread)
}

func (s *Server) handleThreadFork(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	taskID := r.PathValue("taskID")
	var req struct {
		FromThreadID  string          `json:"from_thread_id"`
		FromMessageID string          `json:"from_message_id"`
		NewContent    string          `json:"new_content"`
		Attachments   *jsontext.Value `json:"attachments"`
		ClientToken   string          `json:"client_token"`
	}
	// A message body: the forked question arrives with its pictures.
	if !httputil.DecodeMessageJSON(w, r, &req) {
		return
	}
	if req.FromThreadID == "" || req.FromMessageID == "" {
		JSONError(w, http.StatusBadRequest, "from_thread_id and from_message_id required")
		return
	}
	// Judged with the other refusals: a refused fork must not have touched the worktree.
	var tray *string
	if req.Attachments != nil {
		written, err := readTray(*req.Attachments)
		if err != nil {
			JSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		tray = &written
	}
	if _, ok := s.taskInPath(w, projectID, taskID); !ok {
		return
	}
	sourceThread, err := s.store.Thread(req.FromThreadID)
	if err != nil || sourceThread.TaskID != taskID {
		JSONError(w, http.StatusBadRequest, "source thread not found")
		return
	}
	// The fork point must be a row of the thread it is named against: the copy cuts the conversation at
	// that row's entry. Asked before anything is stopped or moved, because a fork rewinds the shared
	// worktree and a refused one must have changed nothing.
	forkPoint, err := s.store.TaskMessageByID(req.FromMessageID)
	switch {
	case err != nil && !errors.Is(err, store.ErrMessageNotFound):
		Fail(w, err, "read fork point", "fork point not found")
		return
	case err != nil || forkPoint.ThreadID != req.FromThreadID:
		JSONError(w, http.StatusBadRequest, "from_message_id is not a message of from_thread_id")
		return
	}
	// Asked before anything is stopped or moved: a replay of a lost fork would rewind the shared worktree again.
	if existing, claimed := s.store.ClaimedWrite(req.ClientToken, taskID); claimed {
		claimedThread, err := s.store.Thread(existing)
		if err != nil {
			Fail(w, err, "get forked thread", "thread not found")
			return
		}
		JSONResponse(w, http.StatusCreated, claimedThread)
		return
	}

	// If new_content is provided, stop the current executor so the next run loads the forked context
	// instead of the stale original thread. Asked outside the worktree lock below: a stop waits for the run
	// to finish writing.
	if req.NewContent != "" {
		// A stop whose row read failed has still cancelled the run, which is what this asks for.
		_ = s.executor.StopTask(taskID)
	}

	unlockFork, ok := s.lockWorktreeWatched(r.Context(), projectID, taskID)
	if !ok {
		return // Nothing was forked, and the stop above left no work of its own behind.
	}
	defer unlockFork()

	task, ok := s.taskInPath(w, projectID, taskID)
	if !ok {
		return
	}

	// A fork's git branch is named by the thread ID, so the ID is minted before the row exists.
	newThreadID := s.store.NewThreadID()
	newBranchName := fmt.Sprintf("thread/%s", newThreadID)
	// The file state at the checkpoint is the last commit before the checkpoint message: the state before
	// its tool calls ran, so the fork starts from committed work only.
	checkpointCommit, _ := s.store.LastCommitHashBeforeMessage(req.FromMessageID, req.FromThreadID)
	branchPoint := checkpointCommit
	if branchPoint == "" {
		branchPoint = task.BaseRef
	}
	// The worktree belongs to the active thread, so its state is saved under CurrentThreadID and not
	// FromThreadID: a fork taken from an inactive thread must not overwrite the stash that thread already
	// holds.
	if task.Branch != "" {
		s.runInWorktreeOrLog(taskID, "checkout", task.Branch)
		// Save the worktree as it is: this thread's in-flight work has to survive the rewind below, and
		// switching back has to be able to put it back. If it cannot be saved, the fork does not happen.
		stashHash, err := s.stashWorktreeState(r.Context(), projectID, taskID, task.CurrentThreadID, git.StashMessageForFork(taskID))
		if err != nil {
			s.refuseUnsavedWork(w, projectID, task, "forked", err, false)
			return
		}
		if stashHash != "" {
			if err := s.store.UpdateThreadWorktreeStashHash(task.CurrentThreadID, stashHash); err != nil {
				logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("thread=%s saved %.12s but the row did not record it: %v", task.CurrentThreadID, stashHash, err)
			}
		}
		s.runInWorktreeOrLog(taskID, "branch", newBranchName, branchPoint)
		s.runInWorktreeOrLog(taskID, "checkout", newBranchName)
		task.Branch = newBranchName
		if branchPoint != "" {
			if err := s.executor.WorktreeMgr().ResetWorktreeTo(taskID, branchPoint); err != nil {
				logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("could not rewind the worktree to %.12s: %v", branchPoint, err)
			}
		} else {
			// No checkpoint: reset to the base ref, the task's initial state.
			baseRef := task.BaseRef
			if baseRef == "" {
				baseRef = "master"
			}
			// The rewind discards the working state either way, so a step that refused says so and the
			// other one still runs.
			s.runInWorktreeOrLog(taskID, "reset", "--hard", baseRef)
			s.runInWorktreeOrLog(taskID, "clean", "-fd")
		}
	}
	now := time.Now().UTC()
	newThread := &types.TaskThread{
		ID:                    newThreadID,
		TaskID:                taskID,
		ParentThreadID:        req.FromThreadID,
		Name:                  "",
		IsActive:              true,
		GitBranch:             newBranchName,
		CheckpointMessageID:   req.FromMessageID,
		CheckpointMessageTime: &forkPoint.CreatedAt,
		CheckpointCommitHash:  branchPoint,
		CreatedAt:             now,
	}
	// Name the thread from the question it opens, otherwise count the forks.
	if req.NewContent != "" {
		newThread.Name = threadNameFromQuestion(req.NewContent)
	} else {
		threads, _ := s.store.ThreadsByTask(taskID)
		newThread.Name = fmt.Sprintf("Fork #%d", len(threads)+1)
	}
	if err := s.store.CreateThread(newThread); err != nil {
		Fail(w, err, "create thread", "task not found")
		return
	}
	if err := s.store.ClaimWrite(req.ClientToken, projectID, taskID, store.ClaimForkThread, newThreadID); err != nil {
		logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("fork went unclaimed: %v", err)
	}
	// Copy the parent conversation into the fork: whole entries up to the fork point, payloads and all.
	inherited, err := s.store.CopyMessagesToThread(req.FromThreadID, newThreadID, req.FromMessageID)
	if err != nil {
		Fail(w, err, "copy thread messages", "thread not found")
		return
	}
	// Re-pin every snapshot the fork inherited under the fork's own rows. The rows name these hashes,
	// and the only ref keeping them reachable belongs to the parent thread — deleting the
	// parent and the fork's checkpoints become prunable, which is a restore failing much later against
	// a conversation that still claims the state exists. Best-effort: the parent's ref still pins the
	// same objects, so a failed re-pin costs durability against a future deletion, not correctness now.
	for _, cp := range inherited {
		if pinErr := s.executor.WorktreeMgr().PinTaskSnapshot(taskID, cp.MessageID, cp.CommitHash); pinErr != nil {
			logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("could not pin inherited snapshot %.12s for message %s: %v", cp.CommitHash, cp.MessageID, pinErr)
		}
	}
	// The copied checkpoint row becomes the edited question: the fork's last user row takes the new text and
	// the new tray. The tray travels in the same step because the send that follows is a regenerate, which
	// finds the row it stands for by comparing the question's text and its pictures.
	if req.NewContent != "" {
		if copiedMsgID, err := s.store.LastUserMessageInThread(newThreadID); err == nil && copiedMsgID != "" {
			content := req.NewContent
			// The fork still opens; only the question keeps its old text, and that is what the row says.
			if err := s.store.EditTaskMessage(copiedMsgID, &content, tray); err != nil {
				logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("forked question %s kept its old text: %v", copiedMsgID, err)
			}
		}
	}
	if err := s.store.SetActiveThread(newThreadID); err != nil {
		Fail(w, err, "set active thread", "thread not found")
		return
	}
	task.CurrentThreadID = newThreadID
	task.UpdatedAt = now
	if err := s.store.UpdateTask(task); err != nil {
		Fail(w, err, "update task", "task not found")
		return
	}
	s.appStreamMgr.BroadcastTaskUpdated(projectID, task)
	s.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeThreadSwitch, Data: map[string]string{"thread_id": newThreadID, "task_id": taskID}})
	// The fresh diff makes the Changes panel show the forked branch.
	s.broadcastTaskDiff(taskID)
	s.generateCheckpointLabelForFork(taskID, projectID, req.FromMessageID)
	JSONResponse(w, http.StatusCreated, newThread)
}

// threadNameFromQuestion labels a fork with the question it opens. It asks no provider: the click waits
// on the fork's response, and its own turn needs the next provider slot.
func threadNameFromQuestion(content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return "Fork"
	}
	return types.Clip(trimmed, 35)
}

// checkoutThreadBranch checks out the branch a thread's work lives on and returns the branch it landed on
// ("" if it could not). A thread with no git_branch is Main, whose branch still exists (slug-named for a
// titled task), so it is resolved rather than skipped: skipping it left the worktree on the branch the
// caller was about to delete, and git will not delete a checked-out branch.
func (s *Server) checkoutThreadBranch(projectID, taskID string, task *types.Task, targetThread *types.TaskThread) string {
	if targetThread == nil {
		return ""
	}
	branch := targetThread.GitBranch
	if branch == "" {
		if task == nil {
			return ""
		}
		branch = s.executor.WorktreeMgr().ResolveMainBranch(projectID, task, fmt.Sprintf("task/%s", taskID))
	}
	// Forced: the worktree holds the state of the thread being deleted, and a restored checkpoint counts
	// as uncommitted changes, which is what makes a plain checkout refuse. Callers restore the surviving
	// thread's own checkpoint straight after this.
	out, err := s.executor.WorktreeMgr().GitRunInWorktreeOutput(taskID, "checkout", "-f", branch)
	if err != nil {
		// git's own words, because "exit status 1" says nothing about a refused checkout.
		logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("could not check out %s: %v: %s", branch, err, subproc.Summarize([]byte(out), subproc.AnswerMax))
		return ""
	}
	_, _ = s.executor.WorktreeMgr().GitRunInWorktreeOutput(taskID, "clean", "-fd")
	return branch
}

// applyThreadSwitch moves a task onto one of its own threads and records the branch its worktree landed
// on. The branch comes from checkoutThreadBranch, which runs first. A branch the row cannot hold leaves the
// worktree checked out on it, which recoverMissingBranch() repairs, so a refused write is reported and the
// switch stands.
func (s *Server) applyThreadSwitch(task *types.Task, threadID, branch string) error {
	if err := s.store.SwitchActiveThread(task, threadID); err != nil {
		return err
	}
	if branch == "" || task.Branch == branch {
		return nil
	}
	task.Branch = branch
	if err := s.store.SetTaskBranch(task.ID, task.ProjectID, branch); err != nil {
		logging.For(logging.Thread).With(logging.TaskID, task.ID).Warnf("thread=%s could not record its branch %s: %v", threadID, branch, err)
	}
	return nil
}

// deleteThreadBranch deletes a thread's git branch.
func (s *Server) deleteThreadBranch(taskID string, branchName string) {
	if branchName == "" {
		return
	}
	// A failure here is a branch that outlived its thread, so it must not be dropped silently.
	out, err := s.executor.WorktreeMgr().GitRunInWorktreeOutput(taskID, "branch", "-D", branchName)
	if err != nil {
		logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("could not delete branch %s: %v: %s", branchName, err, subproc.Summarize([]byte(out), subproc.AnswerMax))
	}
}

// stashWorktreeState saves the worktree's changes for threadID. A clean worktree returns "" with no
// error: nothing to save. An abandoned wait returns `ctx.Err()` and stashes nothing.
func (s *Server) stashWorktreeState(ctx context.Context, projectID, taskID, threadID, label string) (string, error) {
	wm := s.executor.WorktreeMgr()
	// The status is read here rather than through a yes/no helper: a worktree this cannot read must
	// never answer "clean", and an unreadable worktree is exactly what a caller must not overwrite.
	status, err := wm.GitStatus(taskID)
	if err != nil {
		return "", fmt.Errorf("read the worktree state: %w", err)
	}
	if strings.TrimSpace(status) == "" {
		return "", nil
	}
	worktreePath, err := wm.WorktreePath(taskID)
	if err != nil {
		return "", err
	}
	// A thread switch stashes the worktree, so it queues behind every other stash in the project.
	unlockStash, ok := wm.LockProjectStashWatched(ctx, projectID, stream.LockWaitNoticeEvery,
		s.appStreamMgr.LockWaitNotifier(projectID, taskID, "stash"))
	if !ok {
		return "", ctx.Err()
	}
	defer unlockStash()

	stashHash, err := wm.PushStash(worktreePath, label)
	if errors.Is(err, git.ErrNothingToStash) {
		// Whatever made the worktree dirty has gone in the meantime; git found nothing to take.
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if pinErr := wm.PinSnapshot(worktreePath, git.SnapshotRef(taskID, git.ThreadSnapshotOwner(threadID)), stashHash); pinErr != nil {
		// Leave the stash entry where it is: dropped and unpinned, the snapshot is git's to prune, and an
		// entry a person can still see outliving its thread is the lesser evil.
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("thread=%s saved %.12s but could not pin it, so it stays in the stash list: %v", threadID, stashHash, pinErr)
		return stashHash, nil
	}
	// A drop that refused leaves the pinned entry in the stash list, which is the lesser evil stated above.
	if err := wm.DropStashByHash(worktreePath, stashHash); err != nil {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("thread=%s could not drop its saved stash %.12s: %v", threadID, stashHash, err)
	}
	return stashHash, nil
}

// runInWorktreeOrLog runs one git step of a thread switch or fork and reports what git refused.
// Each caller continues whatever git answered: these steps prepare a worktree another step finishes, so a
// refusal costs the operator an explanation, not the request.
func (s *Server) runInWorktreeOrLog(taskID string, args ...string) {
	if err := s.executor.WorktreeMgr().GitRunInWorktree(taskID, args...); err != nil {
		logging.For(logging.Thread).With(logging.TaskID, taskID).Warnf("git %s in the worktree failed: %v", strings.Join(args, " "), err)
	}
}

// errTurnStartedInGap is the cause a refusal names when a turn began between the stop and the worktree lock.
var errTurnStartedInGap = errors.New("a turn started for this task while this was waiting")

// quietWorktree stops the run whose work is about to be captured, then holds that worktree still, returning the
// task as the lock found it, whether a stop happened, and the release (a nil task means this answered already).
// The stop goes outside the lock because StopTask waits for the run whose tool call holds it, and a turn that
// starts in the gap is stopped and tried once more before the request is refused with nothing modified.
func (s *Server) quietWorktree(ctx context.Context, w http.ResponseWriter, projectID, taskID string) (*types.Task, bool, func()) {
	return s.quietWorktreeFrom(ctx, w, projectID, taskID, s.taskInPath)
}

// quietWorktreeFrom is quietWorktree with the read of the task handed in, so a test can say when a turn
// started in the gap. Production reads it the way the route does, which also answers a task that went away.
func (s *Server) quietWorktreeFrom(ctx context.Context, w http.ResponseWriter, projectID, taskID string,
	read func(http.ResponseWriter, string, string) (*types.Task, bool)) (*types.Task, bool, func()) {
	const attempts = 2
	stopped := false
	for attempt := 1; ; attempt++ {
		task, ok := read(w, projectID, taskID)
		if !ok {
			return nil, stopped, nil
		}
		if task.ExecutionState == types.ExecStateRunning {
			// A stop whose row read failed has still cancelled the run, and the row is read again below.
			_ = s.executor.StopTask(taskID)
			stopped = true
		}
		unlock, got := s.lockWorktreeWatched(ctx, projectID, taskID)
		if !got {
			// Nothing was switched or forked; the stop above is the one thing that happened, and the row
			// says so, as it does for every stop.
			Fail(w, ctx.Err(), "wait for the worktree", "task not found")
			return nil, stopped, nil
		}
		task, ok = read(w, projectID, taskID)
		if !ok {
			unlock()
			return nil, stopped, nil
		}
		if task.ExecutionState != types.ExecStateRunning {
			return task, stopped, unlock
		}
		unlock()
		if attempt == attempts {
			// This path is the thread switch; a fork refuses through refuseUnsavedWork directly.
			s.refuseUnsavedWork(w, projectID, task, "switched", errTurnStartedInGap, stopped)
			return nil, stopped, nil
		}
	}
}

// refuseUnsavedWork answers a switch or fork that could not capture the worktree: no thread was changed
// and nothing was discarded, so the reply names git's reason and says the operation did not happen — the
// person's next move is to answer the complaint and click again, not to work out what a half-completed
// operation broke.
//
// One thing did change: a task stopped so its work could be captured stays stopped. That is recorded
// and broadcast here, because a card still showing "running" after a refusal is a lie about the board.
func (s *Server) refuseUnsavedWork(w http.ResponseWriter, projectID string, task *types.Task, done string, cause error, wasRunning bool) {
	logging.For(logging.Thread).With(logging.TaskID, task.ID).Warnf("refused to %s: %v", done, cause)
	message := fmt.Sprintf("could not save this thread's work — nothing was %s", done)
	if detail := subproc.Summarize([]byte(cause.Error()), subproc.AnswerMax); detail != "" {
		message += ": " + detail
	}
	if wasRunning {
		message += "; the task was stopped to save its work and did not restart"
		task.ExecutionState = types.ExecStateIdle
		task.UpdatedAt = time.Now().UTC()
		if err := s.store.UpdateTaskPreservingBranch(task); err != nil {
			logging.For(logging.Thread).With(logging.TaskID, task.ID).Warnf("refused to %s and could not record the stop: %v", done, err)
		}
		s.appStreamMgr.BroadcastTaskUpdated(projectID, task)
	}
	JSONError(w, http.StatusConflict, message)
}

// resetWorktreeToCommit resets the worktree to a commit or snapshot. The caller holds the task's worktree
// lock: this is the four-step rewrite docs/threads-checkpoints.md calls atomic, and half of it is a state no
// read describes honestly.
func (s *Server) resetWorktreeToCommit(taskID, commitHash string) {
	if commitHash == "" {
		return
	}
	if err := s.executor.WorktreeMgr().ResetWorktreeTo(taskID, commitHash); err != nil {
		logging.For(logging.Worktree).With(logging.TaskID, taskID).Warnf("could not restore %.12s: %v", commitHash, err)
	}
}

// getLastCommitHashInThread returns the last commit hash in a thread.
func (s *Server) getLastCommitHashInThread(threadID string) string {
	messages, err := s.store.TaskMessages("", threadID)
	if err != nil || len(messages) == 0 {
		return ""
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GitCommitHash != "" {
			return messages[i].GitCommitHash
		}
	}
	return ""
}

// broadcastTaskDiff sends the current diff manifest over the task stream. The manifest carries a files map
// with per-file metadata, so the board learns staged status and per-file hashes without a refetch.
func (s *Server) broadcastTaskDiff(taskID string) {
	task, err := s.store.TaskByID(taskID)
	if err != nil {
		return
	}
	manifest, err := s.gitHandler.DiffManifest(task)
	if err != nil {
		return
	}
	s.appStreamMgr.SendTaskEvent(task.ProjectID, taskID, types.StreamEvent{Type: types.WSTypeDiffChanged, Data: manifest})
}

// lockWorktree locks the per-task worktree and returns the function that releases it.
//
// lockWorktree is the unwatched form of the same executor table, injected into api.GitHandler
// (SetWorktreeMutex) so the routes it owns land in this domain rather than the handler's fallback table. It
// returns a release function, not a mutex, because it crosses a package boundary.
func (s *Server) lockWorktree(taskID string) func() {
	return s.executor.LockWorktree(taskID)
}

// lockWorktreeWatched is how a request in this package reaches the task's worktree lock, which is the
// executor's: a tool call holds it, so a table of the server's own would serialize against nothing that
// writes. A handler holds it across the whole operation, and the caller's context ends the wait — see
// keylock.Table.LockWatchedCtx.
//
// Release function rather than mutex: these are injected into api.GitHandler, and a mutex handed
// across a package boundary is a value that can be stored, copied, and unlocked by whoever holds a
// copy — see `git.WorktreeManager.LockProjectStash()` for the same argument.
func (s *Server) lockWorktreeWatched(ctx context.Context, projectID, taskID string) (func(), bool) {
	return s.executor.LockWorktreeWatched(ctx, taskID, stream.LockWaitNoticeEvery,
		s.appStreamMgr.LockWaitNotifier(projectID, taskID, "worktree"))
}

// lockProject locks the per-project git operations (stash, checkout, pull, push) that touch shared
// state like .git/refs/stash, and returns the function that releases it.
func (s *Server) lockProject(projectID string) func() {
	return s.gitProject.Lock(projectID)
}

// generateCheckpointLabelForFork labels the checkpoint a fork cut at, arriving over the same
// checkpoint-complete frame a turn's own checkpoint uses. The diff and the conversation are read here
// because the next worktree switch moves what they describe; only the provider call waits, so it runs
// detached and the fork answers without it. See docs/threads-checkpoints.md.
func (s *Server) generateCheckpointLabelForFork(taskID, projectID, fromMessageID string) {
	task, err := s.store.TaskByID(taskID)
	if err != nil {
		return
	}
	diffStat, _ := s.executor.WorktreeMgr().GitRunInWorktreeOutput(taskID, "diff", "--stat", "HEAD")
	if diffStat == "" {
		diffStat = "no diff available"
	}
	taskMsgs, _ := s.store.TaskMessages(taskID, task.CurrentThreadID)
	conversation := exec.BuildConversationFromTaskMessages(taskMsgs)
	turnText := exec.FormatConversationTurns(exec.ExtractLastTurns(conversation))

	ctx, cancel := s.Detached()
	// Ends with the provider call, or with the base context when the process is shutting down; nobody
	// waits for it, because the fork has already answered.
	go func() {
		defer cancel()
		label := s.executor.GenerateCheckpointLabel(ctx, taskID, diffStat, turnText)
		if label != "" && label != "file changes" {
			s.appStreamMgr.SendTaskEvent(projectID, taskID, types.StreamEvent{Type: types.WSTypeCheckpointComplete, Data: map[string]string{
				"message_id": fromMessageID,
				"label":      label,
			}})
		}
	}()
}
