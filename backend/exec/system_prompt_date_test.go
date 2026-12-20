package exec

import (
	"strings"
	"testing"
	"time"

	"mike/backend/types"
)

// The prompt dates the task's work by the task row, not by the clock of whichever call rendered it, so
// a run resumed after midnight — or after a week — keeps telling the model the day the work began.
func TestComposeSystemPrompt_DatesTheTaskFromItsRow(t *testing.T) {
	chdirRepoRoot(t)

	created := time.Now().UTC().AddDate(0, 0, -40)
	task := &types.Task{OperatingMode: types.ModeAct, CreatedAt: created}

	prompt := composeSystemPrompt(task, "/host/worktree", promptScope{projectName: "proj"}, "S")
	if want := "Task creation date: " + created.Format("2006-01-02"); !strings.Contains(prompt, want) {
		t.Errorf("the prompt does not carry the task's creation date %q:\n%s", want, prompt)
	}
}
