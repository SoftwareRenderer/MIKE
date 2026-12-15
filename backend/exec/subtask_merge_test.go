package exec

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"mike/backend/store"
	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// TestEnsureParentBranch_Idempotent creates the parent's branch once: a second call leaves it and its
// name alone.
func TestEnsureParentBranch_Idempotent(t *testing.T) {
	t.Parallel()
	te, _, projectID, _ := setupExecutorWithGit(t)

	parentID := "parent-idempotent"
	parent := &types.Task{
		ID:             parentID,
		ProjectID:      projectID,
		Title:          "Parent Task",
		Prompt:         "Parent prompt",
		Status:         types.StatusBacklog,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(parent)

	err := te.EnsureParentBranch(projectID, parent)
	if err != nil {
		t.Fatalf("first ensureParentBranch failed: %v", err)
	}
	firstBranch := parent.Branch

	parent, _ = te.store.GetTaskByID(parentID)

	err = te.EnsureParentBranch(projectID, parent)
	if err != nil {
		t.Fatalf("second ensureParentBranch failed: %v", err)
	}

	if parent.Branch != firstBranch {
		t.Errorf("branch changed on second call: was %q, now %q", firstBranch, parent.Branch)
	}
}

// TestPrepareTaskExecution_SubtaskCreatesParentBranch prepares a subtask whose parent never started: the
// parent's branch is created, and the subtask's worktree branches from it.
func TestPrepareTaskExecution_SubtaskCreatesParentBranch(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	parentID := "parent-full-flow"
	parent := &types.Task{
		ID:             parentID,
		ProjectID:      projectID,
		Title:          "Parent Task",
		Prompt:         "Parent prompt",
		Status:         types.StatusBacklog,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(parent)

	subtaskID := "subtask-full-flow"
	subtask := &types.Task{
		ID:             subtaskID,
		ProjectID:      projectID,
		Title:          "Subtask",
		Prompt:         "Subtask prompt",
		Status:         types.StatusInProgress,
		ParentTaskID:   parentID,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(subtask)

	setup, err := te.prepareTaskExecution(projectID, subtaskID, "", "", true)
	if err != nil {
		t.Fatalf("prepareTaskExecution failed: %v", err)
	}
	if setup == nil {
		t.Fatal("prepareTaskExecution returned nil")
	}
	defer func() {
		te.releasePrepared(setup)
	}()

	parentFromDB, _ := te.store.GetTaskByID(parentID)
	if parentFromDB.Branch == "" {
		t.Fatal("parent branch should be created when subtask is prepared")
	}

	cmd := exec.Command("git", "-C", repoDir, "rev-parse", "--verify", parentFromDB.Branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("parent branch %q does not exist in git: %s", parentFromDB.Branch, string(out))
	}

	subtaskFromSetup := setup.task
	if subtaskFromSetup.Branch == "" {
		t.Fatal("subtask should have a branch")
	}

	cmd = exec.Command("git", "-C", repoDir, "merge-base", "--is-ancestor", parentFromDB.Branch, subtaskFromSetup.Branch)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("subtask branch %q should be a descendant of parent branch %q: %s",
			subtaskFromSetup.Branch, parentFromDB.Branch, string(out))
	}
}

// TestMergeBranch_SubtaskMergesIntoParentBranch merges a subtask's branch into the parent's branch, not
// into origin.
func TestMergeBranch_SubtaskMergesIntoParentBranch(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	parentID := "parent-merge-test"
	parent := &types.Task{
		ID:             parentID,
		ProjectID:      projectID,
		Title:          "Parent Task",
		Prompt:         "Parent prompt",
		Status:         types.StatusInProgress,
		Branch:         "task/" + parentID,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(parent)

	testgit.Git(t, repoDir, "branch", parent.Branch)

	subtaskID := "subtask-merge-test"
	subtask := &types.Task{
		ID:             subtaskID,
		ProjectID:      projectID,
		Title:          "Subtask",
		Prompt:         "Subtask prompt",
		Status:         types.StatusInProgress,
		Branch:         "task/" + subtaskID,
		ParentTaskID:   parentID,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(subtask)

	testgit.Git(t, repoDir, "branch", subtask.Branch, parent.Branch)

	testgit.Git(t, repoDir, "checkout", subtask.Branch)
	subtaskFile := filepath.Join(repoDir, "subtask_file.txt")
	os.WriteFile(subtaskFile, []byte("subtask changes\n"), 0o644)
	testgit.Git(t, repoDir, "add", "subtask_file.txt")
	testgit.Git(t, repoDir, "commit", "-m", "subtask work")

	// The tip before the merge is what the merge below is compared against.
	cmd := exec.Command("git", "-C", repoDir, "rev-parse", parent.Branch)
	out, _ := cmd.Output()
	parentTipBefore := strings.TrimSpace(string(out))

	err := te.MergeBranch(projectID, subtaskID, subtask)
	if err != nil {
		t.Fatalf("MergeBranch failed: %v", err)
	}

	// The merge ran in the parent's worktree, so the file is read there.
	parentWtPath, err := te.worktreeMgr.WorktreePath(parentID)
	if err != nil || parentWtPath == "" {
		// The git object read works whatever the worktree holds.
		cmd = exec.Command("git", "-C", repoDir, "show", parent.Branch+":subtask_file.txt")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("subtask file should exist on parent branch after merge: %v", err)
		}
		_ = out
	} else {
		wtSubtaskFile := filepath.Join(parentWtPath, "subtask_file.txt")
		if _, err := os.Stat(wtSubtaskFile); err != nil {
			t.Fatalf("subtask file should exist in parent worktree after merge: %v", err)
		}
	}

	cmd = exec.Command("git", "-C", repoDir, "rev-parse", parent.Branch)
	out, _ = cmd.Output()
	parentTipAfter := strings.TrimSpace(string(out))
	if parentTipBefore == parentTipAfter {
		t.Error("parent branch tip should have changed after merge")
	}

	// The commit must not reach the project's own main branch.
	testgit.Git(t, repoDir, "checkout", "master")
	if _, err := os.Stat(subtaskFile); err == nil {
		t.Error("subtask file should NOT exist on master (origin) branch — merge should target parent, not origin")
	}
}

// TestMergeBranch_CreatesMissingBaseBranch creates a root task's configured base branch from the project
// HEAD before the merge, so commit-and-done lands the task's work on the branch a person typed into Edit
// Task that does not exist yet, instead of failing at checkout.
func TestMergeBranch_CreatesMissingBaseBranch(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	cmd := exec.Command("git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cannot determine main branch: %v", err)
	}
	mainBranch := strings.TrimSpace(string(out))
	if mainBranch == "" || mainBranch == "HEAD" {
		t.Fatalf("cannot determine main branch: %q", mainBranch)
	}

	taskID := "root-custom-base"
	task := &types.Task{
		ID:             taskID,
		ProjectID:      projectID,
		Title:          "Root with custom base",
		Prompt:         "Explore an idea",
		Status:         types.StatusReview,
		Branch:         "task/" + taskID,
		BaseRef:        "explore/idea", // custom name, not yet a branch in the repo
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(task)

	// Task branch with a commit on it; the project checkout stays on main.
	testgit.Git(t, repoDir, "branch", task.Branch)
	testgit.Git(t, repoDir, "checkout", task.Branch)
	taskFile := filepath.Join(repoDir, "idea_file.txt")
	os.WriteFile(taskFile, []byte("idea work\n"), 0o644)
	testgit.Git(t, repoDir, "add", "idea_file.txt")
	testgit.Git(t, repoDir, "commit", "-m", "idea work")
	testgit.Git(t, repoDir, "checkout", mainBranch)

	if out, err := exec.Command("git", "-C", repoDir, "rev-parse", "--verify", "explore/idea").CombinedOutput(); err == nil {
		t.Fatalf("precondition failed: explore/idea should not exist yet: %s", out)
	}

	if err := te.MergeBranch(projectID, taskID, task); err != nil {
		t.Fatalf("MergeBranch failed: %v", err)
	}

	cmd = exec.Command("git", "-C", repoDir, "show", "explore/idea:idea_file.txt")
	out, err = cmd.Output()
	if err != nil {
		t.Fatalf("idea_file.txt should exist on explore/idea after merge: %v (%s)", err, out)
	}
	if strings.TrimSpace(string(out)) != "idea work" {
		t.Errorf("unexpected content on explore/idea: %q", string(out))
	}

	// The base branch came from the project HEAD (main), not from the task
	// branch: main itself does not hold the task's file.
	if out, err := exec.Command("git", "-C", repoDir, "show", mainBranch+":idea_file.txt").CombinedOutput(); err == nil {
		t.Errorf("main branch should NOT contain the task file after merging into the custom base: %s", out)
	}

	// The project's main checkout is back on the branch it held before the
	// merge, which mergeInto() restores.
	cmd = exec.Command("git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err = cmd.Output()
	if err != nil {
		t.Fatalf("cannot determine checkout after merge: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != mainBranch {
		t.Errorf("main checkout should be restored to %s, got %q", mainBranch, got)
	}
}

// TestMergeInto_RestoresProjectCheckout returns the project's main checkout to where a person was working
// — branch and uncommitted changes — after a root-task merge into the target branch.
func TestMergeInto_RestoresProjectCheckout(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	cmd := exec.Command("git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cannot determine main branch: %v", err)
	}
	mainBranch := strings.TrimSpace(string(out))
	if mainBranch == "" || mainBranch == "HEAD" {
		t.Fatalf("cannot determine main branch: %q", mainBranch)
	}

	// A person works on their own branch with uncommitted changes.
	testgit.Git(t, repoDir, "checkout", "-b", "user-feature")
	localFile := filepath.Join(repoDir, "local_edit.txt")
	os.WriteFile(localFile, []byte("user's in-progress work\n"), 0o644)

	// A task branch (forked from main) with a commit to merge into main. The
	// main checkout stays on user-feature — so the merge runs in the project
	// directory and must restore the checkout afterwards.
	taskID := "restore-checkout"
	taskBranch := "task/" + taskID
	testgit.Git(t, repoDir, "checkout", "-b", taskBranch, mainBranch)
	taskFile := filepath.Join(repoDir, "task_file.txt")
	os.WriteFile(taskFile, []byte("task work\n"), 0o644)
	testgit.Git(t, repoDir, "add", "task_file.txt")
	testgit.Git(t, repoDir, "commit", "-m", "task work")
	testgit.Git(t, repoDir, "checkout", "user-feature")

	task := &types.Task{
		ID:             taskID,
		ProjectID:      projectID,
		Title:          "Restore checkout",
		Prompt:         "Merge test",
		Status:         types.StatusReview,
		Branch:         taskBranch,
		BaseRef:        mainBranch,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(task)

	if err := te.MergeBranch(projectID, taskID, task); err != nil {
		t.Fatalf("MergeBranch failed: %v", err)
	}

	cmd = exec.Command("git", "-C", repoDir, "show", mainBranch+":task_file.txt")
	out, err = cmd.Output()
	if err != nil {
		t.Fatalf("task_file.txt should exist on %s after merge: %v (%s)", mainBranch, err, out)
	}
	if strings.TrimSpace(string(out)) != "task work" {
		t.Errorf("unexpected content on %s: %q", mainBranch, string(out))
	}

	cmd = exec.Command("git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err = cmd.Output()
	if err != nil {
		t.Fatalf("cannot determine checkout after merge: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "user-feature" {
		t.Errorf("main checkout should be restored to user-feature, got %q", got)
	}

	data, err := os.ReadFile(localFile)
	if err != nil {
		t.Fatalf("user's uncommitted file should be restored: %v", err)
	}
	if strings.TrimSpace(string(data)) != "user's in-progress work" {
		t.Errorf("unexpected restored content: %q", string(data))
	}

	// The person's own branch must not have received the merge.
	if out, err := exec.Command("git", "-C", repoDir, "show", "user-feature:task_file.txt").CombinedOutput(); err == nil {
		t.Errorf("user-feature should NOT contain the task file: %s", out)
	}
}

// TestMergeBranch_ConcurrentProjectMerges runs two root-task merges on one project at the same time: both
// succeed (including a shared custom base that only one of them may create), each lands on the shared
// base, main stays clean, and the checkout is restored.
func TestMergeBranch_ConcurrentProjectMerges(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	cmd := exec.Command("git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cannot determine main branch: %v", err)
	}
	mainBranch := strings.TrimSpace(string(out))
	if mainBranch == "" || mainBranch == "HEAD" {
		t.Fatalf("cannot determine main branch: %q", mainBranch)
	}

	// Two tasks merge into the SAME not-yet-existing custom base — the
	// create-branch race and the main-checkout race in one.
	mkTask := func(taskID, file, content string) *types.Task {
		taskBranch := "task/" + taskID
		testgit.Git(t, repoDir, "checkout", "-b", taskBranch, mainBranch)
		os.WriteFile(filepath.Join(repoDir, file), []byte(content+"\n"), 0o644)
		testgit.Git(t, repoDir, "add", file)
		testgit.Git(t, repoDir, "commit", "-m", file)
		testgit.Git(t, repoDir, "checkout", mainBranch)
		task := &types.Task{
			ID:             taskID,
			ProjectID:      projectID,
			Title:          taskID,
			Prompt:         "p",
			Status:         types.StatusReview,
			Branch:         taskBranch,
			BaseRef:        "shared-base",
			LlamaServerURL: "http://localhost:8080",
			ModelName:      "test-model",
		}
		te.store.CreateTask(task)
		return task
	}
	taskA := mkTask("conc-a", "file_a.txt", "A")
	taskB := mkTask("conc-b", "file_b.txt", "B")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i, task := range []*types.Task{taskA, taskB} {
		wg.Go(func() {
			<-start
			errs[i] = te.MergeBranch(projectID, task.ID, task)
		})
	}
	close(start)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent merges should both succeed: a=%v b=%v", errs[0], errs[1])
	}

	for _, f := range []string{"file_a.txt", "file_b.txt"} {
		out, err := exec.Command("git", "-C", repoDir, "show", "shared-base:"+f).Output()
		if err != nil {
			t.Fatalf("%s should be on shared-base: %v (%s)", f, err, out)
		}
	}

	if out, err := exec.Command("git", "-C", repoDir, "show", mainBranch+":file_a.txt").CombinedOutput(); err == nil {
		t.Errorf("main must NOT contain file_a.txt: %s", out)
	}

	out, err = exec.Command("git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		t.Fatalf("cannot determine checkout after merges: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != mainBranch {
		t.Errorf("main checkout should be restored to %s, got %q", mainBranch, got)
	}
}

// TestMergeBranch_ConcurrentDifferentTargets exposes the main-checkout
// clobbering race: two root tasks merging into DIFFERENT not-yet-existing
// bases at the same time. Without serialization, one merge can run after the
// other's `git checkout -f` switched the shared checkout — landing on the
// wrong branch — and the stashed working-tree changes can pop onto the wrong
// branch.
func TestMergeBranch_ConcurrentDifferentTargets(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	cmd := exec.Command("git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("cannot determine main branch: %v", err)
	}
	mainBranch := strings.TrimSpace(string(out))
	if mainBranch == "" || mainBranch == "HEAD" {
		t.Fatalf("cannot determine main branch: %q", mainBranch)
	}

	// Uncommitted work in the main checkout — must survive both merges and
	// pop back onto the user's branch, not a merge target.
	localFile := filepath.Join(repoDir, "local_edit.txt")
	os.WriteFile(localFile, []byte("user's in-progress work\n"), 0o644)

	mkTask := func(taskID, base, file, content string) *types.Task {
		taskBranch := "task/" + taskID
		testgit.Git(t, repoDir, "checkout", "-b", taskBranch, mainBranch)
		os.WriteFile(filepath.Join(repoDir, file), []byte(content+"\n"), 0o644)
		testgit.Git(t, repoDir, "add", file)
		testgit.Git(t, repoDir, "commit", "-m", file)
		testgit.Git(t, repoDir, "checkout", mainBranch)
		task := &types.Task{
			ID:             taskID,
			ProjectID:      projectID,
			Title:          taskID,
			Prompt:         "p",
			Status:         types.StatusReview,
			Branch:         taskBranch,
			BaseRef:        base,
			LlamaServerURL: "http://localhost:8080",
			ModelName:      "test-model",
		}
		te.store.CreateTask(task)
		return task
	}
	taskA := mkTask("conc-x", "base-x", "file_x.txt", "X")
	taskB := mkTask("conc-y", "base-y", "file_y.txt", "Y")

	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i, task := range []*types.Task{taskA, taskB} {
		wg.Go(func() {
			<-start
			errs[i] = te.MergeBranch(projectID, task.ID, task)
		})
	}
	close(start)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("concurrent merges should both succeed: x=%v y=%v", errs[0], errs[1])
	}

	// Each file must be on its own target, and only there.
	checks := []struct {
		ref  string
		file string
		want bool
	}{
		{"base-x", "file_x.txt", true},
		{"base-x", "file_y.txt", false},
		{"base-y", "file_y.txt", true},
		{"base-y", "file_x.txt", false},
		{mainBranch, "file_x.txt", false},
		{mainBranch, "file_y.txt", false},
	}
	for _, c := range checks {
		_, err := exec.Command("git", "-C", repoDir, "show", c.ref+":"+c.file).Output()
		if c.want && err != nil {
			t.Errorf("%s should be on %s (wrong-branch merge?)", c.file, c.ref)
		}
		if !c.want && err == nil {
			t.Errorf("%s should NOT be on %s (wrong-branch merge?)", c.file, c.ref)
		}
	}

	data, err := os.ReadFile(localFile)
	if err != nil || strings.TrimSpace(string(data)) != "user's in-progress work" {
		t.Errorf("user's uncommitted changes should be restored (err=%v, data=%q)", err, localFile)
	}

	out, err = exec.Command("git", "-C", repoDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err != nil {
		t.Fatalf("cannot determine checkout after merges: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != mainBranch {
		t.Errorf("main checkout should be restored to %s, got %q", mainBranch, got)
	}
}

// TestMergeBranch_SubtaskNeverMergesIntoOrigin merges a subtask into the parent's branch and never into
// origin: when the parent has no branch, MergeBranch() creates it on demand.
func TestMergeBranch_SubtaskNeverMergesIntoOrigin(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID := setupExecutorWithGitForSubtask(t)

	parentID := "parent-no-branch"
	parent := &types.Task{
		ID:             parentID,
		ProjectID:      projectID,
		Title:          "Parent Task",
		Prompt:         "Parent prompt",
		Status:         types.StatusBacklog, // never started
		Branch:         "",                  // no branch
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(parent)

	subtaskID := "subtask-no-fallback"
	subtask := &types.Task{
		ID:             subtaskID,
		ProjectID:      projectID,
		Title:          "Subtask",
		Prompt:         "Subtask prompt",
		Status:         types.StatusInProgress,
		Branch:         "task/" + subtaskID,
		ParentTaskID:   parentID,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(subtask)

	testgit.Git(t, repoDir, "branch", subtask.Branch, "master")

	testgit.Git(t, repoDir, "checkout", subtask.Branch)
	subtaskFile := filepath.Join(repoDir, "no_fallback_file.txt")
	os.WriteFile(subtaskFile, []byte("no fallback changes\n"), 0o644)
	testgit.Git(t, repoDir, "add", "no_fallback_file.txt")
	testgit.Git(t, repoDir, "commit", "-m", "no fallback work")

	parentFromDB, _ := te.store.GetTaskByID(parentID)
	if parentFromDB.Branch != "" {
		t.Fatalf("parent should have no branch initially, got %q", parentFromDB.Branch)
	}

	// The merge creates the parent branch on demand and does not fall back to origin.
	subtaskFromDB, _ := te.store.GetTaskByID(subtaskID)
	err := te.MergeBranch(projectID, subtaskID, subtaskFromDB)
	if err != nil {
		t.Fatalf("MergeBranch failed: %v", err)
	}

	parentFromDB, _ = te.store.GetTaskByID(parentID)
	if parentFromDB.Branch == "" {
		t.Fatal("parent should have a branch after merge (created on demand)")
	}

	cmd := exec.Command("git", "-C", repoDir, "show", parentFromDB.Branch+":no_fallback_file.txt")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("subtask file should be on parent branch: %v %s", err, string(out))
	}
	if strings.TrimSpace(string(out)) != "no fallback changes" {
		t.Errorf("unexpected content on parent branch: %q", string(out))
	}

	cmd = exec.Command("git", "-C", repoDir, "show", "master:no_fallback_file.txt")
	if _, err := cmd.CombinedOutput(); err == nil {
		t.Error("subtask file should NOT exist on master — subtask must NEVER merge into origin")
	}
}

// TestSubtaskMergeFullFlow walks the subtask → parent → origin merge chain.
func TestSubtaskMergeFullFlow(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID := setupExecutorWithGitForSubtask(t)

	parentID := "parent-full"
	parent := &types.Task{
		ID:             parentID,
		ProjectID:      projectID,
		Title:          "Parent Task",
		Prompt:         "Parent prompt",
		Status:         types.StatusBacklog,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
		AutoCommit:     true,
		AutoMerge:      true,
	}
	te.store.CreateTask(parent)

	subtaskID := "subtask-full"
	subtask := &types.Task{
		ID:             subtaskID,
		ProjectID:      projectID,
		Title:          "Subtask",
		Prompt:         "Subtask prompt",
		Status:         types.StatusInProgress,
		ParentTaskID:   parentID,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
		AutoCommit:     true,
		AutoMerge:      true,
	}
	te.store.CreateTask(subtask)

	// Preparing the subtask creates the parent's branch.
	setup, err := te.prepareTaskExecution(projectID, subtaskID, "", "", true)
	if err != nil {
		t.Fatalf("prepareTaskExecution failed: %v", err)
	}
	if setup == nil {
		t.Fatal("prepareTaskExecution returned nil")
	}
	defer func() {
		te.releasePrepared(setup)
	}()

	parentFromDB, _ := te.store.GetTaskByID(parentID)
	if parentFromDB.Branch == "" {
		t.Fatal("parent branch should be created")
	}

	subtaskFile := filepath.Join(setup.worktreePath, "subtask_work.txt")
	os.WriteFile(subtaskFile, []byte("subtask implementation\n"), 0o644)
	testgit.Git(t, setup.worktreePath, "add", "-A")
	testgit.Git(t, setup.worktreePath, "commit", "-m", "subtask work")

	subtaskFromDB, _ := te.store.GetTaskByID(subtaskID)
	err = te.MergeBranch(projectID, subtaskID, subtaskFromDB)
	if err != nil {
		t.Fatalf("MergeBranch (subtask → parent) failed: %v", err)
	}

	// The parent branch lives in the parent's worktree, so the main repo cannot check it
	// out; git show reads the branch content instead.
	cmd := exec.Command("git", "-C", repoDir, "show", parentFromDB.Branch+":subtask_work.txt")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("subtask file should be on parent branch: %v %s", err, string(out))
	}
	if strings.TrimSpace(string(out)) != "subtask implementation" {
		t.Errorf("unexpected content on parent branch: %q", string(out))
	}

	cmd = exec.Command("git", "-C", repoDir, "show", "master:subtask_work.txt")
	if _, err := cmd.CombinedOutput(); err == nil {
		t.Error("subtask file should NOT be on master yet")
	}

	parentSetup, err := te.prepareTaskExecution(projectID, parentID, "", "", true)
	if err != nil {
		t.Fatalf("prepareTaskExecution for parent failed: %v", err)
	}
	if parentSetup == nil {
		t.Fatal("prepareTaskExecution for parent returned nil")
	}
	defer func() {
		parentSetup.cancel()
		te.StopTask(parentID)
	}()

	parentFile := filepath.Join(parentSetup.worktreePath, "parent_work.txt")
	os.WriteFile(parentFile, []byte("parent implementation\n"), 0o644)
	testgit.Git(t, parentSetup.worktreePath, "add", "-A")
	testgit.Git(t, parentSetup.worktreePath, "commit", "-m", "parent work")

	parentFromDB, _ = te.store.GetTaskByID(parentID)
	err = te.MergeBranch(projectID, parentID, parentFromDB)
	if err != nil {
		t.Fatalf("MergeBranch (parent → origin) failed: %v", err)
	}

	// Both the subtask's and the parent's work reaches master.
	testgit.Git(t, repoDir, "checkout", "master")
	masterSubtaskFile := filepath.Join(repoDir, "subtask_work.txt")
	masterParentFile := filepath.Join(repoDir, "parent_work.txt")
	if _, err := os.Stat(masterSubtaskFile); err != nil {
		t.Fatalf("subtask file should be on master after parent merge: %v", err)
	}
	if _, err := os.Stat(masterParentFile); err != nil {
		t.Fatalf("parent file should be on master after parent merge: %v", err)
	}
}

// TestMergeBranch_ConflictDetection aborts the merge and returns an error when a conflict occurs and no
// LLM config makes resolution available.
func TestMergeBranch_ConflictDetection(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	parentID := "parent-conflict"
	parent := &types.Task{
		ID:             parentID,
		ProjectID:      projectID,
		Title:          "Parent Task",
		Prompt:         "Parent prompt",
		Status:         types.StatusBacklog,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
		AutoMerge:      true,
	}
	te.store.CreateTask(parent)

	subtaskID := "subtask-conflict"
	subtask := &types.Task{
		ID:             subtaskID,
		ProjectID:      projectID,
		Title:          "Subtask",
		Prompt:         "Subtask prompt",
		Status:         types.StatusInProgress,
		ParentTaskID:   parentID,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
		AutoMerge:      true,
	}
	te.store.CreateTask(subtask)

	setup, err := te.prepareTaskExecution(projectID, subtaskID, "", "", true)
	if err != nil {
		t.Fatalf("prepareTaskExecution failed: %v", err)
	}
	if setup == nil {
		t.Fatal("prepareTaskExecution returned nil")
	}
	defer func() {
		te.releasePrepared(setup)
	}()

	parentFromDB, _ := te.store.GetTaskByID(parentID)
	if parentFromDB.Branch == "" {
		t.Fatal("parent branch should exist")
	}

	// The parent's branch holds one version of the shared file.
	parentWorktreePath, _ := te.worktreeMgr.WorktreePath(parentID)
	sharedFile := filepath.Join(parentWorktreePath, "shared.txt")
	os.WriteFile(sharedFile, []byte("parent version of the file\n"), 0o644)
	testgit.Git(t, parentWorktreePath, "add", "-A")
	testgit.Git(t, parentWorktreePath, "commit", "-m", "parent edits shared file")

	// The subtask's branch holds a different version of the same file.
	subtaskFile := filepath.Join(setup.worktreePath, "shared.txt")
	os.WriteFile(subtaskFile, []byte("subtask version of the file\n"), 0o644)
	testgit.Git(t, setup.worktreePath, "add", "-A")
	testgit.Git(t, setup.worktreePath, "commit", "-m", "subtask edits shared file")

	// The sync merge (target→task) conflicts, so resolution enters the merge_conflict
	// state instead of returning an error.
	subtaskFromDB, _ := te.store.GetTaskByID(subtaskID)
	err = te.MergeBranch(projectID, subtaskID, subtaskFromDB)

	// MergeBranch returns nil while the sync holds the task in merge_conflict, and the
	// final merge (task→target) is skipped.
	if err != nil {
		t.Fatalf("mergeBranch should return nil when sync enters merge_conflict state: %v", err)
	}

	subtaskFromDB, _ = te.store.GetTaskByID(subtaskID)
	if !subtaskFromDB.HasMergeConflict {
		t.Fatalf("expected has_merge_conflict=true, got false")
	}

	// The parent branch keeps its own content; the sync merge commits nothing.
	content, _ := os.ReadFile(sharedFile)
	if string(content) != "parent version of the file\n" {
		t.Errorf("parent worktree should be unchanged, got: %q", string(content))
	}
}

// TestMergeBranch_ParentDiffStatsAfterSubtaskMerge shows the merged commits in the parent's diff stats once
// a subtask has merged into the parent's branch, which is what drives the card's "Commit and move to done"
// button. The parent was never started: it has a branch but no recorded base_ref/base_commit.
func TestMergeBranch_ParentDiffStatsAfterSubtaskMerge(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID := setupExecutorWithGitForSubtask(t)

	parentID := "parent-stats"
	parent := &types.Task{
		ID:        parentID,
		ProjectID: projectID,
		Title:     "Parent Task",
		Prompt:    "Parent prompt",
		Status:    types.StatusBacklog,
	}
	te.store.CreateTask(parent)

	subtaskID := "subtask-stats"
	subtask := &types.Task{
		ID:           subtaskID,
		ProjectID:    projectID,
		Title:        "Subtask",
		Prompt:       "Subtask prompt",
		Status:       types.StatusReview,
		Branch:       "task/" + subtaskID,
		ParentTaskID: parentID,
	}
	te.store.CreateTask(subtask)

	// Subtask branch with its own commit (branched from master).
	testgit.Git(t, repoDir, "branch", subtask.Branch, "master")
	testgit.Git(t, repoDir, "checkout", subtask.Branch)
	os.WriteFile(filepath.Join(repoDir, "subtask_merged.txt"), []byte("subtask work\n"), 0o644)
	testgit.Git(t, repoDir, "add", "subtask_merged.txt")
	testgit.Git(t, repoDir, "commit", "-m", "subtask work")
	// The project's main checkout is on master when the parent branch is created.
	testgit.Git(t, repoDir, "checkout", "master")

	// Parent branch + worktree are auto-created (parent never started — no
	// base_ref/base_commit recorded).
	parentFromDB, _ := te.store.GetTaskByID(parentID)
	if err := te.EnsureParentBranch(projectID, parentFromDB); err != nil {
		t.Fatalf("EnsureParentBranch failed: %v", err)
	}
	parentFromDB, _ = te.store.GetTaskByID(parentID)
	if parentFromDB.Branch == "" {
		t.Fatal("parent should have a branch after EnsureParentBranch")
	}

	if ev := te.computeTaskDiffStats(projectID, parentID); ev != nil {
		t.Fatalf("expected no diff stats before the merge, got %+v", ev)
	}

	subtaskFromDB, _ := te.store.GetTaskByID(subtaskID)
	if err := te.MergeBranch(projectID, subtaskID, subtaskFromDB); err != nil {
		t.Fatalf("MergeBranch failed: %v", err)
	}

	ev := te.computeTaskDiffStats(projectID, parentID)
	if ev == nil {
		t.Fatal("expected diff stats for the parent after the subtask merge")
	}
	if ev.TaskID != parentID || ev.ProjectID != projectID {
		t.Errorf("unexpected event identity: task=%q project=%q", ev.TaskID, ev.ProjectID)
	}
	if !ev.HasCommittedChanges {
		t.Error("expected HasCommittedChanges for the merged subtask changes")
	}
	if ev.FilesN != 1 {
		t.Errorf("expected 1 changed file, got %d", ev.FilesN)
	}
	if ev.TrackedAdd != 1 {
		t.Errorf("expected 1 added line, got %d", ev.TrackedAdd)
	}
	if _, ok := ev.ChangedHashes["subtask_merged.txt"]; !ok {
		t.Errorf("expected subtask_merged.txt in changed hashes, got keys: %v", hashKeys(ev.ChangedHashes))
	}
	if ev.AlreadyMerged {
		t.Error("parent branch is not yet merged into main — AlreadyMerged must be false")
	}
}

func hashKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// TestMergeBranch_RootTaskLandsOnItsNamedBaseBranch: the base_ref a root task carries is where its work
// has to arrive — the project's own branch, or the branch name a person typed in Edit Task — and
// nowhere else.
func TestMergeBranch_RootTaskLandsOnItsNamedBaseBranch(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		base   string
		origin string // a branch the work must NOT reach
	}{
		{name: "the project's own branch", base: "master"},
		{name: "a base branch the person chose", base: "develop", origin: "master"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			te, repoDir, projectID, _ := setupExecutorWithGit(t)

			if tc.base != "master" {
				testgit.Git(t, repoDir, "branch", tc.base, "master")
			}
			// A commit already on the base branch, so the merge has something to land on.
			testgit.Git(t, repoDir, "checkout", tc.base)
			testgit.WriteFile(t, repoDir, "base_update.txt", "base update\n")
			testgit.Git(t, repoDir, "add", "base_update.txt")
			testgit.Git(t, repoDir, "commit", "-m", "base update")

			taskID := "root-base-" + tc.base
			task := &types.Task{
				ID:             taskID,
				ProjectID:      projectID,
				Title:          "Root Task",
				Prompt:         "Root task prompt",
				Status:         types.StatusInProgress,
				Branch:         "task/" + taskID,
				BaseRef:        tc.base,
				LlamaServerURL: "http://localhost:8080",
				ModelName:      "test-model",
			}
			te.store.CreateTask(task)

			testgit.Git(t, repoDir, "branch", task.Branch, tc.base)
			testgit.Git(t, repoDir, "checkout", task.Branch)
			testgit.WriteFile(t, repoDir, "task_file.txt", "task changes\n")
			testgit.Git(t, repoDir, "add", "task_file.txt")
			testgit.Git(t, repoDir, "commit", "-m", "task work")
			taskCommit := testgit.GitOutput(t, repoDir, "rev-parse", "HEAD")

			if err := te.MergeBranch(projectID, taskID, task); err != nil {
				t.Fatalf("MergeBranch failed: %v", err)
			}

			if out := runGitCmd(repoDir, "merge-base", "--is-ancestor", taskCommit, tc.base); out.exitCode != 0 {
				t.Errorf("the task commit is not on %s: %s", tc.base, out.output)
			}
			for _, f := range []string{"base_update.txt", "task_file.txt"} {
				if out := runGitCmd(repoDir, "show", tc.base+":"+f); out.exitCode != 0 {
					t.Errorf("%s is missing from %s: %s", f, tc.base, out.output)
				}
			}
			if got := runGitCmd(repoDir, "show", tc.base+":task_file.txt").output; strings.TrimSpace(got) != "task changes" {
				t.Errorf("%s:task_file.txt = %q", tc.base, got)
			}
			if tc.origin != "" {
				if out := runGitCmd(repoDir, "merge-base", "--is-ancestor", taskCommit, tc.origin); out.exitCode == 0 {
					t.Errorf("the task commit reached %s too — the merge must target %s", tc.origin, tc.base)
				}
			}
		})
	}
}

// TestPrepareTaskExecution_BranchPersists stores the branch in the DB and keeps it through the move
// handler's reload-before-update pattern. The reload picks up the branch prepareTaskExecution set, because
// UpdateTask writes the whole row and a stale object would write the branch back to "".
func TestPrepareTaskExecution_BranchPersists(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	parentID := "parent-persist"
	parent := &types.Task{
		ID:             parentID,
		ProjectID:      projectID,
		Title:          "Parent Task",
		Status:         types.StatusBacklog,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
	}
	te.store.CreateTask(parent)

	subtaskID := "subtask-persist"
	subtask := &types.Task{
		ID:             subtaskID,
		ProjectID:      projectID,
		Title:          "Subtask",
		Status:         types.StatusBacklog,
		ParentTaskID:   parentID,
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
		AutoMerge:      true,
	}
	te.store.CreateTask(subtask)

	staleTask, _ := te.store.GetTaskByID(subtaskID)
	if staleTask.Branch != "" {
		t.Fatalf("subtask should have no branch initially, got %q", staleTask.Branch)
	}

	// A status written from the stale row is what the handler stores before StartTask.
	staleTask.Status = types.StatusInProgress
	if err := te.store.UpdateTask(staleTask); err != nil {
		t.Fatalf("UpdateTask failed: %v", err)
	}

	setup, err := te.prepareTaskExecution(projectID, subtaskID, "", "", true)
	if err != nil {
		t.Fatalf("prepareTaskExecution failed: %v", err)
	}
	defer func() {
		te.releasePrepared(setup)
	}()

	taskFromDB, _ := te.store.GetTaskByID(subtaskID)
	if taskFromDB.Branch == "" {
		t.Fatal("branch should be set in DB after prepareTaskExecution")
	}
	branch := taskFromDB.Branch

	// The handler reloads the row before UpdateTask, which is what keeps the branch.
	reloaded, err := te.store.GetTaskByID(subtaskID)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	reloaded.Status = types.StatusInProgress // handler's status
	if err := te.store.UpdateTask(reloaded); err != nil {
		t.Fatalf("UpdateTask failed: %v", err)
	}

	taskFromDB, _ = te.store.GetTaskByID(subtaskID)
	if taskFromDB.Branch == "" {
		t.Fatal("branch should NOT be cleared by reload-and-update")
	}
	if taskFromDB.Branch != branch {
		t.Errorf("branch changed: was %q, now %q", branch, taskFromDB.Branch)
	}
}

// TestEnsureParentBranch_RecoverMissingBranch creates the branch again when the DB names one that git does
// not hold, which is what a failed CreateWorktree leaves behind.
func TestEnsureParentBranch_RecoverMissingBranch(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	parentID := "parent-recover-branch"
	branchName := "task/parent-recover-branch"
	parent := &types.Task{
		ID:        parentID,
		ProjectID: projectID,
		Title:     "Parent Recover",
		Prompt:    "Parent prompt",
		Status:    types.StatusBacklog,
		Branch:    branchName, // pre-set branch that doesn't exist in git
	}
	te.store.CreateTask(parent)

	// The DB names a branch that git does not hold.
	err := te.EnsureParentBranch(projectID, parent)
	if err != nil {
		t.Fatalf("EnsureParentBranch should recover missing branch: %v", err)
	}

	cmd := exec.Command("git", "-C", repoDir, "rev-parse", "--verify", branchName)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("branch %q should exist after recovery: %s", branchName, string(out))
	}
}

// TestEnsureParentBranch_FailsWhenRepoCorrupted reports an error when a corrupted git repo leaves
// EnsureParentBranch() no way to create the branch.
func TestEnsureParentBranch_FailsWhenRepoCorrupted(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	parentID := "parent-corrupted-repo"
	parent := &types.Task{
		ID:        parentID,
		ProjectID: projectID,
		Title:     "Parent Corrupted",
		Prompt:    "Parent prompt",
		Status:    types.StatusBacklog,
	}
	te.store.CreateTask(parent)

	// Removing the git directory makes CreateWorktree fail.
	os.RemoveAll(filepath.Join(repoDir, ".git"))

	err := te.EnsureParentBranch(projectID, parent)
	if err == nil {
		t.Fatal("EnsureParentBranch should fail when git repo is corrupted")
	}
}

// TestMergeBranch_RecoverMissingBranch finds the old branch carrying the same slug when git no longer
// holds the task's branch, and points the task's branch reference at it.
func TestMergeBranch_RecoverMissingBranch(t *testing.T) {
	t.Parallel()
	te, repoDir, projectID, _ := setupExecutorWithGit(t)

	// The task's branch name is one git does not hold: InitTask cleared the branch and
	// generated a new random suffix.
	parentID := "parent-missing-branch"
	oldBranch := "task/count-files-abc123" // exists in git
	newBranch := "task/count-files-xyz789" // in DB but missing in git

	testgit.Git(t, repoDir, "branch", oldBranch, "HEAD")
	// A commit on the old branch is the work the merge must carry.
	testgit.Git(t, repoDir, "checkout", oldBranch)
	os.WriteFile(filepath.Join(repoDir, "child-work.txt"), []byte("child work\n"), 0o644)
	testgit.Git(t, repoDir, "add", "child-work.txt")
	testgit.Git(t, repoDir, "commit", "-m", "Child merge work")
	testgit.Git(t, repoDir, "checkout", "master")

	parent := &types.Task{
		ID:        parentID,
		ProjectID: projectID,
		Title:     "Count Files",
		Prompt:    "Count files",
		Status:    types.StatusDone,
		Branch:    newBranch, // doesn't exist in git
		BaseRef:   "master",
	}
	te.store.CreateTask(parent)

	if te.merge.branchExists(projectID, newBranch) {
		t.Fatal("new branch should not exist in git")
	}

	err := te.MergeBranch(projectID, parentID, parent)
	if err != nil {
		t.Fatalf("MergeBranch should succeed after recovery: %v", err)
	}

	reloaded, _ := te.store.GetTaskByID(parentID)
	if reloaded.Branch != oldBranch {
		t.Fatalf("branch should be updated to old branch: expected %q, got %q", oldBranch, reloaded.Branch)
	}

	cmd := exec.Command("git", "-C", repoDir, "log", "--oneline", "master")
	out, _ := cmd.Output()
	if !strings.Contains(string(out), "Child merge work") {
		t.Fatalf("master should contain child merge work:\n%s", string(out))
	}
}

// seedThread seeds a task's thread with a user prompt followed by an
// assistant reply so that StartTask persists the autostarted flag and returns
// early without invoking the LLM.
func seedThread(t *testing.T, s *store.Store, taskID, threadID, prompt string) {
	t.Helper()
	now := time.Now().UTC()
	for _, m := range []*types.TaskMessage{
		{ID: taskID + "-u", TaskID: taskID, ThreadID: threadID, Role: "user", Content: prompt, CreatedAt: now},
		{ID: taskID + "-a", TaskID: taskID, ThreadID: threadID, Role: "assistant", Content: "Done.", CreatedAt: now},
	} {
		if err := s.CreateTaskMessage(m); err != nil {
			t.Fatal(err)
		}
	}
}

// TestResolveMergeTarget_ChildNeverAnswersItsOwnBaseRef reports a child's merge target to the board, the
// Review message and the commit-and-done line, never the base_ref left on the child itself.
func TestResolveMergeTarget_ChildNeverAnswersItsOwnBaseRef(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	if err := te.store.UpdateProjectOriginBranch(projectID, "master"); err != nil {
		t.Fatalf("set origin branch: %v", err)
	}

	now := time.Now().UTC()
	parent := &types.Task{
		ID:             "stale-target-parent",
		ProjectID:      projectID,
		Title:          "Parent",
		Status:         types.StatusBacklog,
		Branch:         "task/stale-target-parent-x7q2",
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := te.store.CreateTask(parent); err != nil {
		t.Fatalf("create parent: %v", err)
	}
	child := &types.Task{
		ID:             "stale-target-child",
		ProjectID:      projectID,
		Title:          "Child",
		Status:         types.StatusInProgress,
		ParentTaskID:   parent.ID,
		BaseRef:        "release",
		BaseCommit:     "0123456789abcdef0123456789abcdef01234567",
		LlamaServerURL: "http://localhost:8080",
		ModelName:      "test-model",
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := te.store.CreateTask(child); err != nil {
		t.Fatalf("create child: %v", err)
	}

	if got := te.ResolveMergeTarget(projectID, child); got != parent.Branch {
		t.Errorf("merge target = %q, want the parent's branch %q", got, parent.Branch)
	}

	// mergeInto creates the parent's branch later, so an unbranched parent reads as the origin branch.
	parent.Branch = ""
	if err := te.store.UpdateTask(parent); err != nil {
		t.Fatalf("clear parent branch: %v", err)
	}
	if got := te.ResolveMergeTarget(projectID, child); got != "master" {
		t.Errorf("merge target with an unbranched parent = %q, want %q", got, "master")
	}
}
