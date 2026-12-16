package exec

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"uuid"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// The turn that asks for a review is the turn whose work must reach the merge target: it is the last
// thing the model did, and nothing runs after it to stage what it left. These tests hold that, and that
// a git which refused the worktree is never read as a merge that happened.

// sseWritesThenReviews answers with the writes the model asked for and the review request, all in the one
// answer that ends the run — the shape in which the review turn's own work is the only work outstanding.
func sseWritesThenReviews(w http.ResponseWriter, writes [][2]string, reviewSummary string) {
	w.Header().Set("Content-Type", "text/event-stream")
	var calls []string
	for i, f := range writes {
		args, err := json.Marshal(map[string]string{"path": f[0], "content": f[1]})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		calls = append(calls, fmt.Sprintf(
			`{"index":%d,"id":"call_write_%d","type":"function","function":{"name":"write_file","arguments":%s}}`,
			i, i, jsonQuoted(string(args))))
	}
	reviewArgs, err := json.Marshal(map[string]string{"summary": reviewSummary})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	calls = append(calls, fmt.Sprintf(
		`{"index":%d,"id":"call_review","type":"function","function":{"name":"request_review","arguments":%s}}`,
		len(writes), jsonQuoted(string(reviewArgs))))

	fmt.Fprintf(w, `data: {"choices":[{"delta":{"content":"Both files are written."},"finish_reason":null}]}`+"\n\n")
	fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[%s]},"finish_reason":"tool_calls"}]}`+"\n\n",
		strings.Join(calls, ","))
	fmt.Fprint(w, sseDone)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// gitOutClean reads git with the ownership refusal switched back off, so an assertion written after a
// refused merge still reads the repository rather than git's refusal.
func gitOutClean(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v (%s)", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// reviewTurnFixture is a subtask that auto-commits and auto-merges into a parent whose branch exists, with
// a tracked file already committed on its own branch so a later edit of it is an edit and not an add.
type reviewTurnFixture struct {
	te           *TaskExecutor
	repoDir      string
	projectID    string
	taskID       string
	parentBranch string
	worktreePath string
}

func setupReviewTurnRun(t *testing.T, serverURL string) *reviewTurnFixture {
	t.Helper()
	// The run renders prompts from the working directory.
	chdirRepoRoot(t)

	te, repoDir, projectID, initialSHA := setupExecutorWithGit(t)

	const parentID = "parent-of-review-turn"
	parentBranch := "task/" + parentID
	testgit.Git(t, repoDir, "branch", parentBranch, initialSHA)
	now := time.Now().UTC()
	if err := te.store.CreateTask(&types.Task{
		ID:              parentID,
		ProjectID:       projectID,
		Title:           "Ship the artifact",
		Prompt:          "The artifact ships with its notes.",
		Status:          types.StatusInProgress,
		ExecutionState:  types.ExecStateIdle,
		Branch:          parentBranch,
		CurrentThreadID: "thread-" + parentID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}); err != nil {
		t.Fatalf("create parent: %v", err)
	}

	const taskID = "review-turn-work"
	branch := "task/" + taskID
	if err := te.store.CreateTask(&types.Task{
		ID:              taskID,
		ProjectID:       projectID,
		Title:           "Write the artifact",
		Prompt:          "Write the artifact and its notes, then ask for a review.",
		Status:          types.StatusInProgress,
		ExecutionState:  types.ExecStateRunning,
		LlamaServerURL:  serverURL,
		ModelName:       "test-model",
		OperatingMode:   types.ModeAct,
		Branch:          branch,
		BaseCommit:      initialSHA,
		ParentTaskID:    parentID,
		Autostarted:     true,
		AutoCommit:      true,
		AutoMerge:       true,
		CurrentThreadID: "thread-" + taskID,
		CreatedAt:       now,
		UpdatedAt:       now,
	}); err != nil {
		t.Fatalf("create subtask: %v", err)
	}
	if err := te.store.CreateTaskMessage(&types.TaskMessage{
		ID: uuid.New().String(), TaskID: taskID, ThreadID: "thread-" + taskID,
		Role: "user", Content: "Write the artifact and its notes.", CreatedAt: now,
	}); err != nil {
		t.Fatalf("create message: %v", err)
	}

	wt, _, err := te.worktreeMgr.CreateWorktree(projectID, taskID, branch, "")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	// A tracked file with committed content: the run's edit of it is a modification, not a new file.
	if err := os.WriteFile(filepath.Join(wt, "notes.md"), []byte("one\n"), 0o644); err != nil {
		t.Fatalf("seed notes.md: %v", err)
	}
	testgit.Git(t, wt, "add", "notes.md")
	testgit.Git(t, wt, "commit", "-m", "notes: base version")

	return &reviewTurnFixture{te: te, repoDir: repoDir, projectID: projectID, taskID: taskID,
		parentBranch: parentBranch, worktreePath: wt}
}

// TestReviewTurnCommitDeliversTheReviewTurnsOwnWork: the files written in the turn that calls
// request_review reach the parent's branch. A run that commits only what an earlier turn's checkpoint
// happened to stage leaves this turn's work in the worktree while the task is marked Done, so the parent
// merges a branch that never received it.
func TestReviewTurnCommitDeliversTheReviewTurnsOwnWork(t *testing.T) {
	srv, _ := crashLLM(t, func(w http.ResponseWriter) {
		sseWritesThenReviews(w, [][2]string{
			{"notes.md", "one\ntwo\n"},
			{"shipped-artifact", "# the artifact the task produced\n"},
		}, "Wrote the artifact and its notes.")
	})
	f := setupReviewTurnRun(t, srv.URL)
	f.te.llmBackoff = func(int, error) time.Duration { return 10 * time.Millisecond }

	setup := newExecRun(t, f.te, mustGetTask(t, f.te, f.taskID), mustGetProject(t, f.te, f.projectID),
		srv.URL, "test-model", f.worktreePath, nil)
	go f.te.executeTask(setup)
	waitForRunEnd(t, setup)

	row := mustGetTask(t, f.te, f.taskID)
	if row.Status != types.StatusDone {
		t.Fatalf("status = %q (output %q), want done: auto_merge asked for the merge", row.Status, row.Output)
	}

	// The tracked file the review turn edited, and the file it created, are both on the parent's branch.
	notes := testgit.GitOutput(t, f.repoDir, "show", f.parentBranch+":notes.md")
	if !strings.Contains(notes, "two") {
		t.Errorf("the parent's branch holds the notes as they were before the review turn, not as that turn left them:\n%s", notes)
	}
	artifact := testgit.GitOutput(t, f.repoDir, "show", f.parentBranch+":shipped-artifact")
	if !strings.Contains(artifact, "the artifact the task produced") {
		t.Errorf("the file the review turn created did not reach the parent's branch with its content:\n%s", artifact)
	}
}

// waitForRunEnd waits for the run to finish, and fails rather than hanging on it.
func waitForRunEnd(t *testing.T, setup *taskExecSetup) {
	t.Helper()
	select {
	case <-setup.done:
	case <-time.After(60 * time.Second):
		t.Fatal("the run did not end")
	}
}

// TestReviewTurnStopsInReviewWhenGitRefusesTheWorktree: the person asked for the merge through
// auto_merge, so a git that refused the worktree ends the run in Review naming what failed.
func TestReviewTurnStopsInReviewWhenGitRefusesTheWorktree(t *testing.T) {
	srv, _ := crashLLM(t, func(w http.ResponseWriter) {
		sseWritesThenReviews(w, [][2]string{{"shipped-artifact", "# the artifact the task produced\n"}}, "Wrote the artifact.")
	})
	f := setupReviewTurnRun(t, srv.URL)
	f.te.llmBackoff = func(int, error) time.Duration { return 10 * time.Millisecond }
	setup := newExecRun(t, f.te, mustGetTask(t, f.te, f.taskID), mustGetProject(t, f.te, f.projectID),
		srv.URL, "test-model", f.worktreePath, nil)
	// The refusal arrives after the run started, so it is the run's own git calls that git refuses.
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
	go f.te.executeTask(setup)
	waitForRunEnd(t, setup)

	row := mustGetTask(t, f.te, f.taskID)
	if row.Status == types.StatusDone {
		t.Fatal("the task is Done although git refused the worktree: no commit and no merge landed")
	}
	if row.Status != types.StatusReview {
		t.Errorf("status = %q, want review: a refused git is the person's to see; output %q", row.Status, row.Output)
	}
	if row.Output == "" {
		t.Error("the task names nothing about what failed")
	}
	if merged := gitOutClean(t, f.repoDir, "log", "--oneline", f.parentBranch); strings.Contains(merged, "artifact") {
		t.Errorf("the parent's branch carries work from a run whose commit was refused:\n%s", merged)
	}
}

// TestMergeBranchReportsARefusedRepository: git refusing the repository is not a branch that went
// missing. Read as a missing branch it answers "skipping merge" with no error, which every caller reads
// as delivered — and the task is marked Done holding nothing on the target branch.
func TestMergeBranchReportsARefusedRepository(t *testing.T) {
	f := setupReviewTurnRun(t, "")
	// git's own hook for pretending a directory belongs to someone else: the report the operator saw.
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")

	task := mustGetTask(t, f.te, f.taskID)
	err := f.te.MergeBranch(f.projectID, f.taskID, task)
	if err == nil {
		t.Fatal("MergeBranch answered success for a repository git refused; a merge that never ran must not read as delivered")
	}
	if !strings.Contains(err.Error(), task.Branch) {
		t.Errorf("error = %q, want it to name the branch it could not read", err)
	}
}

// TestCommitAndMergeReportsARefusedCommit: the merge runs on whatever the branch already holds, so a
// commit git refused must stop the attempt rather than merge the previous state and call it done.
func TestCommitAndMergeReportsARefusedCommit(t *testing.T) {
	f := setupReviewTurnRun(t, "")
	if err := os.WriteFile(filepath.Join(f.worktreePath, "notes.md"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatalf("write notes.md: %v", err)
	}
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")

	err := f.te.merge.CommitAndMerge(f.projectID, f.taskID, f.worktreePath, "the review turn's work", true)
	if err == nil {
		t.Fatal("CommitAndMerge answered success for a commit git refused")
	}
	if strings.Contains(gitOutClean(t, f.repoDir, "log", "--oneline", f.parentBranch), "the review turn's work") {
		t.Errorf("the refused commit was merged into the parent's branch anyway")
	}
}
