package server

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/git"
	"mike/backend/testutil/testgit"
)

// stashWork writes one change, stages it, and stashes it under MIKE's own label, as the executor does.
func stashWork(t *testing.T, dir, label string) {
	t.Helper()
	writeTestFile(t, filepath.Join(dir, "change.txt"), label+"\n")
	testgit.Git(t, dir, "add", "change.txt")
	testgit.Git(t, dir, "stash", "push", "-u", "-m", label)
}

// stashProject is a project with one task and a repo to hold stash entries for it.
func stashProject(t *testing.T) (*Server, string, string, string) {
	t.Helper()
	s := testServer(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Test\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	initGitRepo(t, dir)

	projID := createProjectRow(t, s, "stash-cleanup-test", dir)

	taskReq := testRequest("POST", "/api/projects/"+projID+"/tasks", map[string]any{"prompt": "test task"})
	taskRR := testResponseAuth(t, s, taskReq)
	if taskRR.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", taskRR.Code, taskRR.Body.String())
	}
	return s, projID, mustJSON[map[string]any](t, taskRR.Body)["id"].(string), dir
}

// gitListStashes returns the stash subjects of a git repo. The %gs format answers the stash message
// itself.
func gitListStashes(t *testing.T, dir string) []string {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "stash", "list", "--format=%gs")
	out, err := cmd.Output()
	if err != nil {
		return nil // no stashes
	}
	var subjects []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			subjects = append(subjects, line)
		}
	}
	return subjects
}

// TestTaskDeleteDropsItsStashEntries deletes every stash entry labelled for the task and keeps every
// other task's. The sweep reads the task ID out of the label, so it also runs for a task that never got a
// branch; a sweep keyed on task.branch would leave these entries behind.
func TestTaskDeleteDropsItsStashEntries(t *testing.T) {
	t.Run("switch_and_fork_labels", func(t *testing.T) {
		s, projID, taskID, dir := stashProject(t)

		stashWork(t, dir, git.StashMessageForSwitch(taskID))
		stashWork(t, dir, git.StashMessageForFork(taskID))
		const otherTaskID = "other-task-xyz"
		stashWork(t, dir, git.StashMessageForSwitch(otherTaskID))

		if got := gitListStashes(t, dir); len(got) != 3 {
			t.Fatalf("expected 3 stashes before delete, got %d: %v", len(got), got)
		}

		rr := testResponseAuth(t, s, testRequest("DELETE", "/api/projects/"+projID+"/tasks/"+taskID, nil))
		if rr.Code != http.StatusNoContent {
			t.Fatalf("delete task: expected 204, got %d %s", rr.Code, rr.Body.String())
		}

		var foundOther bool
		for _, subject := range gitListStashes(t, dir) {
			if strings.Contains(subject, taskID) {
				t.Errorf("stash for deleted task %s should be gone, found: %s", taskID, subject)
			}
			if strings.Contains(subject, otherTaskID) {
				foundOther = true
			}
		}
		if !foundOther {
			t.Errorf("the other task's stash went with this deletion")
		}
	})

	t.Run("legacy_checkpoint_labels", func(t *testing.T) {
		s, projID, taskID, dir := stashProject(t)

		// The task has started, so it has a branch — the label a checkpoint left carries it.
		branchName := "task/" + taskID
		testgit.Git(t, dir, "branch", branchName)
		task, _ := s.store.GetTask(projID, taskID)
		task.Branch = branchName
		if err := s.store.UpdateTask(task); err != nil {
			t.Fatalf("record the branch: %v", err)
		}

		// Written the way backend/git/snapshots.go labelled entries before snapshots became pinned
		// refs. The label is spelled out instead of built by a helper: real repositories hold these
		// entries, and the sweep must keep matching them whatever the current code calls its labels.
		for _, body := range []string{"checkpoint1", "checkpoint2"} {
			writeTestFile(t, filepath.Join(dir, "change.txt"), body+"\n")
			testgit.Git(t, dir, "add", "change.txt")
			hash := testgit.GitOutput(t, dir, "stash", "create")
			testgit.Git(t, dir, "stash", "store", "-m",
				"On "+branchName+": mike-checkpoint-"+taskID, hash)
		}
		if got := gitListStashes(t, dir); len(got) < 2 {
			t.Fatalf("expected at least 2 stashes before delete, got %d: %v", len(got), got)
		}

		rr := testResponseAuth(t, s, testRequest("DELETE", "/api/projects/"+projID+"/tasks/"+taskID, nil))
		if rr.Code != http.StatusNoContent {
			t.Fatalf("delete task: expected 204, got %d %s", rr.Code, rr.Body.String())
		}
		for _, subject := range gitListStashes(t, dir) {
			if strings.Contains(subject, taskID) {
				t.Errorf("checkpoint stash for task %s should be gone, found: %s", taskID, subject)
			}
		}
	})

	t.Run("a_task_that_never_started", func(t *testing.T) {
		s, projID, taskID, dir := stashProject(t)

		stashWork(t, dir, git.StashMessageForSwitch(taskID))
		if got := gitListStashes(t, dir); len(got) != 1 {
			t.Fatalf("expected 1 stash before delete, got %d: %v", len(got), got)
		}

		rr := testResponseAuth(t, s, testRequest("DELETE", "/api/projects/"+projID+"/tasks/"+taskID, nil))
		if rr.Code != http.StatusNoContent {
			t.Fatalf("delete task: expected 204, got %d %s", rr.Code, rr.Body.String())
		}
		if got := gitListStashes(t, dir); len(got) != 0 {
			t.Errorf("expected 0 stashes after delete, got %d: %v", len(got), got)
		}
	})
}
