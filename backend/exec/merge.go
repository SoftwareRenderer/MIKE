package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"uuid"

	"mike/backend/errs"
	"mike/backend/git"
	"mike/backend/httputil"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/types"

	"mike/pkg/keylock"
	"mike/pkg/logging"
	"mike/pkg/subproc"
)

// projectBranchLocks serializes branch renames and delivery within a project.
type projectBranchLocks struct{ keylock.Table }

const branchOperationTryLockWait = 10 * time.Millisecond

// mergeOrchestrator owns what happens to a task's commits after a turn ends: branch, merge, commit
// message, and the commit of a finished conflict resolution.
//
// It holds no executionState and takes neither taskMu nor sandboxMu. Serialization comes from lockWorktree
// and from WorktreeManager's release funcs. Task state is read from the store, so a merge can run while no
// executor holds the task.
type mergeOrchestrator struct {
	store        *store.Store
	worktreeMgr  *git.WorktreeManager
	appStreamMgr *stream.AppStreamManager
	commitQueue  *CommitQueue
	// A release func, not a mutex, so the lock cannot leave the package that owns it.
	lockWorktree func(taskID string) func()
	// The same table, asked without waiting; branch_name.go is the only caller.
	tryLockWorktree func(taskID string) (func(), bool)
	branchMu        projectBranchLocks
	storeTask       func(*types.Task, string) error
	// Diff stats are the watcher's concern, not a merge's.
	broadcastDiffStats func(projectID, taskID string)
	// Injected so a commit message and a chat turn cannot disagree about which provider answers.
	utilityTarget    func(task *types.Task) (serverURL, model string, ok bool)
	chatCompletion   func(ctx context.Context, serverURL, modelName string, messages []types.ChatMessage, opts *ChatCompletionOpts) (*types.ChatUsage, string, error)
	streamCompletion func(ctx context.Context, serverURL, modelName string, messages []types.ChatMessage, cb types.StreamCallback, onProgress types.PromptProgressCallback) (*types.ChatUsage, error)
	// secrets opens the project credential a read never returns, and openPR opens the draft a push-mode
	// project asked for. draftPullRequest is the only reader of both.
	secrets *store.ProjectSecrets
	openPR  PullRequestOpener
	// remoteOf names the repository a project's origin points at. Production reads it with git; a test
	// answers the name it wants.
	remoteOf func(dir string) (git.Remote, bool)
	// detached parents network work beyond the initiating request.
	detached func() (context.Context, context.CancelFunc)
	// Tasks whose merge conflict came from a commit-and-done click. In-memory because only the
	// click knows it was a click; a conflict found at task start means "keep working".
	commitDone struct {
		mu    sync.Mutex
		tasks map[string]struct{}
	}
}

// newMergeOrchestrator wires every executor's merge collaborator the same way.
func (te *TaskExecutor) newMergeOrchestrator() *mergeOrchestrator {
	m := &mergeOrchestrator{
		store:              te.store,
		worktreeMgr:        te.worktreeMgr,
		appStreamMgr:       te.appStreamMgr,
		commitQueue:        te.commitQueue,
		lockWorktree:       te.LockWorktree,
		tryLockWorktree:    te.TryLockWorktree,
		storeTask:          te.storeTaskBranch,
		broadcastDiffStats: te.broadcastParentDiffStats,
		utilityTarget:      te.utilityTarget,
		chatCompletion:     te.ChatCompletion,
		streamCompletion:   te.StreamCompletion,
		secrets:            te.secrets,
		openPR:             te.openPR,
		remoteOf:           git.OriginRemote,
		detached:           te.detached,
	}
	m.commitDone.tasks = make(map[string]struct{})
	return m
}

// MergeBranch merges a task's branch into its merge target.
func (te *TaskExecutor) MergeBranch(projectID, taskID string, task *types.Task) error {
	return te.merge.MergeBranch(projectID, taskID, task)
}

// ResolveMergeTarget answers where the task's work lands.
func (te *TaskExecutor) ResolveMergeTarget(projectID string, task *types.Task) string {
	return te.merge.ResolveMergeTarget(projectID, task)
}

// PushesInsteadOfMerge answers the question a screen asks so it can label its button. MergeBranch acts on
// the same answer.
func (te *TaskExecutor) PushesInsteadOfMerge(projectID string, task *types.Task) bool {
	return te.merge.PushesInsteadOfMerge(projectID, task)
}

// EnsureParentBranch gives a not-yet-started parent the branch its subtasks merge into.
func (te *TaskExecutor) EnsureParentBranch(projectID string, parent *types.Task) error {
	return te.merge.EnsureParentBranch(projectID, parent)
}

// ArmCommitAndDone records that a "Commit and move to done" click produced the task's merge conflict.
func (te *TaskExecutor) ArmCommitAndDone(taskID string) {
	te.merge.ArmCommitAndDone(taskID)
}

// CommitAndDonePending reads the armed click without consuming it. The merge path consults the
// orchestrator; this forward is for backend/api's tests to watch the arming rule.
func (te *TaskExecutor) CommitAndDonePending(taskID string) bool {
	return te.merge.CommitAndDonePending(taskID)
}

// GenerateCommitMessage writes the task's commit message from the conversation.
func (te *TaskExecutor) GenerateCommitMessage(ctx context.Context, task *types.Task) string {
	return te.merge.GenerateCommitMessage(ctx, task)
}

// StreamCommitMessage streams the generated commit message as SSE events.
func (te *TaskExecutor) StreamCommitMessage(ctx context.Context, s *httputil.SSE, taskID string, task *types.Task) {
	te.merge.StreamCommitMessage(ctx, s, taskID, task)
}

// branchChildFrom settles the branch a task forks from; "" means the project baseline. It reads the
// parent's real worktree branch, because a stored branch name can be stale.
func (m *mergeOrchestrator) branchChildFrom(projectID string, task *types.Task) (string, error) {
	if task.ParentTaskID == "" {
		return "", nil
	}

	parent, err := m.store.TaskByID(task.ParentTaskID)
	// A parent whose branch was merged and cleaned up gets it back from HEAD here, so the child
	// has a real source.
	if err == nil {
		if err := m.EnsureParentBranch(projectID, parent); err != nil {
			return "", fmt.Errorf("ensure parent branch: %w", err)
		}
	}

	// Re-read: EnsureParentBranch, or a caller that won the same race, may have set it.
	parent, err = m.store.TaskByID(task.ParentTaskID)
	if err != nil {
		return "", nil
	}

	if parentWtPath, wtErr := m.worktreeMgr.WorktreePath(parent.ID); wtErr == nil {
		if _, statErr := os.Stat(parentWtPath); statErr == nil {
			if actualBranch, gitErr := m.worktreeMgr.GitRunInDirOutput(parentWtPath, "rev-parse", "--abbrev-ref", "HEAD"); gitErr == nil {
				if b := strings.TrimSpace(actualBranch); b != "" {
					return b, nil
				}
			}
		}
	}
	return parent.Branch, nil
}

// EnsureParentBranch gives a not-yet-started parent (parent.Branch == "") the branch that becomes
// the subtask auto-merge target. It creates a worktree so prepareTaskExecution can reuse it.
// Only Branch is written; the parent keeps its status and column.
func (m *mergeOrchestrator) EnsureParentBranch(projectID string, parent *types.Task) error {
	project, err := m.store.Project(projectID)
	if err != nil {
		return fmt.Errorf("get project: %w", err)
	}
	release := m.branchMu.Lock(projectID)
	defer release()
	return m.ensureParentBranchLocked(projectID, project, parent)
}

func (m *mergeOrchestrator) ensureParentBranchLocked(projectID string, project *types.Project, parent *types.Task) error {
	if parent.Branch != "" {
		branch, err := m.resolveExistingBranchLocked(project, parent)
		if err != nil {
			return err
		}
		if branch != "" {
			parent.Branch = branch
			return nil
		}
		// Recreate a missing parent branch from HEAD when recovery fails.
		cmd := git.Command("", "-C", project.Path, "branch", parent.Branch, "HEAD")
		if out, err := cmd.CombinedOutput(); err != nil {
			logging.For(logging.Merge).With(logging.TaskID, parent.ID).Warnf("branch %q missing in git, create failed: %s", parent.Branch, string(out))
			return fmt.Errorf("create missing parent branch %q: %w", parent.Branch, err)
		}
		logging.For(logging.Merge).With(logging.TaskID, parent.ID).Warnf("recovered missing branch %q from HEAD", parent.Branch)
		return nil
	}

	branchName := m.generateBranchName(parent)

	// The compare-and-set stops two callers creating a worktree for the same parent.
	set, err := m.store.SetTaskBranchIfEmpty(parent.ID, projectID, branchName)
	if err != nil {
		return fmt.Errorf("set parent branch: %w", err)
	}
	if !set {
		latest, err := m.store.TaskByID(parent.ID)
		if err != nil {
			return fmt.Errorf("reload parent task: %w", err)
		}
		if latest.Branch != "" {
			parent.Branch = latest.Branch
			return nil
		}
		// Unreachable: a row with no branch after a successful set would break the single-statement write.
	}

	// CreateTaskWorktree makes the branch and its directory. When the parent starts later it finds the
	// directory and reuses it.
	_, _, made, err := m.worktreeMgr.CreateTaskWorktree(projectID, parent.ID, branchName, "")
	if err != nil {
		return fmt.Errorf("create parent worktree: %w", err)
	}

	// The name git made is the one this row owns, and the caller that lost the compare-and-set above already
	// returned with the winner's name.
	parent.Branch = made
	parent.UpdatedAt = time.Now().UTC()
	if err := m.storeTask(parent, projectID); err != nil {
		_ = m.worktreeMgr.RemoveWorktree(projectID, parent.ID, made)
		return fmt.Errorf("update parent task with branch: %w", err)
	}

	logging.For(logging.Merge).With(logging.TaskID, parent.ID).Infof("created worktree with branch %s for parent", made)
	return nil
}

func (m *mergeOrchestrator) branchExists(projectID, branchName string) bool {
	_, err := m.worktreeMgr.GitRunInProjectOutput(projectID, "rev-parse", "--verify", branchName)
	return err == nil
}

// recoverMissingBranch returns an owned recovery candidate and logs recovery errors.
func (m *mergeOrchestrator) recoverMissingBranch(projectID, taskID, missingBranch string) string {
	recovered, err := m.recoverOwnedBranch(projectID, taskID, missingBranch)
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not reconcile missing branch %q: %v", missingBranch, err)
		return ""
	}
	return recovered
}

// generateBranchName is the name a task's branch is asked for: the words the model chose for it when it gave
// any, and otherwise the task's own ID, which is already three dictionary words from GenerateTaskID. No tail
// is appended here — only CreateTaskWorktree can tell whether a name is free, and it appends the tail there.
func (m *mergeOrchestrator) generateBranchName(task *types.Task) string {
	if task.BranchName != "" {
		return types.TaskBranchPrefix + task.BranchName
	}
	return types.TaskBranchPrefix + task.ID
}

// logSystemMessage adds a note about a merge to the task's thread. An empty severity renders as the default
// warning style.
func (m *mergeOrchestrator) logSystemMessage(taskID, threadID, severity, content string) {
	systemNote{severity: severity, content: content}.recordOnThread(m.store, taskID, threadID)
}

// ResolveMergeTarget answers where the task's work lands: child tasks merge into their parent's branch, root
// tasks into base_ref or the project's origin branch.
func (m *mergeOrchestrator) ResolveMergeTarget(projectID string, task *types.Task) string {
	return m.resolveMergeTarget(projectID, task, false)
}

func (m *mergeOrchestrator) resolveMergeTargetLocked(projectID string, task *types.Task) string {
	return m.resolveMergeTarget(projectID, task, true)
}

func (m *mergeOrchestrator) resolveMergeTarget(projectID string, task *types.Task, locked bool) string {
	if task.ParentTaskID != "" {
		// mergeInto creates the parent's branch on demand, so the child's own base_ref is never its target.
		if parent, err := m.store.TaskByID(task.ParentTaskID); err == nil && parent.Branch != "" {
			var resolved string
			var resolveErr error
			if locked {
				var project *types.Project
				project, err = m.store.Project(projectID)
				if err == nil {
					resolved, resolveErr = m.resolveExistingBranchLocked(project, parent)
				}
			} else {
				resolved, resolveErr = m.resolveExistingBranch(projectID, parent)
			}
			if resolveErr == nil && resolved != "" {
				return resolved
			}
			return parent.Branch
		}
	} else if task.BaseRef != "" {
		return task.BaseRef
	}
	project, err := m.store.Project(projectID)
	if err != nil || project.OriginBranch == "" {
		return ""
	}
	return project.OriginBranch
}

// GenerateCommitMessage writes the task's commit message from the rows commitWindow() picks. Each
// contributing model gets an Assisted-by line when the project enables it.
func (m *mergeOrchestrator) GenerateCommitMessage(ctx context.Context, task *types.Task) string {
	assistedBy, assistedByLine := m.assistedBySetting(task.ProjectID)
	window := m.commitWindow(task)
	commitMsg, trailerWritten := m.generateCommitMessageLLM(ctx, task, window, assistedBy, assistedByLine)
	// The LLM's generic answer when it could not run; the title says more.
	if commitMsg == "file changes" && task.Title != "" {
		commitMsg = task.Title
	}
	// A fallback carries its own block, which names the utility model the window's rows never list.
	if trailerWritten {
		return commitMsg
	}

	var models []string
	if assistedBy && assistedByLine == "" {
		models = collectUniqueModels(window.rows)
		if len(models) == 0 {
			if task.ModelName != "" {
				models = []string{task.ModelName}
			} else {
				models = []string{"unknown model"}
			}
		}
	}

	return buildCommitMessageWithAssistedBy(commitMsg, assistedByLine, models)
}

// commitWindow reads the window from the store. It takes the boundary from the stored row, not the
// caller's copy, which a run can hold from before a click committed. A task that cannot be read keeps its
// whole window.
func (m *mergeOrchestrator) commitWindow(task *types.Task) commitWindow {
	rows, _ := m.store.TaskMessages(task.ID, task.CurrentThreadID)
	stored, err := m.store.TaskByID(task.ID)
	if err != nil || stored == nil {
		return commitWindow{rows: rows}
	}
	return commitWindow{rows: sinceLastCommit(rows, stored.CommittedAt), committed: stored.CommittedAt}
}

// assistedBySetting reads the project's Assisted-by answer: whether a trailer is owed, and the line that
// stands in place of the per-model ones. A project that owes no trailer gets no line either, so no caller
// can append one it was not owed.
func (m *mergeOrchestrator) assistedBySetting(projectID string) (enabled bool, line string) {
	project, err := m.store.Project(projectID)
	if err != nil || !project.AssistedByEnabled() {
		return false, ""
	}
	return true, project.CommitAssistedByLine
}

// authorIdentity returns the identity a commit in this project carries: its own pair over this server's. A
// row that cannot be read names nothing, which leaves the server's pair.
func (m *mergeOrchestrator) authorIdentity(projectID string) git.Identity {
	var name, email string
	if project, err := m.store.Project(projectID); err == nil {
		name, email = project.GitAuthorName, project.GitAuthorEmail
	}
	return git.ProjectIdentity(name, email)
}

// generateCommitMessageLLM asks the model for the message. It falls back to the task's title, with
// Assisted-by when enabled, when the prompt will not render, when the call fails, or when the window has
// nothing to describe. A title-only commit is still worth making. The second answer says the message
// carries its Assisted-by block already: every fallback does, no generated label does.
func (m *mergeOrchestrator) generateCommitMessageLLM(ctx context.Context, task *types.Task, window commitWindow, assistedBy bool, assistedByLine string) (string, bool) {
	turnText := window.text()
	serverURL, modelName, _ := m.utilityTarget(task)
	fallback := task.Title
	if assistedBy {
		fallback = buildCommitMessageWithAssistedBy(task.Title, assistedByLine, []string{modelName})
	}
	if serverURL == "" || modelName == "" {
		return "file changes", false
	}
	if window.blank(turnText) {
		return fallback, true
	}

	labelMessages, err := buildCommitMessages(turnText)
	if err != nil {
		logging.For(logging.Generate).With(logging.TaskID, task.ID).Warnf("commit message prompt: %v", err)
		return fallback, true
	}

	maxTokens := 128
	_, label, err := m.chatCompletion(ctx, serverURL, modelName, labelMessages, &ChatCompletionOpts{MaxTokens: &maxTokens, ReasoningEffort: "off"})
	if err != nil {
		logging.For(logging.Generate).With(logging.TaskID, task.ID).Warnf("LLM call failed: %v", err)
		return fallback, true
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return fallback, true
	}
	logging.For(logging.Generate).With(logging.TaskID, task.ID).Infof("generated: %q", label)
	return label, false
}

// StreamCommitMessage streams the message as SSE events.
func (m *mergeOrchestrator) StreamCommitMessage(ctx context.Context, s *httputil.SSE, taskID string, task *types.Task) {
	fallback := task.Title
	if fallback == "" {
		fallback = "file changes"
	}

	serverURL, modelName, _ := m.utilityTarget(task)
	if serverURL == "" || modelName == "" {
		_ = s.Event("done", fmt.Sprintf("{\"content\":%q}", fallback))
		return
	}

	window := m.commitWindow(task)
	turnText := window.text()

	var models []string
	assistedBy, assistedByLine := m.assistedBySetting(task.ProjectID)
	if assistedBy && assistedByLine == "" {
		models = collectUniqueModels(window.rows)
		if len(models) == 0 {
			models = []string{task.ModelName}
		}
	}

	if window.blank(turnText) {
		_ = s.Event("done", fmt.Sprintf("{\"content\":%q}", buildCommitMessageWithAssistedBy(fallback, assistedByLine, models)))
		return
	}

	labelMessages, err := buildCommitMessages(turnText)
	if err != nil {
		logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("commit message prompt: %v", err)
		_ = s.Event("done", fmt.Sprintf("{\"content\":%q}", fallback))
		return
	}

	var sb strings.Builder
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	writeSSE := func(event, data string) {
		if err := s.Event(event, data); err != nil {
			cancel()
		}
	}

	_, err = m.streamCompletion(ctx, serverURL, modelName, labelMessages,
		func(choice types.ChatChoice) {
			if choice.Delta.Content != nil && *choice.Delta.Content != "" {
				token := *choice.Delta.Content
				sb.WriteString(token)
				writeSSE("token", fmt.Sprintf("{\"content\":%q}", token))
			}
			if choice.FinishReason != "" {
				content := strings.TrimSpace(sb.String())
				if content == "" {
					content = fallback
				}
				content = buildCommitMessageWithAssistedBy(content, assistedByLine, models)
				writeSSE("done", fmt.Sprintf("{\"content\":%q}", content))
			}
		},
		func(progress types.PromptProgressData) {
			total := progress.Total
			if total == 0 {
				total = 1
			}
			pct := (progress.Processed * 100) / total
			writeSSE("prompt_progress", fmt.Sprintf("{\"processed\":%d,\"total\":%d,\"percent\":%d}", progress.Processed, progress.Total, pct))
		},
	)
	if err != nil {
		logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("LLM stream failed: %v", err)
		content := strings.TrimSpace(sb.String())
		if content == "" {
			content = fallback
		}
		content = buildCommitMessageWithAssistedBy(content, assistedByLine, models)
		writeSSE("done", fmt.Sprintf("{\"content\":%q}", content))
	}
}

// CommitAndMerge commits the task's work and merges the task branch when the task asked for one. It is the
// run's commit, so it stages first: the checkpoint that otherwise stages a turn's work runs after the turn,
// and the turn that ends in request_review never reaches it. A commit git refused stops the attempt — the
// merge runs on whatever the branch already holds, so merging on past it delivers the previous state and
// calls the task done.
//
// The click's commit (HandleCommitAndDone) stays staged-only: there the operator's index is the instruction.
//
// The commit queue serializes calls per project.
func (m *mergeOrchestrator) CommitAndMerge(projectID, taskID, worktreePath, commitMsg string, autoMerge bool) error {
	release := m.commitQueue.Acquire(projectID)
	defer release()

	// No worktree lock — the reason is the one written at commitConflictResolution, and MergeBranch below
	// takes that lock itself.
	if out, err := git.Run(worktreePath, "add", "-A"); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("staging the task's work did not land: %s", out)
		return gitFault("stage the task's work", out, err)
	}

	if out, commitErr := git.RunWithIdentity(worktreePath, m.authorIdentity(projectID), "commit", "-m", commitMsg, "--allow-empty"); commitErr != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("commit of the task's work did not land: %s", out)
		return gitFault("commit the task's work", out, commitErr)
	}

	if autoMerge {
		task, _ := m.store.TaskByID(taskID)
		if m.PushesInsteadOfMerge(projectID, task) {
			// Publishing is the person's click, not a run's last act: auto_merge decides nothing in a project
			// that publishes its branches.
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("merge skipped (this project publishes its branches)")
			return nil
		}
		if err := m.MergeBranch(projectID, taskID, task); err != nil {
			if !MergedDelivered(err) {
				logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("merge failed: %v", MergeCause(err))
			}
			return err
		}
	} else {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("merge skipped (auto_merge=false)")
	}
	return nil
}

// branchToDeliverLocked resolves the task's current branch under the project branch lock.
// GitNamesNothing distinguishes a missing ref from other git failures.
func (m *mergeOrchestrator) branchToDeliverLocked(project *types.Project, taskID string, task *types.Task) (string, error) {
	current, stale, reconcile, err := m.store.ReloadTaskBranchCopy(project.ID, taskID, task)
	if err != nil {
		return "", mergeFault("read the task branch", err)
	}
	branch := current.Branch
	if branch == "" {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("no task branch set, so nothing can be delivered")
		return "", errs.Conflict("this task has no branch yet, so there is nothing to deliver")
	}

	cmd := git.Command(project.Path, "rev-parse", "--verify", branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		if !git.GitNamesNothing(string(out)) {
			return "", gitFault(fmt.Sprintf("read the task branch %s", branch), string(out), err)
		}
		if !reconcile {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("branch %q is no longer a commit: %s", branch, strings.TrimSpace(string(out)))
			return "", errs.Conflict(fmt.Sprintf("branch %s no longer exists, so this task has nothing to deliver", branch))
		}
		if recovered := m.recoverMissingBranch(project.ID, taskID, branch); recovered != "" {
			branch = recovered
			current, err = m.store.Task(project.ID, taskID)
			if err != nil {
				return "", mergeFault("reload the recovered task branch", err)
			}
			if task != nil {
				*task = *current
			}
			branch = current.Branch
		}
		if branch == "" || !m.branchExists(project.ID, branch) {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("branch %q is no longer a commit: %s", branch, strings.TrimSpace(string(out)))
			return "", errs.Conflict(fmt.Sprintf("branch %s no longer exists, so this task has nothing to deliver", branch))
		}
	} else if reconcile {
		current, err = m.reconcileTaskBranch(project.ID, taskID, branch, stale, task)
		if err != nil {
			return "", mergeFault("reconcile the task branch", err)
		}
		branch = current.Branch
	}
	return branch, nil
}

// MergeBranch merges the task's branch into the target. Child tasks merge into their parent's branch; root
// tasks merge into origin. When the target is checked out in another worktree, the merge runs there, because
// git refuses to check out a branch another worktree holds. A child landing on a branch the remote already
// carries publishes that branch here.
func (m *mergeOrchestrator) MergeBranch(projectID, taskID string, task *types.Task) error {
	return m.mergeBranch(projectID, taskID, task, true)
}

// mergeBranch is MergeBranch. republish=false is for a branch the ancestor walk merges up: that walk publishes
// the topmost branch itself.
func (m *mergeOrchestrator) mergeBranch(projectID, taskID string, task *types.Task, republish bool) error {
	release := m.branchMu.Lock(projectID)
	defer release()
	return m.mergeBranchLocked(projectID, taskID, task, republish)
}

func (m *mergeOrchestrator) mergeBranchLocked(projectID, taskID string, task *types.Task, republish bool) error {
	project, err := m.store.Project(projectID)
	if err != nil {
		return mergeFault("read the project", err)
	}
	if task == nil {
		task, err = m.store.Task(projectID, taskID)
		if err != nil {
			return mergeFault("read the task", err)
		}
	}

	// One place decides merge or publish, so the click, the end of a run and the turn that finishes a
	// conflict cannot disagree about it.
	if m.pushesInsteadOfMerge(project, task) {
		return m.pushBranchLocked(projectID, taskID, task, project)
	}

	taskBranch, err := m.branchToDeliverLocked(project, taskID, task)
	if err != nil {
		return err
	}

	// Where the merge runs. A child task's target is always its parent's branch, never origin.
	var targetBranch string
	var mergeInWorktree string // non-empty: run merge in this worktree path
	if task.ParentTaskID != "" {
		parent, err := m.store.TaskByID(task.ParentTaskID)
		if err != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("parent_task_id=%s not found: %v, aborting merge", task.ParentTaskID, err)
			m.logSystemMessage(taskID, task.CurrentThreadID, "error",
				fmt.Sprintf("Error: parent task %s not found — merge aborted.", task.ParentTaskID))
			return errs.Conflict(fmt.Sprintf("parent task %s no longer exists, so this task has no branch to merge into", task.ParentTaskID))
		}
		if parent.Branch == "" {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("parent %s has no branch, creating it now", parent.ID)
			if err := m.ensureParentBranchLocked(projectID, project, parent); err != nil {
				logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("failed to create parent branch: %v, aborting merge", err)
				m.logSystemMessage(taskID, task.CurrentThreadID, "error",
					fmt.Sprintf("Error: could not create branch for parent task %q — merge aborted: %v", parent.Title, err))
				return mergeFault("create the parent task's branch", err)
			}
			parent, _ = m.store.TaskByID(task.ParentTaskID)
		}
		parentWorktreePath, wtErr := m.worktreeMgr.WorktreePath(parent.ID)
		hasWorktree := wtErr == nil && parentWorktreePath != ""
		if hasWorktree {
			if _, statErr := os.Stat(parentWorktreePath); statErr != nil {
				hasWorktree = false
				parentWorktreePath = ""
			}
		}
		if !hasWorktree {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("parent %s has no worktree, creating it now", parent.ID)
			branchName := parent.Branch
			if branchName == "" {
				branchName = m.generateBranchName(parent)
			}
			if _, _, _, err := m.worktreeMgr.CreateTaskWorktree(projectID, parent.ID, branchName, ""); err != nil {
				logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("failed to create parent worktree: %v", err)
			} else {
				parentWorktreePath, _ = m.worktreeMgr.WorktreePath(parent.ID)
				hasWorktree = true
			}
		}
		// The parent's actual checkout wins over its stored branch: the two can differ.
		if hasWorktree && parentWorktreePath != "" {
			mergeInWorktree = parentWorktreePath
			if currentBranch, err := m.worktreeMgr.GitRunInDirOutput(parentWorktreePath, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
				targetBranch = strings.TrimSpace(currentBranch)
			}
		}
		if targetBranch == "" {
			targetBranch = parent.Branch
		}
	} else {
		targetBranch = m.resolveMergeTargetLocked(projectID, task)
		if targetBranch == "" {
			var err error
			targetBranch, err = m.worktreeMgr.GitRunInProjectOutput(projectID, "rev-parse", "--abbrev-ref", "HEAD")
			if err != nil {
				logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("the project checkout answers no branch: %v", err)
				return errs.Conflict("the project's folder is not a git checkout, so this task's work has nowhere to land")
			}
		}
	}
	targetBranch = strings.TrimSpace(targetBranch)
	// Create the target branch when it does not exist (a user-specified base_ref).
	if task.ParentTaskID == "" && task.BaseRef != "" && targetBranch == task.BaseRef {
		cmd := git.Command(project.Path, "rev-parse", "--verify", "--quiet", "refs/heads/"+targetBranch)
		if cmd.Run() != nil {
			startPoint := project.OriginBranch
			if startPoint == "" {
				startPoint = "HEAD"
			}
			// The start point is a name the repository chose; --end-of-options stops git reading an
			// option-shaped one as a flag of `git branch`.
			createCmd := git.Command("", "-C", project.Path, "branch", targetBranch, "--end-of-options", startPoint)
			if out, err := createCmd.CombinedOutput(); err != nil {
				// A concurrent merge may have created it by now; re-verify before failing.
				recheck := git.Command("", "-C", project.Path, "rev-parse", "--verify", "--quiet", "refs/heads/"+targetBranch)
				if recheck.Run() == nil {
					logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("branch %q created by a concurrent merge, proceeding", targetBranch)
				} else {
					logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("failed to create branch %q from %q: %s", targetBranch, startPoint, string(out))
					m.logSystemMessage(taskID, task.CurrentThreadID, "error",
						fmt.Sprintf("Error: could not create branch %q from %q — merge skipped.", targetBranch, startPoint))
					return mergeFault(fmt.Sprintf("create branch %s from %s", targetBranch, startPoint), err)
				}
			} else {
				logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("created branch %q from %q", targetBranch, startPoint)
			}
		}
	}
	if targetBranch == "" || targetBranch == "HEAD" {
		// A detached checkout holds no branch, so a merge into it delivers nothing anyone can read back.
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("no branch to merge into (target=%q)", targetBranch)
		return errs.Conflict("the branch this task's work merges into is not checked out as a branch, so nothing was merged")
	}
	logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("merging %s into %s (parent_task_id=%s)", taskBranch, targetBranch, task.ParentTaskID)

	// Sync the target branch into the task branch first, which catches conflicts early.
	if syncErr := m.syncTargetIntoTask(projectID, taskID, targetBranch, taskBranch, task); syncErr != nil {
		return mergeFault(fmt.Sprintf("merge %s into the task branch %s", targetBranch, taskBranch), syncErr)
	}
	task, _ = m.store.TaskByID(taskID)
	if task.HasMergeConflict {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("sync has merge conflict, skipping final merge")
		return nil
	}

	var mergeErr error
	if mergeInWorktree != "" {
		mergeErr = mergeFault(fmt.Sprintf("merge %s into %s", taskBranch, targetBranch),
			m.mergeInWorktree(projectID, mergeInWorktree, targetBranch, taskBranch, taskID, task.ParentTaskID))
	} else {
		// Only a root task reaches mergeInProject: a child task always merged into the parent's worktree above.
		// The worktree routing for the target branch happens inside it, under the project merge lock.
		mergeErr = mergeFault(fmt.Sprintf("merge %s into %s", taskBranch, targetBranch),
			m.mergeInProject(projectID, targetBranch, taskBranch, taskID))
	}
	if mergeErr != nil || task.ParentTaskID == "" {
		return mergeErr
	}
	m.broadcastDiffStats(projectID, task.ParentTaskID)
	if !republish {
		return nil
	}
	return m.republishPublishedAncestors(projectID, task, project)
}

// mergeInProject merges in the project's main directory.
func (m *mergeOrchestrator) mergeInProject(projectID, targetBranch, taskBranch, taskID string) error {
	project, _ := m.store.Project(projectID)
	// This serializes against other merges on this project's main checkout: it has a single HEAD and
	// index, so interleaved merges clobber each other's checkout, stashes and restore. The lock is held
	// for the whole sequence below (capture → merge → restore → stash pop). Lock order: before the
	// project stash mutex.
	defer m.worktreeMgr.LockProjectMerge(projectID)()
	// Prune stale worktree registrations, so a deleted worktree does not block checkout.
	m.worktreeMgr.GitRunInProject(projectID, "worktree", "prune")
	// When the target branch is checked out in a worktree, merge there instead. This check must run under
	// the merge lock: an in-flight main-checkout merge temporarily checks the target out in the main
	// checkout, which an unlocked scan would mis-route to, skipping both the lock and the checkout
	// restore.
	if wtPath := m.findWorktreeForBranch(projectID, targetBranch); wtPath != "" {
		return m.mergeInWorktree(projectID, wtPath, targetBranch, taskBranch, taskID, "")
	}
	// The merge moves the project's main checkout; it goes back to wherever the person had it.
	return m.mergeInto(projectID, project.Path, targetBranch, taskBranch, taskID, currentCheckoutRef(project.Path))
}

// mergeInWorktree merges inside another task's worktree, serialized against that task's tools.
func (m *mergeOrchestrator) mergeInWorktree(projectID, worktreePath, targetBranch, taskBranch, taskID, ownerTaskID string) error {
	if ownerTaskID != "" {
		defer m.lockWorktree(ownerTaskID)()
	}
	// A worktree stays on its own branch, so there is nothing to restore.
	return m.mergeInto(projectID, worktreePath, targetBranch, taskBranch, taskID, "")
}

// mergeInto merges taskBranch into targetBranch in dir. restoreRef, when it differs from targetBranch, is the
// checkout restored after the merge.
//
// The bracket's two failures are told apart by mergeStage: restore conflicts are only reachable if the
// merge succeeded.
func (m *mergeOrchestrator) mergeInto(projectID, dir, targetBranch, taskBranch, taskID, restoreRef string) error {
	stage := beforeLanding
	bracketErr := m.worktreeMgr.WithStash(projectID, dir, git.StashMessageForAutoMerge(taskID), func() error {
		mergeErr := m.mergeOnTargetBranch(projectID, dir, targetBranch, taskBranch, taskID)
		if mergeErr == nil {
			stage = afterLanding
		}
		// Leave the caller's checkout before the bracket restores the stashed work, so the work lands on
		// the branch the directory belongs to rather than on the merge target.
		if restoreRef != "" && restoreRef != targetBranch {
			if _, err := m.worktreeMgr.GitRunInDirOutput(dir, "checkout", "-f", restoreRef); err != nil {
				logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("failed to restore checkout to %s: %v", restoreRef, err)
			}
		}
		return mergeErr
	})
	var conflict *git.RestoreConflictError
	if stage == afterLanding && errors.As(bracketErr, &conflict) {
		m.logConflictedRestore(taskID, targetBranch, conflict)
		return fmt.Errorf("%w: %w", errMergedWithConflictedRestore, bracketErr)
	}
	if bracketErr != nil {
		if refusal := parkedWorkRefusal(m.workingCopyName(projectID, dir), targetBranch, git.StashMessageForAutoMerge(taskID), stage, bracketErr); refusal != nil {
			return refusal
		}
	}
	return bracketErr
}

// The two bounds below keep a refusal readable. Git's whole output is in the log line the click writes, and
// the count of conflicted files is stated beside the list, so neither has to be complete.
const (
	refusalReasonMax = 160
	refusalPathsMax  = 5
)

// mergeStage says whether the merge had landed when the stash bracket failed, which is the difference the
// refusal has to state: work that never merged, or a merge whose parked work is still in the stash.
type mergeStage int

const (
	beforeLanding mergeStage = iota // the merge never happened
	afterLanding                    // the merge landed; only the parked work is missing
)

// parkedWorkRefusal is the person's own state stopping a stash bracket: the working copy is already
// conflicted so nothing could be parked, or the work the bracket parked cannot be put back. Neither is a
// server fault, so both answer 409 naming what to open — the conflicted files, or the stash entry that still
// holds the parked work. subject names whose working copy it is, because that is the directory to open. It
// returns nil when err holds neither refusal, leaving the failure to mergeFault.
func parkedWorkRefusal(subject, targetBranch, stashLabel string, stage mergeStage, err error) error {
	if push, ok := errors.AsType[*git.PushConflictError](err); ok {
		listed := push.Paths
		if len(listed) > refusalPathsMax {
			listed = listed[:refusalPathsMax]
		}
		return errs.Conflict(fmt.Sprintf(
			"%s has unresolved conflicts in %d file(s): %s — resolve them there, then click Commit and move to Done again",
			subject, len(push.Paths), strings.Join(listed, ", ")))
	}
	if refused, ok := errors.AsType[*git.RestoreRefusedError](err); ok {
		failure := fmt.Sprintf("%s could not take back its parked work", subject)
		if stage == afterLanding {
			failure = fmt.Sprintf("merged into %s, but %s could not take back its parked work", targetBranch, subject)
		}
		return errs.Conflict(fmt.Sprintf("%s: %s — it is still in the stash (%s)",
			failure, subproc.Summarize([]byte(refused.GitMessage), refusalReasonMax), stashLabel))
	}
	return nil
}

// workingCopyName names whose working copy a directory is, for the sentence a refused bracket writes.
func (m *mergeOrchestrator) workingCopyName(projectID, dir string) string {
	if project, err := m.store.Project(projectID); err == nil && project.Path == dir {
		return "the project's checkout"
	}
	return "the task's worktree"
}

// mergeFault is the classification a merge failure carries to the transport: one that already states its class
// passes through, and anything else becomes a server fault whose browser text is MIKE's sentence for what it
// was doing, with git's reason kept for the log. A merge that delivered is never re-written: errs.Operation
// unwraps only to its class, which would hide the sentinel MergedDelivered reads.
func mergeFault(operation string, err error) error {
	if err == nil || MergedDelivered(err) || errs.Message(err) != "" {
		return err
	}
	return errs.Operation(operation, err)
}

// gitFault is mergeFault's decision for a git command that refused: git's own output is the cause, so the
// person reads the step and the log reads what git said.
func gitFault(operation, out string, err error) error {
	return mergeFault(operation, fmt.Errorf("%s (%w)", strings.TrimSpace(out), err))
}

// MergeCause is what a failed merge logs: an operation keeps its cause beside the sentence the browser reads,
// and an unclassified error is its own cause.
func MergeCause(err error) error {
	if cause := errs.Cause(err); cause != nil {
		return cause
	}
	return err
}

// mergeFailureNote is what the card says when a run's commit or merge did not land. A classified error
// already names what failed — staging, the commit, the merge into a named branch — so its own sentence is
// used; anything else is reported as the merge the run was doing.
func mergeFailureNote(err error) string {
	if msg := errs.Message(err); msg != "" {
		return msg
	}
	return "Merge failed: " + err.Error()
}

// errMergedWithConflictedRestore is a merge that delivered the work to the target branch, followed by a restore
// of the checkout's own parked work that conflicted. mergeInto adds it only when the merge landed, which is
// what MergedDelivered tests.
var errMergedWithConflictedRestore = errors.New("merged, but the parked work came back conflicted")

// MergedDelivered is the Done test for a merge error: the branch reached its target. A conflicted restore of
// parked work leaves the project's working copy conflicted, but the merge landed.
//
// The merge-conflict resolver must not be pointed at such a task; it would attempt to resolve the person's own
// uncommitted text.
func MergedDelivered(mergeErr error) bool {
	return mergeErr == nil || errors.Is(mergeErr, errMergedWithConflictedRestore)
}

// logConflictedRestore announces a file left with conflict markers by a successful merge.
func (m *mergeOrchestrator) logConflictedRestore(taskID, targetBranch string, conflict *git.RestoreConflictError) {
	task, _ := m.store.TaskByID(taskID)
	if task == nil {
		return
	}
	logging.For(logging.Merge).With(logging.TaskID, taskID).With(logging.ProjectID, task.ProjectID).Warnf(
		"merged into %s but the project's own work could not be restored: %v", targetBranch, conflict)
	m.logSystemMessage(taskID, task.CurrentThreadID, "warning", fmt.Sprintf(
		"Merged into %s. Your own uncommitted changes to %s could not be restored on top of the merge: "+
			"the file is left with conflict markers in the project checkout, and your version is still in the "+
			"project's stash (git stash list → %s). Resolve it there — this task is done.",
		targetBranch, strings.Join(conflict.Paths, ", "), git.StashMessageForAutoMerge(taskID)))
}

// mergeOnTargetBranch checks out targetBranch and merges taskBranch into it. dir's work is parked by the
// caller's stash bracket.
func (m *mergeOrchestrator) mergeOnTargetBranch(projectID, dir, targetBranch, taskBranch, taskID string) error {
	if err := m.worktreeMgr.GitRunInDir(dir, "checkout", "-f", targetBranch); err != nil {
		return fmt.Errorf("checkout target branch %s: %w", targetBranch, err)
	}

	mergeOut, mergeErr := m.worktreeMgr.GitRunInDirOutput(dir, "merge", taskBranch, "--no-edit")
	if mergeErr != nil {
		task, _ := m.store.TaskByID(taskID)
		if resolveErr := m.tryResolveMergeConflicts(dir, taskID, targetBranch, taskBranch, task); resolveErr != nil {
			if errors.Is(resolveErr, ErrNotAMergeConflict) {
				// Some other git failure (a hook, a lock): show git's own reason.
				mergeDetail := strings.TrimSpace(mergeOut)
				if mergeDetail == "" {
					mergeDetail = mergeErr.Error()
				}
				logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("merge failed (not a conflict): %s", mergeDetail)
				m.persistAndBroadcastMergeFailure(taskID, task.CurrentThreadID,
					fmt.Sprintf("Merge failed: %s", mergeDetail), "Merge failed")
				return fmt.Errorf("merge failed (not a conflict): %s", mergeDetail)
			}
			// Flag it and abandon this merge: the model resolves the conflicts in a later turn.
			_ = m.store.SetTaskMergeConflict(taskID, projectID, true)
			_ = m.worktreeMgr.GitRunInDir(dir, "merge", "--abort")
			m.persistAndBroadcastMergeFailure(taskID, task.CurrentThreadID,
				fmt.Sprintf("Merge failed: %v", resolveErr), "Merge failed")
			return fmt.Errorf("merge conflict detected (will resolve via LLM): %w", resolveErr)
		}
	} else {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("merged %s into %s successfully", taskBranch, targetBranch)
		task, _ := m.store.TaskByID(taskID)
		m.logMergeComplete(taskID, task.CurrentThreadID, taskBranch, targetBranch)
	}
	return nil
}

// findWorktreeForBranch returns the path of the worktree holding that branch, or "".
func (m *mergeOrchestrator) findWorktreeForBranch(projectID, branch string) string {
	project, err := m.store.Project(projectID)
	if err != nil {
		return ""
	}
	path := git.WorktreeHolder(project.Path, branch)
	if path == "" {
		return ""
	}
	// This caller runs git in the checkout, so a registration whose directory is gone is no answer.
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// currentCheckoutRef returns dir's HEAD as a branch name or a SHA.
func currentCheckoutRef(dir string) string {
	cmd := git.Command(dir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	ref := strings.TrimSpace(string(out))
	if ref == "" || ref == "HEAD" {
		cmd = git.Command(dir, "rev-parse", "HEAD")
		out, err = cmd.Output()
		if err != nil {
			return ""
		}
		ref = strings.TrimSpace(string(out))
	}
	return ref
}

// syncTargetIntoTask merges the branch the task is based on into the task's branch, to surface conflicts
// while the model has context. targetRef is what to merge: the base branch by name, or its remote-tracking
// ref when the remote was reached. It returns nil on a clean merge, on no changes, and on entering
// merge-conflict state; every other failure is returned.
func (m *mergeOrchestrator) syncTargetIntoTask(projectID, taskID, targetRef, taskBranch string, task *types.Task) error {
	// This serializes against the task's own tool execution.
	defer m.lockWorktree(taskID)()

	project, err := m.store.Project(projectID)
	if err != nil {
		return fmt.Errorf("get project for sync: %w", err)
	}

	// merge-base is the common ancestor: if it equals the target's HEAD, the target has not moved.
	mergeBaseCmd := git.Command(project.Path, "merge-base", taskBranch, targetRef)
	mergeBaseOut, err := mergeBaseCmd.Output()
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not compute merge-base: %v, skipping sync", err)
		return nil
	}
	mergeBase := strings.TrimSpace(string(mergeBaseOut))

	targetHeadCmd := git.Command(project.Path, "rev-parse", targetRef)
	targetHeadOut, err := targetHeadCmd.Output()
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("could not resolve target HEAD: %v, skipping sync", err)
		return nil
	}
	targetHead := strings.TrimSpace(string(targetHeadOut))

	if mergeBase == targetHead {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("target %s has no new commits, skipping sync", targetRef)
		return nil
	}

	logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("target %s has new commits (merge-base=%s, target=%s), syncing", targetRef, mergeBase[:7], targetHead[:7])

	worktreePath, err := m.worktreeMgr.WorktreePath(taskID)
	if err != nil {
		return fmt.Errorf("get worktree path for sync: %w", err)
	}
	if _, err := os.Stat(worktreePath); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("worktree does not exist, skipping sync")
		return nil
	}

	syncErr := m.worktreeMgr.WithStash(projectID, worktreePath, git.StashMessageForSyncMerge(taskID), func() error {
		if err := m.worktreeMgr.GitRunInDir(worktreePath, "checkout", "-f", taskBranch); err != nil {
			return fmt.Errorf("checkout task branch %s for sync: %w", taskBranch, err)
		}

		if _, mergeErr := m.worktreeMgr.GitRunInDirOutput(worktreePath, "merge", targetRef, "--no-edit"); mergeErr == nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("synced %s into %s cleanly", targetRef, taskBranch)
			m.logSystemMessage(taskID, task.CurrentThreadID, "info",
				fmt.Sprintf("Synced %s into task branch (no conflicts).", targetRef))
			return nil
		}

		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("conflict syncing %s into %s, setting merge conflict flag", targetRef, taskBranch)
		_ = m.store.SetTaskMergeConflict(taskID, projectID, true)
		task.HasMergeConflict = true
		m.logSystemMessage(taskID, task.CurrentThreadID, "warning",
			fmt.Sprintf("Conflicts detected when syncing %s into task branch. Resolve the conflicted files using your tools — the backend will commit and continue the merge automatically.", targetRef))
		m.appStreamMgr.BroadcastTaskUpdated(projectID, task)
		// Leave the merge open here, unlike the other path: the model resolves it, and the stash
		// is popped after merge --continue.
		return git.ErrKeepStash
	})
	if errors.Is(syncErr, git.ErrKeepStash) {
		return nil
	}
	if refusal := parkedWorkRefusal("the task's worktree", targetRef, git.StashMessageForSyncMerge(taskID), beforeLanding, syncErr); refusal != nil {
		return refusal
	}
	return syncErr
}

// tryResolveMergeConflicts classifies a failed merge in dir. With no conflicted files it tries merge
// --continue; otherwise it reports the conflict and aborts.
func (m *mergeOrchestrator) tryResolveMergeConflicts(dir, taskID, targetBranch, taskBranch string, task *types.Task) error {
	if !isMergeInProgress(dir) {
		return fmt.Errorf("merge failed but not in merge state (no MERGE_HEAD): %w", ErrNotAMergeConflict)
	}

	conflictedFiles := ConflictedFiles(dir)

	// An empty conflict list means git resolved it itself, so let it finish.
	if len(conflictedFiles) == 0 {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("no conflicted files found, trying merge --continue")
		_, continueErr := git.RunWithIdentity(dir, m.authorIdentity(task.ProjectID), "merge", "--continue")
		if continueErr == nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("merge auto-resolved via --continue")
			m.logMergeComplete(taskID, task.CurrentThreadID, taskBranch, targetBranch)
			return nil
		}
		statusOutput := getMergeStatusOutput(dir)
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("merge --continue failed: %v. Status: %s", continueErr, statusOutput)
		if _, abortErr := git.Run(dir, "merge", "--abort"); abortErr != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("merge --abort after a failed --continue left the merge in place: %v", abortErr)
		}
		return fmt.Errorf("merge conflict but no conflicted files found (status: %s)", statusOutput)
	}

	logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("conflict in %d file(s): %s", len(conflictedFiles), strings.Join(conflictedFiles, ", "))

	m.logSystemMessage(taskID, task.CurrentThreadID, "error",
		fmt.Sprintf("Merge conflict detected in: %s", strings.Join(conflictedFiles, ", ")))

	if _, abortErr := git.Run(dir, "merge", "--abort"); abortErr != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("merge --abort left the conflicted merge in place: %v", abortErr)
	}
	return fmt.Errorf("merge conflict in %d file(s): %s", len(conflictedFiles), strings.Join(conflictedFiles, ", "))
}

func (m *mergeOrchestrator) logMergeComplete(taskID, threadID, taskBranch, targetBranch string) {
	content := fmt.Sprintf("Branch %s merged into %s", taskBranch, targetBranch)
	m.persistAndBroadcastMergeMessage(taskID, threadID, content, "Merged")
}

// persistAndBroadcastMergeMessage creates and broadcasts a merge_resolution message. A thread is required for
// the message to be recorded.
func (m *mergeOrchestrator) persistAndBroadcastMergeMessage(taskID, threadID, content, label string) {
	m.writeMergeMessage(taskID, threadID, content, label, false)
}

// persistAndBroadcastMergeFailure records the same row for a merge that did not happen, which the panel
// shows as a failure rather than as work delivered.
func (m *mergeOrchestrator) persistAndBroadcastMergeFailure(taskID, threadID, content, label string) {
	m.writeMergeMessage(taskID, threadID, content, label, true)
}

func (m *mergeOrchestrator) writeMergeMessage(taskID, threadID, content, label string, isError bool) {
	if threadID == "" {
		return
	}
	row := storedRow{id: uuid.New().String(), at: time.Now().UTC()}
	if err := m.store.CreateTaskMessage(&types.TaskMessage{
		ID:        row.id,
		TaskID:    taskID,
		ThreadID:  threadID,
		Role:      "merge_resolution",
		Content:   content,
		CreatedAt: row.at,
	}); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("failed to log message: %v", err)
		return
	}
	task, _ := m.store.TaskByID(taskID)
	if task != nil && m.appStreamMgr != nil {
		data := map[string]any{
			"id":         row.id,
			"content":    content,
			"label":      label,
			"created_at": frameInstant(row.at),
		}
		if isError {
			data["is_error"] = true
		}
		m.appStreamMgr.SendTaskEvent(task.ProjectID, taskID, types.StreamEvent{Type: types.WSTypeMergeResolution, Data: data})
	}
}

// stageResolvedConflicts stages files whose conflict markers are gone.
func (m *mergeOrchestrator) stageResolvedConflicts(taskID, worktreePath string) bool {
	conflictedFiles := ResolvedConflictedFiles(worktreePath)
	if len(conflictedFiles) == 0 {
		return true
	}
	addArgs := append([]string{"add", "--"}, conflictedFiles...)
	if _, err := git.Run(worktreePath, addArgs...); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("git add failed: %v", err)
		return false
	}
	return true
}

// commitMergeConflictResolution records a resolution as a commit.
func (m *mergeOrchestrator) commitMergeConflictResolution(projectID, taskID, worktreePath string) bool {
	if _, err := git.RunWithIdentity(worktreePath, m.authorIdentity(projectID), "commit", "-m", "Resolve merge conflicts"); err != nil {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("git commit failed: %v", err)
		return false
	}
	return true
}

// commitConflictResolution runs the resolution workflow: stage, commit, drop stash, clear the flag, and
// attempt the final merge.
func (m *mergeOrchestrator) commitConflictResolution(projectID, taskID, worktreePath string, task *types.Task) conflictResolution {
	// No worktree mutex here: MergeBranch calls syncTargetIntoTask, which takes it, and would deadlock.
	// This is safe because the LLM is done and the loop is single-threaded.
	commitDone := m.CommitAndDonePending(taskID)
	commitOK := true

	if isMergeInProgress(worktreePath) {
		// A sync-merge conflict leaves MERGE_HEAD and conflict markers in the worktree.
		commitOK = m.stageResolvedConflicts(taskID, worktreePath)
	} else {
		// A final-merge conflict leaves no MERGE_HEAD in the worktree.
		checkCmd := git.Command(worktreePath, "diff", "--quiet")
		if checkCmd.Run() == nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("no changes to commit for conflict resolution")
			commitOK = false
		}
		if commitOK {
			// `add -u` stages only tracked changes, so untracked files stay out.
			if _, err := git.Run(worktreePath, "add", "-u"); err != nil {
				logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("git add -u failed: %v", err)
				commitOK = false
			}
		}
	}

	if commitOK {
		commitOK = m.commitMergeConflictResolution(projectID, taskID, worktreePath)
	}

	if commitOK {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("conflict resolution committed")
		// The pre-sync edits this stash holds are committed by now. Popping would re-apply them as unstaged
		// changes; a bare drop would take stash@{0} — see DropStashForTask.
		//
		// The lock is released explicitly, not deferred: MergeBranch below takes the merge lock, which must
		// come before the stash lock, never after.
		unlockStash := m.worktreeMgr.LockProjectStash(projectID)
		if _, err := m.worktreeMgr.DropStashForTask(worktreePath, git.StashMessageForSyncMerge(taskID)); err != nil {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("discarding the sync-merge stash: %v", err)
		}
		unlockStash()
	}

	_ = m.store.SetTaskMergeConflict(taskID, projectID, false)

	var mergeErr error
	// A click lands the work whatever auto_merge says; without one, auto_merge alone decides — except where
	// the project publishes its branches, which a run never does.
	publishes := m.PushesInsteadOfMerge(projectID, task)
	if commitOK && ((task.AutoMerge && !publishes) || commitDone) {
		mergeErr = m.MergeBranch(projectID, taskID, task)
		if mergeErr != nil && !MergedDelivered(mergeErr) {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("final merge failed: %v", mergeErr)
		}
	} else if commitOK {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("merge skipped (auto_merge=false, no commit-and-done click)")
	}

	updatedTask, err := m.store.TaskByID(taskID)
	if err != nil || updatedTask == nil {
		// Callers overwrite their own task with this, so a store hiccup must not hand them a nil.
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("refresh after conflict resolution failed: %v", err)
		updatedTask = task
	}

	res := conflictResolution{task: updatedTask, committed: commitOK, mergeErr: mergeErr, commitDone: commitDone, publishes: publishes}
	if !updatedTask.HasMergeConflict {
		// The conflict is over, so the click is spent, merge failure included; a task still conflicted keeps
		// it for the turn that finishes it.
		res.commitDone = m.takeCommitAndDone(taskID, MergedDelivered(mergeErr))
	}
	return res
}

// ArmCommitAndDone records that a "Commit and move to done" click produced this task's merge conflict. Clicking
// again states the same intent.
func (m *mergeOrchestrator) ArmCommitAndDone(taskID string) {
	m.commitDone.mu.Lock()
	defer m.commitDone.mu.Unlock()
	m.commitDone.tasks[taskID] = struct{}{}
}

// CommitAndDonePending reports whether a click is recorded, without consuming it.
func (m *mergeOrchestrator) CommitAndDonePending(taskID string) bool {
	m.commitDone.mu.Lock()
	defer m.commitDone.mu.Unlock()
	_, ok := m.commitDone.tasks[taskID]
	return ok
}

// takeCommitAndDone consumes the click and reports whether the task is done by it: a click was recorded AND
// mergeOK. A failed merge spends the click too. Call it only once the conflict is over — a resolution still
// conflicted needs the click for the turn that finishes.
func (m *mergeOrchestrator) takeCommitAndDone(taskID string, mergeOK bool) bool {
	m.commitDone.mu.Lock()
	defer m.commitDone.mu.Unlock()
	if _, ok := m.commitDone.tasks[taskID]; !ok {
		return false
	}
	delete(m.commitDone.tasks, taskID)
	return mergeOK
}

// clearCommitAndDone drops the click without acting on it: the person has taken over, so what they said is now
// the intent.
func (m *mergeOrchestrator) clearCommitAndDone(taskID string) {
	m.commitDone.mu.Lock()
	defer m.commitDone.mu.Unlock()
	delete(m.commitDone.tasks, taskID)
}
