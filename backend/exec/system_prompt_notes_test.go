package exec

import (
	"strings"
	"testing"

	"mike/backend/types"
)

// Notes guidance is delivered by the pre-compaction user hint, not by the main system prompt.
func TestComposeSystemPrompt_OmitsNotesInstruction(t *testing.T) {
	chdirRepoRoot(t)
	task := &types.Task{ID: "frost-amber-quartz", OperatingMode: types.ModeAct}

	prompt := composeSystemPrompt(task, "/host/worktree", promptScope{projectName: "proj"}, "S")
	if strings.Contains(prompt, "Task notes:") || strings.Contains(prompt, "/tmp/notes_") {
		t.Errorf("the main prompt contains the pre-compaction notes instruction:\n%s", prompt)
	}
}
