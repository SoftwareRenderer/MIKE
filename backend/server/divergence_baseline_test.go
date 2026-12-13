package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"mike/backend/testutil/testgit"
)

// TestTaskDiffFallbackDivergenceBaseline resolves a task's diff and commits against the commit where its
// branch diverged from the main branch, for the task whose branch exists with no recorded base_ref or
// base_commit — the parent branch created automatically for subtask merging. Changes merged into the branch
// stay visible.
func TestTaskDiffFallbackDivergenceBaseline(t *testing.T) {
	s := testServer(t)
	projID, _ := createTestProjectWithPath(t, s)

	taskID := createTestTask(t, s, projID, "parent task")

	// EnsureParentBranch() creates the branch and worktree from HEAD and records no base_ref or base_commit
	// on the task.
	wm := s.executor.WorktreeMgr()
	branchName := "task/" + taskID
	if _, _, err := wm.CreateWorktree(projID, taskID, branchName, ""); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	task, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	task.Branch = branchName
	if task.BaseRef != "" || task.BaseCommit != "" {
		t.Fatalf("test precondition failed: task should have no recorded baseline")
	}
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("update task: %v", err)
	}

	// A subtask merges its changes into the parent branch: the commit is on the branch and the working tree
	// is clean.
	wtPath, err := wm.WorktreePath(taskID)
	if err != nil {
		t.Fatalf("worktree path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtPath, "subtask-feature.txt"), []byte("from subtask\n"), 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	testgit.Git(t, wtPath, "add", "subtask-feature.txt")
	testgit.Git(t, wtPath, "commit", "-m", "Merge subtask changes")

	// The task moves to review; HandleTaskCommits() answers nothing for a backlog task.
	cookie, csrfToken := loginTestCSRF(t, s)
	req := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/move", map[string]string{
		"status": "review",
	})
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("move to review: %d %s", rr.Code, rr.Body.String())
	}

	// /diff lists the merged file as committed rows over a clean working tree.
	req = testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/diff", nil)
	withAuthCSRF(req, cookie, csrfToken)
	rr = testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("diff: %d %s", rr.Code, rr.Body.String())
	}
	manifest := mustJSON[map[string]any](t, rr.Body)
	files, _ := manifest["files"].(map[string]any)
	entryRaw, ok := files["subtask-feature.txt"]
	if !ok {
		t.Fatalf("diff manifest should contain subtask-feature.txt, got keys: %v", keysOf(files))
	}
	entry, _ := entryRaw.(map[string]any)
	if added, _ := entry["added"].(float64); added != 1 {
		t.Errorf("expected 1 added line for subtask-feature.txt, got %v", entry["added"])
	}

	// /commits lists only the branch's commits, not the full history, and reports the divergence commit as
	// base_commit.
	req = testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/commits", nil)
	withAuthCSRF(req, cookie, csrfToken)
	rr = testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("commits: %d %s", rr.Code, rr.Body.String())
	}
	commitsResp := mustJSON[map[string]any](t, rr.Body)
	commitsAny, _ := commitsResp["commits"].([]any)
	if len(commitsAny) != 1 {
		t.Fatalf("expected exactly 1 branch commit, got %d: %v", len(commitsAny), commitsResp)
	}
	if subject, _ := commitsAny[0].(map[string]any)["subject"].(string); subject != "Merge subtask changes" {
		t.Errorf("unexpected commit subject: %q", subject)
	}
	if base, _ := commitsResp["base_commit"].(map[string]any); base == nil {
		t.Error("expected base_commit in commits response")
	} else if subject, _ := base["subject"].(string); subject != "Initial" {
		t.Errorf("expected base_commit to be the divergence commit (Initial), got %q", subject)
	}
}

// TestTaskDiffUnusableBaselineFallsBack resolves the diff from the divergence point when the recorded
// base_ref cannot serve as a baseline: the task's own branch, whose diff is empty by construction, or a name
// with no ref in the repository yet, as a person types in Edit Task for a separate exploration branch.
// Merged changes stay visible.
func TestTaskDiffUnusableBaselineFallsBack(t *testing.T) {
	tests := []struct {
		name    string
		baseRef string
	}{
		{"own-branch", "task/own-branch-base"}, // assigned as the task's own branch below
		{"missing-ref", "explore/idea"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID, _ := createTestProjectWithPath(t, s)

			taskID := createTestTask(t, s, projID, "unusable base task")
			wm := s.executor.WorktreeMgr()
			branchName := "task/" + taskID
			if tc.name == "own-branch" {
				branchName = "task/own-branch-base"
			}
			if _, _, err := wm.CreateWorktree(projID, taskID, branchName, ""); err != nil {
				t.Fatalf("create worktree: %v", err)
			}

			// A subtask merges its changes into the branch, leaving a clean working tree.
			wtPath, err := wm.WorktreePath(taskID)
			if err != nil {
				t.Fatalf("worktree path: %v", err)
			}
			if err := os.WriteFile(filepath.Join(wtPath, "merged-file.txt"), []byte("merged\n"), 0o644); err != nil {
				t.Fatalf("write file: %v", err)
			}
			testgit.Git(t, wtPath, "add", "merged-file.txt")
			testgit.Git(t, wtPath, "commit", "-m", "Merged subtask work")

			task, err := s.store.GetTask(projID, taskID)
			if err != nil {
				t.Fatalf("get task: %v", err)
			}
			task.Branch = branchName
			task.BaseRef = tc.baseRef // the task's own branch, or a name with no ref in the repository
			if err := s.store.UpdateTask(task); err != nil {
				t.Fatalf("update task: %v", err)
			}

			cookie, csrfToken := loginTestCSRF(t, s)
			req := testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/diff", nil)
			withAuthCSRF(req, cookie, csrfToken)
			rr := testResponse(t, s, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("diff: %d %s", rr.Code, rr.Body.String())
			}
			manifest := mustJSON[map[string]any](t, rr.Body)
			files, _ := manifest["files"].(map[string]any)
			if _, ok := files["merged-file.txt"]; !ok {
				t.Fatalf("diff manifest should contain merged-file.txt despite unusable base %q, got keys: %v", tc.baseRef, keysOf(files))
			}
		})
	}
}

// TestTaskDiffLiveBaseRefOmitsAnotherTasksWork answers the panel of a parent that never ran its own turn: its
// base_ref names the branch other tasks keep merging into. The manifest lists what the subtree changed, and
// nothing another task landed on that branch after the fork.
func TestTaskDiffLiveBaseRefOmitsAnotherTasksWork(t *testing.T) {
	s := testServer(t)
	projID, dir := createTestProjectWithPath(t, s)
	taskID := createTestTask(t, s, projID, "parent task")

	wm := s.executor.WorktreeMgr()
	branchName := "task/" + taskID
	if _, _, err := wm.CreateWorktree(projID, taskID, branchName, ""); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	task, err := s.store.GetTask(projID, taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if task.BaseCommit != "" {
		t.Fatalf("test precondition failed: the task pinned %q, so the baseline would not come from base_ref", task.BaseCommit)
	}
	mainBranch := testgit.GitOutput(t, dir, "rev-parse", "--abbrev-ref", "HEAD")
	task.Branch = branchName
	task.BaseRef = mainBranch // what the create dialog records: the branch, not a commit
	if err := s.store.UpdateTask(task); err != nil {
		t.Fatalf("update task: %v", err)
	}

	wtPath, err := wm.WorktreePath(taskID)
	if err != nil {
		t.Fatalf("worktree path: %v", err)
	}
	fork := testgit.GitOutput(t, wtPath, "rev-parse", "HEAD")
	testgit.WriteFile(t, wtPath, "subtask-feature.txt", "from subtask\n")
	testgit.Git(t, wtPath, "add", "subtask-feature.txt")
	testgit.Git(t, wtPath, "commit", "-m", "Merge subtask changes")

	testgit.WriteFile(t, dir, "someone-else.txt", "merged by another task\n")
	testgit.Git(t, dir, "add", "someone-else.txt")
	testgit.Git(t, dir, "commit", "-m", "another task landed")

	cookie, csrfToken := loginTestCSRF(t, s)
	req := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/move", map[string]string{
		"status": "review",
	})
	withAuthCSRF(req, cookie, csrfToken)
	if rr := testResponse(t, s, req); rr.Code != http.StatusOK {
		t.Fatalf("move to review: %d %s", rr.Code, rr.Body.String())
	}

	req = testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/diff", nil)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("diff: %d %s", rr.Code, rr.Body.String())
	}
	manifest := mustJSON[map[string]any](t, rr.Body)
	files, _ := manifest["files"].(map[string]any)
	if _, ok := files["someone-else.txt"]; ok {
		t.Errorf("the manifest lists someone-else.txt, which this task never touched: the panel draws another " +
			"task's work as this task's deletions")
	}
	entryRaw, ok := files["subtask-feature.txt"]
	if !ok {
		t.Fatalf("diff manifest should contain subtask-feature.txt, got keys: %v", keysOf(files))
	}
	entry, _ := entryRaw.(map[string]any)
	if added, _ := entry["added"].(float64); added != 1 {
		t.Errorf("expected 1 added line for subtask-feature.txt, got %v", entry["added"])
	}

	// The panel labels its comparison with this value, so it names a commit and not a branch that moves.
	if base, _ := manifest["base_ref"].(string); base != fork {
		t.Errorf("base_ref = %q, want the commit the branch was cut at (%s): a branch name lets another task's "+
			"merge move the comparison behind the panel", base, fork)
	}
}

func keysOf(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
