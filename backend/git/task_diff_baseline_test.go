package git

import (
	"testing"

	"mike/backend/store"
	"mike/backend/types"
)

// TaskDiffBaseline names the ref a task's diff is computed against. Each case here is one link in that chain.

type diffBaselineEnv struct {
	repoDir    string
	mainBranch string
	forkPoint  string // the commit the task branch was cut at
	taskBranch string
	task       *types.Task
	store      *store.Store
	wm         *WorktreeManager
}

// forkThread points the task's current thread at gitBranch, as a fork does.
func (f *diffBaselineEnv) forkThread(t *testing.T, threadID, gitBranch string) {
	t.Helper()
	if err := f.store.CreateThread(&types.TaskThread{
		ID: threadID, TaskID: f.task.ID, Name: threadID, IsActive: true, GitBranch: gitBranch,
	}); err != nil {
		t.Fatal(err)
	}
	f.task.CurrentThreadID = threadID
	if err := f.store.UpdateTask(f.task); err != nil {
		t.Fatal(err)
	}
}

func (f *diffBaselineEnv) commitOnTaskBranch(t *testing.T, name, content, message string) {
	t.Helper()
	wtPath, err := f.wm.WorktreePath(f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, wtPath, name, content)
	runGit(t, wtPath, "add", name)
	runGit(t, wtPath, "commit", "-m", message)
}

// newDiffBaselineEnv returns a task branch with one commit of its own, cut at forkPoint, with a real
// worktree so merge-base can run in it.
func newDiffBaselineEnv(t *testing.T) *diffBaselineEnv {
	t.Helper()

	repoDir, taskID, s, _, wm := setupTestRepo(t)
	mainBranch, err := wm.gitCurrentBranch(repoDir)
	if err != nil || mainBranch == "" || mainBranch == "HEAD" {
		t.Fatalf("the fixture repo holds a commit, so rev-parse must name its branch: got %q (err %v)", mainBranch, err)
	}
	taskBranch := "task/" + taskID
	if _, _, err := wm.CreateWorktree("test-project", taskID, taskBranch, ""); err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	f := &diffBaselineEnv{
		repoDir:    repoDir,
		mainBranch: mainBranch,
		forkPoint:  revParse(t, repoDir, "HEAD"),
		taskBranch: taskBranch,
		store:      s,
		wm:         wm,
	}
	task, err := s.GetTaskByID(taskID)
	if err != nil {
		t.Fatal(err)
	}
	f.task = task
	f.commitOnTaskBranch(t, "task-work.txt", "authored by the task\n", "task commit")
	return f
}

func TestTaskDiffBaselinePinnedCommitOutlivesTheBranchItCameFrom(t *testing.T) {
	f := newDiffBaselineEnv(t)

	// The target branch moves forward after the task started.
	writeFile(t, f.repoDir, "someone-else.txt", "not this task's change\n")
	runGit(t, f.repoDir, "add", "someone-else.txt")
	runGit(t, f.repoDir, "commit", "-m", "another branch moved")

	f.task.BaseRef = f.mainBranch
	f.task.BaseCommit = f.forkPoint
	if got := f.wm.TaskDiffBaseline(f.task); got != f.forkPoint {
		t.Errorf("baseline = %q, want the pinned %q: diffing the moved branch shows commits this task "+
			"never made", got, f.forkPoint)
	}
}

func TestTaskDiffBaselineDeletedBaseRefFallsBackToDivergence(t *testing.T) {
	f := newDiffBaselineEnv(t)

	// The recorded base ref no longer resolves.
	runGit(t, f.repoDir, "branch", "explore/idea", f.forkPoint)
	runGit(t, f.repoDir, "branch", "-D", "explore/idea")

	f.task.BaseRef = "explore/idea"
	if got := f.wm.TaskDiffBaseline(f.task); got != f.forkPoint {
		t.Errorf("baseline = %q, want the divergence point %q of %s", got, f.forkPoint, f.taskBranch)
	}
}

func TestTaskDiffBaselineForkedThreadUsesMergeBase(t *testing.T) {
	f := newDiffBaselineEnv(t)

	// A thread is forked off the task branch, then the task keeps committing.
	forkBranch := "thread/forked-idea"
	runGit(t, f.repoDir, "branch", forkBranch, f.taskBranch)
	forkPoint := revParse(t, f.repoDir, forkBranch)
	f.commitOnTaskBranch(t, "after-fork.txt", "work the fork never saw\n", "commit after the fork")

	f.forkThread(t, "thread-row-1", forkBranch)
	f.task.BaseRef = f.mainBranch

	if got := f.wm.TaskDiffBaseline(f.task); got != forkPoint {
		t.Errorf("baseline = %q, want the fork's merge-base %q: the recorded base predates the fork, so "+
			"the panel shows the other thread's work as this task's", got, forkPoint)
	}
}

func TestTaskDiffBaselineThreadOnTheTaskBranchKeepsTheRecordedBase(t *testing.T) {
	f := newDiffBaselineEnv(t)

	// A thread whose branch is the task branch holds all of the task's changes itself.
	f.forkThread(t, "thread-row-2", f.taskBranch)
	f.task.BaseRef = f.mainBranch
	f.task.BaseCommit = f.forkPoint

	if got := f.wm.TaskDiffBaseline(f.task); got != f.forkPoint {
		t.Errorf("baseline = %q, want the recorded %q", got, f.forkPoint)
	}
}

// parentWithSubtaskEnv is a parent that never ran its own turn. EnsureParentBranch gave it the branch and the
// worktree that its subtask merged into, so its branch holds only the subtask's commit, its worktree is clean,
// and its row records no base commit.
type parentWithSubtaskEnv struct {
	repoDir    string
	mainBranch string
	forkPoint  string // the commit the parent's branch was cut at
	parent     *types.Task
	wm         *WorktreeManager
}

func newParentWithSubtaskEnv(t *testing.T) *parentWithSubtaskEnv {
	t.Helper()

	repoDir, _, s, _, wm := setupTestRepo(t)
	mainBranch, err := wm.gitCurrentBranch(repoDir)
	if err != nil || mainBranch == "" || mainBranch == "HEAD" {
		t.Fatalf("the fixture repo holds a commit, so rev-parse must name its branch: got %q (err %v)", mainBranch, err)
	}

	parent := &types.Task{ID: "parent-row", ProjectID: "test-project", Title: "parent", Status: types.StatusInProgress}
	if err := s.CreateTask(parent); err != nil {
		t.Fatal(err)
	}
	child := &types.Task{ID: "child-row", ProjectID: "test-project", Title: "child", Status: types.StatusInProgress, ParentTaskID: parent.ID}
	if err := s.CreateTask(child); err != nil {
		t.Fatal(err)
	}

	parentBranch := "task/parent-aaa"
	if _, _, err := wm.CreateWorktree("test-project", parent.ID, parentBranch, ""); err != nil {
		t.Fatalf("create parent worktree: %v", err)
	}
	parent.Branch = parentBranch
	forkPoint := revParse(t, repoDir, "HEAD")

	childWt, _, err := wm.CreateWorktree("test-project", child.ID, "task/child-bbb", parentBranch)
	if err != nil {
		t.Fatalf("create child worktree: %v", err)
	}
	writeFile(t, childWt, "subtask-feature.txt", "authored by the subtask\n")
	runGit(t, childWt, "add", "subtask-feature.txt")
	runGit(t, childWt, "commit", "-m", "subtask work")

	parentWt, err := wm.WorktreePath(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, parentWt, "merge", "--no-edit", "task/child-bbb")

	return &parentWithSubtaskEnv{repoDir: repoDir, mainBranch: mainBranch, forkPoint: forkPoint, parent: parent, wm: wm}
}

// landOnMain is a separate task's work reaching the base branch after the parent's branch was cut.
func (f *parentWithSubtaskEnv) landOnMain(t *testing.T, name, content string) {
	t.Helper()
	writeFile(t, f.repoDir, name, content)
	runGit(t, f.repoDir, "add", name)
	runGit(t, f.repoDir, "commit", "-m", "another task landed on "+f.mainBranch)
}

// A base_ref names the branch that the task's work joins, and other tasks keep merging into it. A row that never ran
// its own turn has no pinned commit, so a resolvable base_ref is measured from where the task's branch left
// that branch. Measured from its tip, work this task never made shows as this task's deletions.
func TestTaskDiffBaselineLiveBaseRefMeasuresFromTheForkPoint(t *testing.T) {
	f := newParentWithSubtaskEnv(t)
	f.landOnMain(t, "someone-else.txt", "merged into "+f.mainBranch+" by a separate task\n")
	f.parent.BaseRef = f.mainBranch

	base := f.wm.TaskDiffBaseline(f.parent)
	if base != f.forkPoint {
		t.Errorf("baseline = %q, want the fork point %q: the tip of %s holds commits this task never made",
			base, f.forkPoint, f.mainBranch)
	}

	diff, err := f.wm.GetTaskDiff(f.parent.ID, base, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := diff.Tracked["someone-else.txt"]; ok {
		t.Error("the committed half lists someone-else.txt, which this task never touched: the panel draws " +
			"another task's work as this task's deletions")
	}
	file, ok := diff.Tracked["subtask-feature.txt"]
	if !ok {
		t.Fatalf("the committed half omits the subtask's merged file; it holds %q", diff.CommittedHalf())
	}
	if !file.HasCommitted {
		t.Error("the subtask's merged file is not marked as committed work")
	}
}

// The card's primary action reads the same comparison: has_committed_changes is the committed half being
// non-empty. Measured from the live tip, work the base branch already carries is no change at all, so the card
// of a parent holding its subtasks' merges offers no commit.
func TestTaskDiffBaselineLiveBaseRefCountsTheSubtasksWorkAsCommitted(t *testing.T) {
	f := newParentWithSubtaskEnv(t)
	// The same file with the same content, so the tip already holds it and the comparison from the tip is empty.
	f.landOnMain(t, "subtask-feature.txt", "authored by the subtask\n")
	f.parent.BaseRef = f.mainBranch

	diff, err := f.wm.GetTaskDiff(f.parent.ID, f.wm.TaskDiffBaseline(f.parent), "")
	if err != nil {
		t.Fatal(err)
	}
	if !diff.HasCommittedWork() {
		t.Errorf("the committed half against the tip of %s is empty, so the card offers no commit for work its "+
			"subtasks merged", f.mainBranch)
	}
}

func TestTaskDiffBaselineUnknownTaskNamesNoBaseline(t *testing.T) {
	_, _, _, _, wm := setupTestRepo(t)
	if got := wm.TaskDiffBaseline(nil); got != "" {
		t.Errorf("baseline for no task = %q, want empty", got)
	}
}

// The links below TaskDiffBaseline: a recorded baseline is kept only when it is a meaningful diff
// baseline for this task's branch. An unset one, one that equals the task's own branch (a structurally
// empty diff), one typed in before the branch existed, and one naming a branch that other work has moved all
// fall
// back to the divergence point, and a task with no branch has nothing to resolve against, so its recorded
// name passes through.
func TestResolveTaskBaselineKeepsOnlyAMeaningfulRecordedBase(t *testing.T) {
	repoDir, _, _, _, wm := setupTestRepo(t)

	mainBranch, err := wm.gitCurrentBranch(repoDir)
	if err != nil || mainBranch == "" || mainBranch == "HEAD" {
		t.Fatalf("the fixture repo holds a commit, so rev-parse must name its branch: got %q (err %v)", mainBranch, err)
	}
	forkPoint := revParse(t, repoDir, "HEAD")

	// Fork a task branch with a commit on it.
	runGit(t, repoDir, "branch", "task/baseline-check")
	runGit(t, repoDir, "checkout", "task/baseline-check")
	writeFile(t, repoDir, "work.txt", "work\n")
	runGit(t, repoDir, "add", "work.txt")
	runGit(t, repoDir, "commit", "-m", "task work")
	task := &types.Task{Branch: "task/baseline-check"}

	if got := wm.resolveTaskBaseline(repoDir, mainBranch, task); got != forkPoint {
		t.Errorf("empty baseline = %q, want divergence point %q", got, forkPoint)
	}

	own := *task
	own.BaseRef = "task/baseline-check"
	if got := wm.resolveTaskBaseline(repoDir, mainBranch, &own); got != forkPoint {
		t.Errorf("own-branch baseline = %q, want divergence point %q", got, forkPoint)
	}

	// The base branch moves after this task's branch left it, so the recorded name says only where to look.
	runGit(t, repoDir, "checkout", mainBranch)
	writeFile(t, repoDir, "landed-later.txt", "another task's work\n")
	runGit(t, repoDir, "add", "landed-later.txt")
	runGit(t, repoDir, "commit", "-m", "the base branch moved")
	runGit(t, repoDir, "checkout", "task/baseline-check")

	valid := *task
	valid.BaseRef = mainBranch
	if got := wm.resolveTaskBaseline(repoDir, mainBranch, &valid); got != forkPoint {
		t.Errorf("branch-name baseline = %q, want the fork point %q: the tip of %s holds work this task never "+
			"made, which would read as this task's deletions", got, forkPoint, mainBranch)
	}

	// A task without a branch passes the recorded baseline through untouched
	// (nothing to resolve a divergence point against).
	noBranch := &types.Task{BaseRef: "explore/idea"}
	if got := wm.resolveTaskBaseline(repoDir, mainBranch, noBranch); got != "explore/idea" {
		t.Errorf("no-branch baseline = %q, want pass-through %q", got, "explore/idea")
	}
}

func TestResolveDiffBaseline_RejectsFatalBaseRef(t *testing.T) {
	_, taskID, _, _, wm := setupTestRepo(t)

	// A "fatal:" baseRef should be treated as empty
	result := wm.resolveDiffBaseline(taskID, "fatal: Needed a single revision", "task/test-task", "")
	if result != "" {
		t.Errorf("expected empty string for fatal baseRef, got %q", result)
	}
}
