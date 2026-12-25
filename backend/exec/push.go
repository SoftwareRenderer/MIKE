package exec

import (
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

// maxAncestorWalk bounds the parent-chain walk: a chain naming its own descendant is broken data and must not
// spin here.
const maxAncestorWalk = 64

// PushesInsteadOfMerge answers how a finished task's work leaves the repository. The project decides; the
// task's shape decides whether that answer applies to it. A child's work lands on its parent's branch, which
// the parent publishes with its own click, so push mode never redirects a subtask into publishing its own
// branch. docs/commit-and-done.md → The push lane.
func (m *mergeOrchestrator) PushesInsteadOfMerge(projectID string, task *types.Task) bool {
	project, err := m.store.Project(projectID)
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
	release := m.branchMu.Lock(projectID)
	defer release()
	return m.pushBranchLocked(projectID, taskID, task, project)
}

func (m *mergeOrchestrator) pushBranchLocked(projectID, taskID string, task *types.Task, project *types.Project) error {
	if task == nil {
		var err error
		task, err = m.store.Task(projectID, taskID)
		if err != nil {
			return mergeFault("read the task", err)
		}
	}
	taskBranch, err := m.branchToDeliverLocked(project, taskID, task)
	if err != nil {
		return err
	}

	base, err := m.baseBranchForPush(projectID, task)
	if err != nil {
		return mergeFault("read the project's base branch", err)
	}

	// The catch-up reads the base branch as the remote holds it, because what the person must not redo is
	// what someone else already published. A remote that will not answer costs that and nothing more: the
	// local base branch still catches the task up.
	catchUp := base
	if _, ferr := m.fetchBranch(project, base); ferr == nil {
		catchUp = git.RemoteName + "/" + base
	} else {
		m.logSystemMessage(taskID, task.CurrentThreadID, "warning",
			fmt.Sprintf("Could not read %s from %s — the task branch caught up with the local %s instead.", base, git.RemoteName, base))
	}
	if syncErr := m.syncTargetIntoTask(projectID, taskID, catchUp, taskBranch, task); syncErr != nil {
		return mergeFault(fmt.Sprintf("merge %s into the task branch %s", catchUp, taskBranch), syncErr)
	}
	if latest, err := m.store.TaskByID(taskID); err == nil && latest != nil {
		task = latest
	}
	if task.HasMergeConflict {
		logging.For(logging.Merge).With(logging.TaskID, taskID).Infof("catch-up has merge conflict, skipping the push")
		return nil
	}

	// Read before the push: it asks whether the remote held the branch when this publish was asked for.
	publishedBefore := m.remoteCarriesBranch(project, taskBranch)

	out, err := m.runPush(project.Path, taskBranch)
	if err != nil {
		// The remote's own words are the diagnosis of a repository the person owns, so they stay with the
		// refusal — bounded here, and in full in the log.
		logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("push %s to %s failed: %v: %s", taskBranch, git.RemoteName, err, out)
		return errs.Conflict(fmt.Sprintf("pushing %s to %s failed: %s", taskBranch, git.RemoteName,
			subproc.Summarize([]byte(out), subproc.AnswerMax)))
	}

	m.logPushComplete(taskID, task.CurrentThreadID, taskBranch)
	// The first publish opened the draft pull request, and GitHub's refusal of a second would read as a failure
	// of this push.
	if !publishedBefore {
		m.draftPullRequest(projectID, task, project, taskBranch, base)
	}
	return nil
}

// doneAncestorChain returns the task's ancestors from its parent upward, and nothing when one of them is not
// done: that ancestor's own click carries every branch below it.
func (m *mergeOrchestrator) doneAncestorChain(task *types.Task) ([]*types.Task, error) {
	var chain []*types.Task
	for id := task.ParentTaskID; id != ""; {
		if len(chain) >= maxAncestorWalk {
			return nil, mergeFault("read the task's ancestry",
				fmt.Errorf("the parent chain of task %s does not end", task.ID))
		}
		ancestor, err := m.store.TaskByID(id)
		if err != nil {
			return nil, mergeFault("read the task's parent "+id, err)
		}
		if ancestor.Status != types.StatusDone {
			return nil, nil
		}
		chain = append(chain, ancestor)
		id = ancestor.ParentTaskID
	}
	return chain, nil
}

// remoteCarriesBranch answers whether the remote already publishes branch, as the last fetch saw it.
func (m *mergeOrchestrator) remoteCarriesBranch(project *types.Project, branch string) bool {
	return git.Command(project.Path, "rev-parse", "--verify", "--quiet",
		"refs/remotes/"+git.RemoteName+"/"+branch).Run() == nil
}

// remoteConfigured answers whether the repository has the remote at all. It is a local read, so a repository
// with nowhere to publish is told from a remote that is configured and silent, without a fetch to find out.
func (m *mergeOrchestrator) remoteConfigured(project *types.Project) bool {
	_, err := git.Command(project.Path, "remote", "get-url", git.RemoteName).CombinedOutput()
	return err == nil
}

// remoteAwaitsWork answers whether the remote's copy of published lacks what these branches carry. The fetch is
// the only reading that counts: a remote-tracking ref as it stands says what some earlier fetch saw. Git's three
// answers are told apart — the name exists, the name is absent, the remote does not answer — and the last one
// is treated as waiting, because a publish that did not run may never be reported as delivered. A repository
// with no remote awaits nothing, and is asked before the fetch.
func (m *mergeOrchestrator) remoteAwaitsWork(project *types.Project, published string, branches []string) bool {
	if published == "" || !m.remoteConfigured(project) {
		return false
	}
	out, err := m.fetchBranch(project, published)
	if err != nil {
		if git.GitSaysNoSuchRef(out) {
			return false
		}
		logging.For(logging.Merge).With(logging.ProjectID, project.ID).Warnf(
			"could not read %s from %s: %v: %s — the publish will be attempted and the remote will answer",
			published, git.RemoteName, err, subproc.Summarize([]byte(out), subproc.AnswerMax))
		return true
	}
	tracking := git.RemoteName + "/" + published
	for _, branch := range branches {
		ahead, err := git.Command(project.Path, "rev-list", "--max-count=1",
			tracking+"..refs/heads/"+branch).CombinedOutput()
		if err != nil {
			logging.For(logging.Merge).With(logging.ProjectID, project.ID).Warnf(
				"could not read what %s holds of %s: %v", git.RemoteName, branch, err)
			return true
		}
		if strings.TrimSpace(string(ahead)) != "" {
			return true
		}
	}
	return false
}

// republishPublishedAncestors carries a subtask's finished work up to the branch the remote already holds: every
// ancestor already done merges the branch below into its own, and the topmost branch is published once. The
// parent's own publish click has already run, and a publish that did not run must not read as delivered. An
// ancestor that is not done stops the chain. docs/commit-and-done.md → The push lane.
func (m *mergeOrchestrator) republishPublishedAncestors(projectID string, task *types.Task, project *types.Project) error {
	if !project.PushInsteadOfMerge || task.ParentTaskID == "" {
		return nil
	}
	chain, err := m.doneAncestorChain(task)
	if err != nil || len(chain) == 0 {
		return err
	}
	// Resolve every ancestor before the remote walk while holding the project branch lock.
	for _, ancestor := range chain {
		if _, err := m.branchToDeliverLocked(project, ancestor.ID, ancestor); err != nil {
			return err
		}
	}
	root := chain[len(chain)-1]
	branches := make([]string, 0, len(chain))
	for _, ancestor := range chain {
		branches = append(branches, ancestor.Branch)
	}
	if !m.remoteAwaitsWork(project, root.Branch, branches) {
		return nil
	}
	for _, ancestor := range chain {
		if m.pushesInsteadOfMerge(project, ancestor) {
			if err := m.pushBranchLocked(projectID, ancestor.ID, ancestor, project); err != nil {
				return err
			}
			// The person clicked this task, so its thread names the branch that was published.
			m.logPushComplete(task.ID, task.CurrentThreadID, ancestor.Branch)
			return nil
		}
		if err := m.mergeBranchLocked(projectID, ancestor.ID, ancestor, false); err != nil {
			return err
		}
		latest, err := m.store.TaskByID(ancestor.ID)
		if err == nil && latest != nil && latest.HasMergeConflict {
			note := fmt.Sprintf("%s is still resolving a conflict, so %s was not published to %s",
				ancestor.Title, root.Branch, git.RemoteName)
			m.persistAndBroadcastMergeFailure(task.ID, task.CurrentThreadID, note, "Not pushed")
			return errs.Conflict(note)
		}
	}
	return nil
}

// baseBranchForPush answers which branch the task is based on. ResolveMergeTarget gives the same answer the
// merge path uses; a project that cannot name one falls back to what its checkout holds.
func (m *mergeOrchestrator) baseBranchForPush(projectID string, task *types.Task) (string, error) {
	if base := strings.TrimSpace(m.resolveMergeTargetLocked(projectID, task)); base != "" {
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

// fetchBranch moves refs/remotes/origin/<branch> to what the remote holds and returns what git said. The
// explicit refspec makes the tracking ref move whichever fetch refspec the clone carries; the failure text is
// what tells a name the remote does not have from a remote that will not answer.
func (m *mergeOrchestrator) fetchBranch(project *types.Project, branch string) (string, error) {
	ctx, cancel := detachedTimeout(m.detached, pushFetchTimeout)
	defer cancel()

	cmd := git.CommandContext(ctx, "", "-C", project.Path, "fetch", "--end-of-options", git.RemoteName,
		"+refs/heads/"+branch+":refs/remotes/"+git.RemoteName+"/"+branch)
	out, err := cmd.CombinedOutput()
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, "").With(logging.ProjectID, project.ID).Warnf(
			"fetch of %s from %s failed: %v: %s", branch, git.RemoteName, err, subproc.Summarize(out, subproc.AnswerMax))
	}
	return string(out), err
}

// runPush publishes one branch under its own name. The refspec is written both ways so a branch created
// here lands where the person will look for it, and never beside a name the remote chose for it.
func (m *mergeOrchestrator) runPush(projectPath, taskBranch string) (string, error) {
	ctx, cancel := detachedTimeout(m.detached, pushTimeout)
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
		fmt.Sprintf("Branch %s pushed to %s", taskBranch, git.RemoteName), "Pushed")
}
