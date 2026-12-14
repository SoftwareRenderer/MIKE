package exec

import (
	"context"
	"fmt"
	"strings"
	"time"

	"mike/backend/errs"
	"mike/backend/git"
	"mike/backend/types"
	"mike/pkg/logging"
	"mike/pkg/subproc"
)

// The two ceilings below bound the network a push-mode click makes. A cancelled context is what kills the
// child; git.GitWaitDelay only closes its output pipes. Neither call runs on the request's context: the same
// code runs from the executor's loop, where no request is waiting.
const (
	pushFetchTimeout = 20 * time.Second
	pushTimeout      = 60 * time.Second
)

// PushesInsteadOfMerge answers how a finished task's work leaves the repository. The project decides; the
// task's shape decides whether that answer applies to it. A child's work lands on its parent's branch, which
// the parent publishes with its own click, so push mode never redirects a subtask into publishing its own
// branch. docs/commit-and-done.md → The push lane.
func (m *mergeOrchestrator) PushesInsteadOfMerge(projectID string, task *types.Task) bool {
	project, err := m.store.GetProject(projectID)
	if err != nil {
		return false
	}
	return m.pushesInsteadOfMerge(project, task)
}

func (m *mergeOrchestrator) pushesInsteadOfMerge(project *types.Project, task *types.Task) bool {
	return project != nil && task != nil && task.ParentTaskID == "" && project.PushInsteadOfMerge
}

// PushBranch publishes the task's branch to the remote. It replaces the merge into the base branch and keeps
// the half of it that still matters: the base branch is caught up into the task first, so the review that
// follows carries what the remote already holds. A conflict found by that catch-up is left flagged for the
// resolver, exactly as a merge conflict is, and no branch is published over it.
//
// Nothing is forced, and no remote is created: a project without an origin is refused in git's own words.
func (m *mergeOrchestrator) PushBranch(projectID, taskID string, task *types.Task, project *types.Project) error {
	taskBranch := task.Branch
	if taskBranch == "" {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("no task branch set, nothing to publish")
		return nil
	}

	// A branch that no longer resolves is a skipped push, not a failure; a stale branch under the same slug
	// is tried first.
	if !m.branchExists(projectID, taskBranch) {
		if recovered := m.recoverMissingBranch(projectID, taskID, taskBranch); recovered != "" {
			taskBranch = recovered
		}
		if taskBranch == "" || !m.branchExists(projectID, taskBranch) {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("branch %q is not a valid commit, skipping the push", task.Branch)
			return nil
		}
	}

	base, err := m.baseBranchForPush(projectID, task)
	if err != nil {
		return mergeFault("read the project's base branch", err)
	}

	// The catch-up reads the base branch as the remote holds it, because what the person must not redo is
	// what someone else already published. A remote that will not answer costs that and nothing more: the
	// local base branch still catches the task up.
	catchUp := base
	if m.fetchBaseBranch(projectID, base) {
		catchUp = git.RemoteName + "/" + base
	} else {
		m.logSystemMessage(taskID, task.CurrentThreadID, "warning",
			fmt.Sprintf("Could not read %s from %s — the task branch caught up with the local %s instead.", base, git.RemoteName, base))
	}
	if syncErr := m.syncTargetIntoTask(projectID, taskID, catchUp, taskBranch, task); syncErr != nil {
		return mergeFault(fmt.Sprintf("merge %s into the task branch %s", catchUp, taskBranch), syncErr)
	}
	if latest, err := m.store.GetTaskByID(taskID); err == nil && latest != nil {
		task = latest
	}
	if task.HasMergeConflict {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("catch-up has merge conflict, skipping the push")
		return nil
	}

	out, err := m.runPush(projectID, project.Path, taskBranch)
	if err != nil {
		// The remote's own words are the diagnosis of a repository the person owns, so they stay with the
		// refusal — bounded here, and in full in the log.
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("push %s to %s failed: %v: %s", taskBranch, git.RemoteName, err, out)
		return errs.Conflict(fmt.Sprintf("pushing %s to %s failed: %s", taskBranch, git.RemoteName,
			subproc.Summarize([]byte(out), subproc.AnswerMax)))
	}

	m.logPushComplete(taskID, task.CurrentThreadID, taskBranch)
	m.draftPullRequest(projectID, task, project, taskBranch, base)
	return nil
}

// baseBranchForPush answers which branch the task is based on. ResolveMergeTarget gives the same answer the
// merge path uses; a project that cannot name one falls back to what its checkout holds.
func (m *mergeOrchestrator) baseBranchForPush(projectID string, task *types.Task) (string, error) {
	if base := strings.TrimSpace(m.ResolveMergeTarget(projectID, task)); base != "" {
		return base, nil
	}
	head, err := m.worktreeMgr.GitRunInProjectOutput(projectID, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	head = strings.TrimSpace(head)
	if head == "" || head == "HEAD" {
		return "", errs.Conflict("the project's checkout is detached, so this task has no base branch to catch up with")
	}
	return head, nil
}

// fetchBaseBranch moves refs/remotes/origin/<base> to what the remote holds, and answers whether it got
// there. The explicit refspec is what makes the tracking ref move whichever fetch refspec the clone carries.
// A failed fetch refuses nothing: the caller falls back to the local base branch.
func (m *mergeOrchestrator) fetchBaseBranch(projectID, base string) bool {
	project, err := m.store.GetProject(projectID)
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), pushFetchTimeout)
	defer cancel()

	cmd := git.CommandContext(ctx, "", "-C", project.Path, "fetch", "--end-of-options", git.RemoteName,
		"+refs/heads/"+base+":refs/remotes/"+git.RemoteName+"/"+base)
	out, err := cmd.CombinedOutput()
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, "").With(logging.ProjectID, projectID).Warnf(
			"fetch of %s from %s failed: %v: %s", base, git.RemoteName, err, subproc.Summarize(out, subproc.AnswerMax))
		return false
	}
	return git.Command(project.Path, "rev-parse", "--verify", "--quiet", "refs/remotes/"+git.RemoteName+"/"+base).Run() == nil
}

// runPush publishes one branch under its own name. The refspec is written both ways so a branch created
// here lands where the person will look for it, and never beside a name the remote chose for it.
func (m *mergeOrchestrator) runPush(projectID, projectPath, taskBranch string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
	defer cancel()
	cmd := git.CommandContext(ctx, "", "-C", projectPath, "push", "--end-of-options", git.RemoteName,
		"refs/heads/"+taskBranch+":refs/heads/"+taskBranch)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// logPushComplete announces a published branch. Nothing merged: the review that follows the push happens on
// the remote, and the base branch still holds whatever it held.
func (m *mergeOrchestrator) logPushComplete(taskID, threadID, taskBranch string) {
	m.persistAndBroadcastMergeMessage(taskID, threadID,
		fmt.Sprintf("Branch %s pushed to %s", taskBranch, git.RemoteName), "Pushed", false)
}
