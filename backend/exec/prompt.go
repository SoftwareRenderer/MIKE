package exec

import (
	"mike/backend/llama"
	"mike/backend/prompts"
	"mike/backend/sandbox"
	"mike/backend/types"
)

// promptScope decides whether the prompt points at container paths or host paths.
type promptScope struct {
	projectName    string
	projectPath    string
	sandboxEnabled bool
}

// promptScopeOf gives the scope a project row decides; a missing row has no project skills.
func promptScopeOf(project *types.Project) promptScope {
	if project == nil {
		return promptScope{}
	}
	return promptScope{projectName: project.Name, projectPath: project.Path, sandboxEnabled: project.SandboxEnabled}
}

// promptScope reports the setup's own sandbox decision, not the row's.
func (s *taskExecSetup) promptScope() promptScope {
	scope := promptScopeOf(s.project)
	scope.sandboxEnabled = s.sandboxEnabled
	return scope
}

func skillRoots(scope promptScope) []prompts.SkillRoot {
	// A Prefix the container did not mount names a file the agent cannot open.
	roots := []prompts.SkillRoot{
		{Dir: prompts.SkillsDir(), Prefix: sandbox.SkillsMount, Origin: prompts.SkillOriginBundled},
		{Dir: prompts.ProjectSkillsDir(scope.projectPath), Prefix: sandbox.ProjectSkillsMount, Origin: prompts.SkillOriginProject},
	}
	// A host task reads the host directory, so it gets no prefix.
	scanned := make([]prompts.SkillRoot, 0, len(roots))
	for _, root := range roots {
		if root.Dir == "" {
			continue
		}
		if !scope.sandboxEnabled {
			root.Prefix = ""
		}
		scanned = append(scanned, root)
	}
	return scanned
}

// composeSystemPrompt builds a task's system prompt, embedding the most recent conversation summary, which
// is empty for a task that was never summarized.
func composeSystemPrompt(task *types.Task, worktreePath string, scope promptScope, summary string) string {
	cwd := worktreePath
	if scope.sandboxEnabled {
		cwd = sandbox.MountPath(scope.projectName)
	}
	return llama.BuildSystemPrompt(task.ID, worktreePath, cwd, summary, skillRoots(scope), task.OperatingMode, task.CreatedAt)
}

// mergeConflictData is what the conflict prompt is built from: the two branches the merge joined, what
// the person was asked for, and what the run said while working on it. The conflicted files come from the
// caller, because the tree that conflicted is not always the task's own worktree.
func (te *TaskExecutor) mergeConflictData(task *types.Task, projectID string, conflictedFiles []string) prompts.MergeConflictData {
	return prompts.MergeConflictData{
		TaskBranch:      task.Branch,
		TargetBranch:    te.merge.ResolveMergeTarget(projectID, task),
		ReviewContext:   te.ReviewContextFor(task),
		TaskTitle:       task.Title,
		TaskDescription: task.Prompt,
		ConflictedFiles: conflictedFiles,
	}
}

// buildMessagesFromDB loads persisted messages and builds the system prompt. The summary in effect comes
// out of the rebuilt conversation, so it is read by the one rule (extractPrevSummary) rather than by a
// second walk over the stored rows.
func buildMessagesFromDB(task *types.Task, taskMsgs []types.TaskMessage, worktreePath string, scope promptScope) []types.ChatMessage {
	// One rebuild path serves every consumer of persisted rows (see groupTaskMessages): the conversation —
	// tool calls with their assistant row, tool results right after, advisories under their own role —
	// with the system prompt in front, carrying that conversation's summary.
	conversation := groupTaskMessages(taskMsgs)
	prompt := composeSystemPrompt(task, worktreePath, scope, extractPrevSummary(conversation))
	return append([]types.ChatMessage{{Role: "system", Content: prompt}}, conversation...)
}
