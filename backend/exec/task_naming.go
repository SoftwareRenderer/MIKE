package exec

// A task carries two names, and one Utility request asks for both: the title on the board, and the words
// on its git branch. Nothing here is on a turn's path — the branch exists when the worktree does, this
// answers whenever the provider gets to it, and the name reaches git only through tryApplyBranchName.

import (
	"context"
	"fmt"
	"strings"
	"time"
	"uuid"

	"mike/backend/types"

	"mike/pkg/logging"
)

const (
	// namingMaxTokens bounds the answer: the title line plus a name of types.BranchNameMaxWords words.
	namingMaxTokens = 64
	// namingTimeout does not bound anything the person waits on. A provider that never answers leaves the
	// task the names it was given at creation.
	namingTimeout = 30 * time.Second
)

// namingSystemPrompt states the word limit with types.BranchNameMaxWords, the constant parseTaskNames
// judges the answer by, so what is asked for and what is accepted cannot disagree.
func namingSystemPrompt() string {
	return fmt.Sprintf("Name this coding task in exactly two lines and nothing else.\n"+
		"Line 1: a short title, at most 50 characters, no quotes and no explanation.\n"+
		"Line 2: the words for its git branch, at most %d words, written in lower-case letters, digits and hyphens.",
		types.BranchNameMaxWords)
}

// parseTaskNames reads the two lines namingSystemPrompt asks for, and judges them apart: a title that came
// and a name that did not leaves the title landed and the branch named by the task ID. Only the second line
// can name the branch — a one-line answer is the title, because the prompt asks for the title first. The
// line is accepted or refused by types.BranchNameSlug alone; it is never shortened.
func parseTaskNames(answer string) (title, branchSlug string) {
	line, rest, _ := strings.Cut(strings.TrimSpace(answer), "\n")
	return strings.TrimSpace(line), types.BranchNameSlug(rest)
}

// NameTaskAsync asks for the task's two names and lands whichever half it can. The board's create route and
// the model's create_task tool both come through here, so a task is named the same way whoever asked.
func (te *TaskExecutor) NameTaskAsync(projectID, taskID string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), namingTimeout)
		defer cancel()
		te.nameTask(ctx, projectID, taskID)
	}()
}

// nameTask is the request and what lands from its answer. Every exit goes through finishNaming, so a
// provider that never answers cannot leave the task showing "title coming".
func (te *TaskExecutor) nameTask(ctx context.Context, projectID, taskID string) {
	task, err := te.store.Task(projectID, taskID)
	if err != nil {
		logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("naming skipped: %v", err)
		te.finishNaming(projectID, taskID)
		return
	}

	// The same routing as a commit message, a checkpoint label or a summary: the Utility provider, falling
	// back to the task's own pair.
	serverURL, modelName := te.ResolveUtilityTarget(task)
	if serverURL == "" || modelName == "" {
		logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("naming skipped: no LLM config on task")
		te.finishNaming(projectID, taskID)
		return
	}

	maxTokens := namingMaxTokens
	messages := []types.ChatMessage{
		{Role: "system", Content: namingSystemPrompt()},
		{Role: "user", Content: task.Prompt},
	}
	usage, answer, err := te.ChatCompletion(ctx, serverURL, modelName, messages,
		&ChatCompletionOpts{MaxTokens: &maxTokens, ReasoningEffort: "off"})
	te.PriceCall(taskID, serverURL, modelName, usage)
	if err != nil {
		logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("naming call failed: %v", err)
		te.finishNaming(projectID, taskID)
		return
	}

	title, branchSlug := parseTaskNames(answer)
	if title == "" && branchSlug == "" {
		logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("nothing usable in the naming answer")
		te.finishNaming(projectID, taskID)
		return
	}
	te.recordNamingUsage(task, usage, serverURL, modelName, title, branchSlug)

	// The title belongs to the spinner: a task created with a prompt short enough to be its own title never
	// asked, and an answer arriving now would replace words the person typed.
	if title != "" && task.TitleGenerating {
		if err := te.store.SetTaskTitle(projectID, taskID, title); err != nil {
			logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("title update failed: %v", err)
		} else {
			logging.For(logging.Generate).With(logging.TaskID, taskID).Infof("title updated to: %q", title)
		}
	}

	if branchSlug != "" {
		if err := te.store.SetTaskBranchName(projectID, taskID, branchSlug); err != nil {
			logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("branch name update failed: %v", err)
		} else {
			// The answer arriving is itself a safe point. Why a refused rename was refused is tryApplyBranchName's
			// log line.
			te.merge.tryApplyBranchName(projectID, taskID)
		}
	}

	te.finishNaming(projectID, taskID)
}

// recordNamingUsage writes the call's cost as a message row. The role is "title" because that is the role
// project stats count and the chat transcript hides, and this remains the one naming call however many
// names it answered with.
func (te *TaskExecutor) recordNamingUsage(task *types.Task, usage *types.ChatUsage, serverURL, modelName, title, branchSlug string) {
	if usage == nil || te.configStore == nil {
		return
	}
	if title == "" {
		title = branchSlug
	}
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID:              uuid.New().String(),
		TaskID:          task.ID,
		ThreadID:        task.CurrentThreadID,
		Role:            "title",
		Content:         title,
		ModelName:       modelName,
		ProviderName:    te.configStore.ProviderIDByURL(serverURL),
		PromptTokens:    usage.PromptTokens,
		PredictedTokens: usage.CompletionTokens,
		CacheTokens:     usage.PromptTokensDetails.CachedTokens,
		PromptMs:        int(usage.PromptMs),
		PredictedMs:     int(usage.PredictedMs),
		CreatedAt:       time.Now().UTC(),
	}); err != nil {
		logging.For(logging.Generate).With(logging.TaskID, task.ID).Warnf("failed to store usage message: %v", err)
	}
}

// finishNaming ends the request: it clears the spinner if it was set, then shows the row as it now stands —
// including the case where only the branch name landed, which is the one frame carrying it.
func (te *TaskExecutor) finishNaming(projectID, taskID string) {
	if task, err := te.store.Task(projectID, taskID); err == nil {
		if task.TitleGenerating {
			if err := te.store.ClearTitleGenerating(projectID, taskID); err != nil {
				logging.For(logging.Generate).With(logging.TaskID, taskID).Warnf("finish update failed: %v", err)
				return
			}
		}
		if te.appStreamMgr != nil {
			te.appStreamMgr.BroadcastTaskUpdated(projectID, task)
		}
	}
}
