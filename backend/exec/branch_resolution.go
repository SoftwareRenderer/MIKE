package exec

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"mike/backend/errs"
	"mike/backend/git"
	"mike/backend/types"

	"mike/pkg/logging"
)

// resolveExistingBranch resolves a parent branch while serializing delivery and renames.
// A conflict means no recoverable branch; other git failures remain errors.
func (m *mergeOrchestrator) resolveExistingBranch(projectID string, task *types.Task) (string, error) {
	project, err := m.store.Project(projectID)
	if err != nil {
		return "", err
	}
	release := m.branchMu.Lock(projectID)
	defer release()
	return m.resolveExistingBranchLocked(project, task)
}

func (m *mergeOrchestrator) resolveExistingBranchLocked(project *types.Project, task *types.Task) (string, error) {
	branch, err := m.branchToDeliverLocked(project, task.ID, task)
	if errs.IsConflict(err) {
		return "", nil
	}
	return branch, err
}

// reconcileTaskBranch updates the task and task-named threads; fork branches keep their own names.
// Empty Main branches inherit the task branch.
func (m *mergeOrchestrator) reconcileTaskBranch(projectID, taskID, to string, stale *types.Task, task *types.Task) (*types.Task, error) {
	current, err := m.store.Task(projectID, taskID)
	if err != nil {
		return nil, err
	}
	if current.Branch == "" || !strings.HasPrefix(current.Branch, types.TaskBranchPrefix) {
		if task != nil {
			*task = *current
		}
		return current, nil
	}

	threads, err := m.store.ThreadsByTask(taskID)
	if err != nil {
		return nil, err
	}
	from := make(map[string]bool)
	add := func(branch string) {
		if branch != "" && branch != to && strings.HasPrefix(branch, types.TaskBranchPrefix) {
			from[branch] = true
		}
	}
	add(current.Branch)
	if stale != nil {
		add(stale.Branch)
	}
	mainNeedsRepair := false
	for _, thread := range threads {
		add(thread.GitBranch)
		if thread.Name == "Main" && thread.ParentThreadID == "" && thread.GitBranch != to &&
			(thread.GitBranch == "" || strings.HasPrefix(thread.GitBranch, types.TaskBranchPrefix)) {
			mainNeedsRepair = true
		}
	}

	if len(from) > 0 || mainNeedsRepair {
		old := make([]string, 0, len(from))
		for branch := range from {
			old = append(old, branch)
		}
		moved, err := m.store.ReconcileTaskBranch(projectID, taskID, old, to)
		if err != nil {
			return nil, err
		}
		if !moved {
			latest, err := m.store.Task(projectID, taskID)
			if err != nil {
				return nil, err
			}
			if latest.Branch != to {
				return nil, errs.Conflict(fmt.Sprintf("task branch changed from %s to %s while it was being reconciled", current.Branch, latest.Branch))
			}
		}
		current, err = m.store.Task(projectID, taskID)
		if err != nil {
			return nil, err
		}
		if m.appStreamMgr != nil {
			m.appStreamMgr.BroadcastTaskUpdated(projectID, current)
		}
	}
	if task != nil {
		*task = *current
	}
	return current, nil
}

// ownedBranchCandidates lists owned exact names and validated collision tails in recovery order.
func (m *mergeOrchestrator) ownedBranchCandidates(projectID string, task *types.Task) ([]string, error) {
	branches, err := m.worktreeMgr.ListProjectBranches(projectID, types.TaskBranchPrefix)
	if err != nil {
		return nil, err
	}
	existing := make(map[string]bool, len(branches))
	for _, branch := range branches {
		existing[branch] = true
	}

	var candidates []string
	seen := make(map[string]bool)
	add := func(branch string) {
		if branch == "" || seen[branch] {
			return
		}
		seen[branch] = true
		candidates = append(candidates, branch)
	}
	addBase := func(base string) {
		if existing[base] {
			add(base)
		}
		var tailed []string
		for _, branch := range branches {
			if branch != base && types.TaskBranchMatchesBase(branch, base) {
				tailed = append(tailed, branch)
			}
		}
		sort.Slice(tailed, func(i, j int) bool {
			left, right := m.branchCommitTime(projectID, tailed[i]), m.branchCommitTime(projectID, tailed[j])
			if left != right {
				return left > right
			}
			return tailed[i] < tailed[j]
		})
		for _, branch := range tailed {
			add(branch)
		}
	}

	bases := types.TaskBranchBases(task)
	if len(bases) > 0 {
		addBase(bases[0])
	}
	modelBase := ""
	if task != nil && task.BranchName != "" {
		modelBase = types.TaskBranchPrefix + task.BranchName
		addBase(modelBase)
	}
	// Task-named threads provide evidence for row-first renames; thread/<id> forks do not.
	threads, err := m.store.ThreadsByTask(task.ID)
	if err != nil {
		return nil, err
	}
	for _, thread := range threads {
		if existing[thread.GitBranch] && strings.HasPrefix(thread.GitBranch, types.TaskBranchPrefix) {
			add(thread.GitBranch)
		}
	}
	for _, base := range bases {
		if base == bases[0] || base == modelBase {
			continue
		}
		addBase(base)
	}
	return candidates, nil
}

func (m *mergeOrchestrator) branchCommitTime(projectID, branch string) int64 {
	out, err := m.worktreeMgr.GitRunInProjectOutput(projectID, "log", "-1", "--format=%ct", branch)
	if err != nil {
		return 0
	}
	stamp, err := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	if err != nil {
		return 0
	}
	return stamp
}

func (m *mergeOrchestrator) branchState(projectID, branch string) (bool, error) {
	out, err := m.worktreeMgr.GitRunInProjectOutput(projectID, "rev-parse", "--verify", branch)
	if err == nil {
		return true, nil
	}
	if git.GitNamesNothing(string(out)) {
		return false, nil
	}
	return false, fmt.Errorf("read branch %s: %s (%w)", branch, strings.TrimSpace(string(out)), err)
}

// ownedBranchAvailable reports whether candidate is owned and unclaimed by another task.
func (m *mergeOrchestrator) ownedBranchAvailable(projectID string, task *types.Task, candidate string) (bool, error) {
	candidates, err := m.ownedBranchCandidates(projectID, task)
	if err != nil {
		return false, err
	}
	for _, owned := range candidates {
		if owned != candidate {
			continue
		}
		_, held, err := m.store.TaskHoldingBranch(projectID, candidate, task.ID)
		return !held, err
	}
	return false, nil
}

// firstOwnedBranch returns the first existing candidate connected to the missing name.
func (m *mergeOrchestrator) firstOwnedBranch(projectID string, task *types.Task, exclude ...string) (string, error) {
	candidates, err := m.ownedBranchCandidates(projectID, task)
	if err != nil {
		return "", err
	}
	threads, err := m.store.ThreadsByTask(task.ID)
	if err != nil {
		return "", err
	}
	threadBranches := make(map[string]bool, len(threads))
	for _, thread := range threads {
		if strings.HasPrefix(thread.GitBranch, types.TaskBranchPrefix) {
			threadBranches[thread.GitBranch] = true
		}
	}
	skip := make(map[string]bool, len(exclude))
	for _, branch := range exclude {
		skip[branch] = true
	}
	for _, candidate := range candidates {
		if skip[candidate] {
			continue
		}
		related, err := m.recoveryCandidateRelated(projectID, task.ID, task.Branch, task, candidate, threadBranches)
		if err != nil {
			return "", err
		}
		if !related {
			continue
		}
		available, err := m.ownedBranchAvailable(projectID, task, candidate)
		if err != nil {
			return "", err
		}
		if available {
			return candidate, nil
		}
	}
	return "", nil
}

// Recovery must not adopt an unrelated task branch.
func (m *mergeOrchestrator) recoverOwnedBranch(projectID, taskID, missingBranch string) (string, error) {
	current, err := m.store.Task(projectID, taskID)
	if err != nil {
		return "", err
	}
	if current.Branch == "" || !strings.HasPrefix(current.Branch, types.TaskBranchPrefix) {
		return "", nil
	}
	candidates, err := m.ownedBranchCandidates(projectID, current)
	if err != nil {
		return "", err
	}
	threads, err := m.store.ThreadsByTask(taskID)
	if err != nil {
		return "", err
	}
	threadBranches := make(map[string]bool, len(threads))
	for _, thread := range threads {
		if strings.HasPrefix(thread.GitBranch, types.TaskBranchPrefix) {
			threadBranches[thread.GitBranch] = true
		}
	}
	for _, candidate := range candidates {
		if candidate == missingBranch || candidate == current.Branch {
			continue
		}
		related, err := m.recoveryCandidateRelated(projectID, taskID, missingBranch, current, candidate, threadBranches)
		if err != nil {
			return "", err
		}
		if !related {
			continue
		}
		_, held, err := m.store.TaskHoldingBranch(projectID, candidate, taskID)
		if err != nil {
			return "", err
		}
		if held {
			continue
		}
		reconciled, err := m.reconcileTaskBranch(projectID, taskID, candidate, nil, nil)
		if err != nil {
			return "", err
		}
		if reconciled.Branch == candidate {
			logging.For(logging.Merge).With(logging.TaskID, taskID).Warnf("recovered missing branch %q → %q", missingBranch, candidate)
			return candidate, nil
		}
	}
	return "", nil
}

// recoveryCandidateRelated rejects candidates unrelated to the missing rename.
func (m *mergeOrchestrator) recoveryCandidateRelated(projectID, taskID, missingBranch string, current *types.Task, candidate string, threadBranches map[string]bool) (bool, error) {
	if current.BranchName != "" {
		if candidate == types.TaskBranchPrefix+current.BranchName || threadBranches[candidate] {
			return true, nil
		}
	}
	if types.TaskBranchMatchesBase(candidate, missingBranch) || types.TaskBranchMatchesBase(missingBranch, candidate) {
		return true, nil
	}
	// Require both names to match the same owned base; a shared slug is ambiguous.
	for _, base := range types.TaskBranchBases(current) {
		if types.TaskBranchMatchesBase(candidate, base) && types.TaskBranchMatchesBase(missingBranch, base) {
			return true, nil
		}
	}
	related, _, err := m.store.TaskBranchRenamed(projectID, taskID, candidate, missingBranch)
	if err != nil || related {
		return related, err
	}
	related, _, err = m.store.TaskBranchRenamed(projectID, taskID, missingBranch, candidate)
	return related, err
}
