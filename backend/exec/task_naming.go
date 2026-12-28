package exec

// A task carries two names, and one Utility request asks for both: the title on the board, and the words
// on its git branch. Nothing here is on a turn's path — the branch exists when the worktree does, this
// answers whenever the provider gets to it, and the name reaches git only through tryApplyBranchName.

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"mike/backend/types"

	"mike/pkg/logging"
)

const (
	// namingMaxTokens bounds the answer: the title line plus a name of types.BranchNameMaxWords words.
	namingMaxTokens = 64
	// namingTitleMaxChars is the title budget shared by the prompt and the parser.
	namingTitleMaxChars = 50
	// namingTimeout does not bound anything the person waits on. A provider that never answers leaves the
	// task the names it was given at creation.
	namingTimeout = 30 * time.Second
)

// namingSystemPrompt states the title and word limits with the constants parseTaskNames judges the answer
// by, so what is asked for and what is accepted cannot disagree.
func namingSystemPrompt() string {
	return fmt.Sprintf(`Return exactly two lines and nothing else.
Line 1: a short task title, at most %d characters.
Line 2: a git branch name of at most %d words, using lowercase letters, digits, and hyphens.
Do not add "Label", "Line", "Title", "Branch", numbering, bullets, quotes, or explanations.

Example:
Review file for accuracy
file-accuracy-review`, namingTitleMaxChars, types.BranchNameMaxWords)
}

// namingPrefixRE removes model-added labels, including numbered forms such as "Label #1:".
var namingPrefixRE = regexp.MustCompile(`(?i)^(?:label[ \t]*#[ \t]*[0-9]*[ \t]*:?|label[ \t]*:|title[ \t]*:|branch[ \t]*:)[ \t]*`)

func trimNamingPrefix(line string) string {
	line = strings.TrimSpace(line)
	return strings.TrimSpace(namingPrefixRE.ReplaceAllString(line, ""))
}

// parseTaskNames reads the two lines namingSystemPrompt asks for, and judges them apart. A title is accepted
// only when it is at most namingTitleMaxChars runes and is not already a lowercase hyphenated slug. Rejecting
// a title does not reject a valid branch name. A lone exact branch slug is the branch name, not a title.
// Branch lines are accepted or refused by types.BranchNameSlug alone and are never shortened.
func parseTaskNames(answer string) (title, branchSlug string) {
	line, rest, found := strings.Cut(strings.TrimSpace(answer), "\n")
	title = trimNamingPrefix(line)
	rest = trimNamingPrefix(rest)
	if !found && isKebabCaseTitle(title) {
		if slug := types.BranchNameSlug(title); slug == title {
			return "", slug
		}
	}
	if utf8.RuneCountInString(title) > namingTitleMaxChars || isKebabCaseTitle(title) {
		title = ""
	}
	return title, types.BranchNameSlug(rest)
}

// isKebabCaseTitle reports whether title is already a lowercase hyphenated slug. Slugify is used instead of
// BranchNameSlug so the branch's word and length limits do not become title rules.
func isKebabCaseTitle(title string) bool {
	return strings.Contains(title, "-") && types.Slugify(title, 0) == title
}

// NameTaskAsync asks for the task's two names and lands whichever half it can. The board's create route and
// the model's create_task tool both come through here, so a task is named the same way whoever asked.
func (te *TaskExecutor) NameTaskAsync(projectID, taskID string) {
	go func() {
		ctx, cancel := detachedTimeout(te.detached, namingTimeout)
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
