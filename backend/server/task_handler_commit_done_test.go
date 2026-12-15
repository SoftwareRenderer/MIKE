package server

import (
	"bufio"
	"encoding/json/v2"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"mike/backend/testutil/testgit"
)

// TestCommitAndDoneMovesTheTaskToDone keeps the column and the execution state the click leaves behind,
// whoever wrote the message. No worktree exists here; the contents of the commit are
// TestCommitAndDoneIncludesManualEditsAfterStaging.
func TestCommitAndDoneMovesTheTaskToDone(t *testing.T) {
	rows := []struct {
		name   string
		review bool
		body   map[string]any
	}{
		{"from review with the generated message", true, nil},
		{"from review with the message the person wrote", true, map[string]any{"commit_message": "My custom commit message"}},
		{"from backlog with no worktree", false, nil},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s := testServer(t)
			projID := createTestProject(t, s)
			taskID := createTestTask(t, s, projID, "commit-done")

			if tc.review {
				moveTask(t, s, projID, taskID, "review")
			}
			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/commit", tc.body))
			if rr.Code != http.StatusOK {
				t.Fatalf("commit-and-done: %d %s", rr.Code, rr.Body.String())
			}
			result := mustJSON[map[string]any](t, rr.Body)
			if result["status"] != "done" {
				t.Fatalf("expected status=done, got %s", result["status"])
			}
			if result["execution_state"] != "completed" {
				t.Fatalf("expected execution_state=completed, got %s", result["execution_state"])
			}
		})
	}
}

// TestCommitPreviewStream fixes the commit-message preview contract the Commit dialog reads: one
// metadata frame naming the author and the merge target, then the generated message. A stream that names
// neither leaves the dialog empty.
func TestCommitPreviewStream(t *testing.T) {
	s := testServer(t)
	projID := createTestProject(t, s)
	taskID := createTestTask(t, s, projID, "preview-test")

	// The commit routes need the row in review.
	moveReq := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/move", map[string]any{"status": "review"})
	if moveRR := testResponseAuth(t, s, moveReq); moveRR.Code != http.StatusOK {
		t.Fatalf("move to review: %d %s", moveRR.Code, moveRR.Body.String())
	}

	req := testRequest("GET", "/api/projects/"+projID+"/tasks/"+taskID+"/commit-preview/stream", nil)
	rr := testResponseAuth(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("commit-preview/stream: %d %s", rr.Code, rr.Body.String())
	}

	var metadata map[string]any
	var message string
	for _, ev := range readNamedSSE(t, rr.Body) {
		switch ev.event {
		case "metadata":
			if err := json.Unmarshal([]byte(ev.data), &metadata); err != nil {
				t.Fatalf("metadata frame %q: %v", ev.data, err)
			}
		case "done":
			var body map[string]any
			if err := json.Unmarshal([]byte(ev.data), &body); err != nil {
				t.Fatalf("done frame %q: %v", ev.data, err)
			}
			message, _ = body["content"].(string)
		case "error":
			t.Fatalf("commit-preview/stream reported an error: %s", ev.data)
		}
	}

	if metadata == nil {
		t.Fatal("no metadata event — the dialog opens on author_name, author_email and merge_target")
	}
	// gitAuthorOf answers an identity, so each author key is non-empty. merge_target stays empty until
	// the task has a branch to merge into, so the check holds only its presence.
	for _, key := range []string{"author_name", "author_email"} {
		if v, ok := metadata[key].(string); !ok || v == "" {
			t.Errorf("metadata[%s] is not a non-empty string: %v", key, metadata)
		}
	}
	if _, ok := metadata["merge_target"].(string); !ok {
		t.Errorf("metadata has no merge_target key: %v", metadata)
	}
	if !strings.Contains(message, "preview-test") {
		t.Fatalf("commit message should contain task title, got: %q", message)
	}
}

// sseFrame is one SSE frame: the name after `event:` and the payload after `data:`.
type sseFrame struct{ event, data string }

// readNamedSSE splits an SSE body into frames by event name. This stream names each frame with
// `event:`, which is what the client switches on; the reader of the clone stream keys on a `type` field
// inside the payload instead.
func readNamedSSE(t *testing.T, body io.Reader) []sseFrame {
	t.Helper()
	var frames []sseFrame
	var frame sseFrame
	scanner := bufio.NewScanner(body)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			frame.event = line[len("event: "):]
		case strings.HasPrefix(line, "data: "):
			frame.data = line[len("data: "):]
		case line == "":
			if frame.event != "" {
				frames = append(frames, frame)
			}
			frame = sseFrame{}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read SSE: %v", err)
	}
	return frames
}

// taskWorktreePath returns the directory this server gave a task for its worktree. The worktrees
// directory is a decision resolved at boot and handed to NewServer(), so it comes from the configuration
// of the server rather than from the environment.
func taskWorktreePath(t *testing.T, s *Server, projID, taskID string) string {
	t.Helper()
	cfg, err := s.configStore.GetConfig()
	if err != nil {
		t.Fatalf("workspace dir: %v", err)
	}
	return filepath.Join(cfg.WorkspaceDir, projID, taskID)
}

// TestCommitAndDoneIncludesManualEditsAfterStaging keeps the staged and unstaged contract of the
// commit: an edit made after staging is committed, and a file that stayed unstaged is not.
func TestCommitAndDoneIncludesManualEditsAfterStaging(t *testing.T) {
	s := testServer(t)

	tmpDir := t.TempDir()
	initGitRepo(t, tmpDir)

	projID := createProjectRow(t, s, "manual-edit-commit", tmpDir)

	taskReq := testRequest("POST", "/api/projects/"+projID+"/tasks", map[string]any{
		"prompt": "test manual edits on commit",
	})
	taskRR := testResponseAuth(t, s, taskReq)
	if taskRR.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", taskRR.Code, taskRR.Body.String())
	}
	taskID := mustJSON[map[string]any](t, taskRR.Body)["id"].(string)

	branchName := "task/" + taskID
	testgit.Git(t, tmpDir, "branch", branchName)
	wtPath := taskWorktreePath(t, s, projID, taskID)
	testgit.Git(t, tmpDir, "worktree", "add", wtPath, branchName)

	taskDB, _ := s.store.GetTask(projID, taskID)
	taskDB.Branch = branchName
	taskDB.BaseRef = "master"
	if err := s.store.UpdateTask(taskDB); err != nil {
		t.Fatalf("update task: %v", err)
	}

	writeTestFile(t, filepath.Join(wtPath, "feature.txt"), "line1\n")
	testgit.Git(t, wtPath, "add", "feature.txt")
	testgit.Git(t, wtPath, "commit", "-m", "base version")

	// line2 is staged, then line3 is written on top of it and left unstaged.
	writeTestFile(t, filepath.Join(wtPath, "feature.txt"), "line1\nline2\n")
	testgit.Git(t, wtPath, "add", "feature.txt")
	writeTestFile(t, filepath.Join(wtPath, "feature.txt"), "line1\nline2\nline3\n")

	// scratch.txt is never staged, so the commit does not carry it.
	writeTestFile(t, filepath.Join(wtPath, "scratch.txt"), "scratch\n")

	// The answer of the commit means nothing unless the row is staged and then edited.
	status := testgit.GitOutput(t, wtPath, "status", "--porcelain")
	if !strings.Contains(status, "MM feature.txt") {
		t.Fatalf("expected feature.txt in MM state, got:\n%s", status)
	}

	moveTask(t, s, projID, taskID, "review")

	commitReq := testRequest("POST", "/api/projects/"+projID+"/tasks/"+taskID+"/commit", map[string]any{
		"commit_message": "commit with manual edits",
	})
	commitRR := testResponseAuth(t, s, commitReq)
	if commitRR.Code != http.StatusOK {
		t.Fatalf("commit-and-done: %d %s", commitRR.Code, commitRR.Body.String())
	}
	result := mustJSON[map[string]any](t, commitRR.Body)
	if result["status"] != "done" {
		t.Fatalf("expected status=done, got %s", result["status"])
	}

	commitContent := testgit.GitOutput(t, tmpDir, "show", branchName+":feature.txt")
	if !strings.Contains(commitContent, "line3") {
		t.Fatalf("expected committed feature.txt to include manual edit line3, got:\n%s", commitContent)
	}

	branchFiles := testgit.GitOutput(t, tmpDir, "ls-tree", "-r", "--name-only", branchName)
	if strings.Contains(branchFiles, "scratch.txt") {
		t.Fatalf("expected scratch.txt to NOT be committed, got:\n%s", branchFiles)
	}
}

// conflictTask builds a task whose branch and whose project both changed shared.txt, so the sync-merge
// that commit-and-done runs has to stop on a conflict. autoMerge is the setting the interruption leaves
// alone. The row starts in review, the column that offers the click.
func conflictTask(t *testing.T, name string, autoMerge bool) (*Server, string, string) {
	t.Helper()
	s := testServer(t)
	tmpDir := t.TempDir()
	initGitRepo(t, tmpDir)

	projID := createProjectRow(t, s, name, tmpDir)

	taskReq := testRequest("POST", "/api/projects/"+projID+"/tasks", map[string]any{
		"prompt":           "test merge conflict " + name,
		"llama_server_url": "http://localhost:9999/v1",
		"model_name":       "mock-model",
		"auto_merge":       autoMerge,
	})
	taskRR := testResponseAuth(t, s, taskReq)
	if taskRR.Code != http.StatusCreated {
		t.Fatalf("create task: %d %s", taskRR.Code, taskRR.Body.String())
	}
	taskID := mustJSON[map[string]any](t, taskRR.Body)["id"].(string)
	// A commit on a conflicted task hands the task to the executor, so this fixture leaves a turn running.
	// StopTask waits for its goroutine: that turn's git work writes under the repo in t.TempDir, and a
	// removal that races it fails with "directory not empty".
	t.Cleanup(func() { _ = s.executor.StopTask(taskID) })
	// The conflict path reports these settings back, so the fixture has to have set them.
	if got := getTask(t, s, projID, taskID)["auto_merge"]; got != autoMerge {
		t.Fatalf("the fixture stored auto_merge=%v, want %v", got, autoMerge)
	}

	branchName := "task/" + taskID
	testgit.Git(t, tmpDir, "branch", branchName)
	testgit.Git(t, tmpDir, "checkout", branchName)
	writeTestFile(t, filepath.Join(tmpDir, "shared.txt"), "task version\n")
	testgit.Git(t, tmpDir, "add", "shared.txt")
	testgit.Git(t, tmpDir, "commit", "-m", "task edit shared")
	testgit.Git(t, tmpDir, "checkout", "master")

	writeTestFile(t, filepath.Join(tmpDir, "shared.txt"), "master version\n")
	testgit.Git(t, tmpDir, "add", "shared.txt")
	testgit.Git(t, tmpDir, "commit", "-m", "master edit shared")

	wtPath := taskWorktreePath(t, s, projID, taskID)
	testgit.Git(t, tmpDir, "worktree", "add", wtPath, branchName)
	if _, err := os.Stat(wtPath); err != nil {
		t.Fatalf("worktree does not exist at %q: %v", wtPath, err)
	}

	taskDB, _ := s.store.GetTask(projID, taskID)
	taskDB.Branch = branchName
	taskDB.BaseRef = "master"
	if err := s.store.UpdateTask(taskDB); err != nil {
		t.Fatalf("record the branch: %v", err)
	}

	moveTask(t, s, projID, taskID, "review")
	return s, projID, taskID
}

// TestCommitAndDoneLeavesAConflictToBeResolved stops on a conflict without cancelling the click: the row
// returns to in_progress carrying the conflict flag, and the merge settings the person chose survive
// unchanged, because the resolver that finishes the merge reads them.
func TestCommitAndDoneLeavesAConflictToBeResolved(t *testing.T) {
	rows := []struct {
		name      string
		autoMerge bool
	}{
		{"a task that was not going to auto merge", false},
		{"a task that was", true},
	}
	for _, tc := range rows {
		t.Run(tc.name, func(t *testing.T) {
			s, projID, taskID := conflictTask(t, "conflict-"+strconv.FormatBool(tc.autoMerge), tc.autoMerge)
			before := getTask(t, s, projID, taskID)

			rr := testResponseAuth(t, s, testRequest("POST",
				"/api/projects/"+projID+"/tasks/"+taskID+"/commit", nil))
			if rr.Code != http.StatusOK {
				t.Fatalf("commit-and-done: %d %s", rr.Code, rr.Body.String())
			}
			result := mustJSON[map[string]any](t, rr.Body)

			if result["status"] != "in_progress" {
				t.Fatalf("expected status=in_progress, got %s", result["status"])
			}
			if result["has_merge_conflict"] != true {
				t.Fatalf("expected has_merge_conflict=true, got %v", result["has_merge_conflict"])
			}
			for _, setting := range []string{"auto_merge", "auto_commit"} {
				if result[setting] != before[setting] {
					t.Errorf("%s changed from %v to %v during the interruption", setting, before[setting], result[setting])
				}
			}
		})
	}
}

// TestCommitAndDoneReportsTheConflictInTheConversation writes the conflict into the conversation as a
// system row, naming the conflict and the agent asked to resolve it. A system row is never dressed as a
// message the person wrote.
func TestCommitAndDoneReportsTheConflictInTheConversation(t *testing.T) {
	s, projID, taskID := conflictTask(t, "conflict-system-msg", false)

	rr := testResponseAuth(t, s, testRequest("POST",
		"/api/projects/"+projID+"/tasks/"+taskID+"/commit", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("commit-and-done: %d %s", rr.Code, rr.Body.String())
	}

	msgs, err := s.store.GetTaskMessages(taskID, "")
	if err != nil {
		t.Fatalf("get task messages: %v", err)
	}
	var found bool
	for _, msg := range msgs {
		if msg.Role != "system" || !strings.Contains(msg.Content, "Merge conflict detected") {
			continue
		}
		found = true
		if !strings.Contains(msg.Content, "resolving with agent") {
			t.Fatalf("system message should mention resolving with agent, got: %s", msg.Content)
		}
	}
	if !found {
		t.Fatal("expected system message about merge conflict resolution")
	}
}
