package exec

import (
	"strings"
	"testing"

	"mike/backend/types"
)

// The notes file belongs to the stable task ID, independently of the worktree path.
func TestComposeSystemPrompt_NotesPathUsesTaskID(t *testing.T) {
	chdirRepoRoot(t)
	task := &types.Task{ID: "frost-amber-quartz", OperatingMode: types.ModeAct}

	prompt := composeSystemPrompt(task, "/host/worktree", promptScope{projectName: "proj"}, "S")
	const want = "Task notes: /tmp/notes_frost-amber-quartz.md"
	if !strings.Contains(prompt, want) {
		t.Errorf("the prompt does not carry the task's notes path %q:\n%s", want, prompt)
	}
}
