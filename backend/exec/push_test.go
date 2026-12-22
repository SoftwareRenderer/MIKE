package exec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/errs"
	"mike/backend/git"
	"mike/backend/store"
	"mike/backend/testutil/testgit"
	"mike/backend/testutil/teststore"
	"mike/backend/types"
)

// pushFixture is a push-mode project beside a bare repository playing the remote, so a push has somewhere
// real to land and the test reads the answer back with git rather than with a fake.
type pushFixture struct {
	te       *TaskExecutor
	s        *store.Store
	task     *types.Task
	dir      string
	origin   string
	repo     string
	worktree string
}

const (
	pushProjectID = "push-proj"
	pushTaskID    = "push-task"
	pushBranch    = "task/publish"
)

func setupPush(t *testing.T) *pushFixture {
	t.Helper()
	tmp := t.TempDir()
	origin := filepath.Join(tmp, "origin.git")
	repo := filepath.Join(tmp, "repo")
	worktreesDir := filepath.Join(tmp, "worktrees")
	dbPath := filepath.Join(tmp, "test.db")

	for _, dir := range []string{repo, worktreesDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	testgit.Git(t, tmp, "init", "--bare", "--initial-branch=main", origin)
	testgit.Git(t, repo, "init", "--initial-branch=main")
	// The identity a merge commit needs, in the repository rather than on one command line: MIKE runs
	// the catch-up merge itself, and the server hands git no identity of the developer's.
	testgit.Git(t, repo, "config", "user.email", "test@test.com")
	testgit.Git(t, repo, "config", "user.name", "Test")
	testgit.WriteFile(t, repo, "a.txt", "one\n")
	testgit.WriteFile(t, repo, "b.txt", "two\n")
	testgit.Git(t, repo, "add", "a.txt", "b.txt")
	testgit.Git(t, repo, "commit", "-m", "initial")
	testgit.Git(t, repo, "remote", "add", "origin", origin)
	testgit.Git(t, repo, "push", "origin", "main")

	s := teststore.StoreIn(t, dbPath)
	cfgStore := teststore.ConfigStore(t, s, dbPath)
	cfgStore.SetWorkspaceDirOverride(worktreesDir)

	project := &types.Project{ID: pushProjectID, Name: "push", Path: repo, OriginBranch: "main", PushInsteadOfMerge: true}
	if err := s.CreateProject(project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := &types.Task{
		ID:              pushTaskID,
		ProjectID:       pushProjectID,
		Title:           "Publish this",
		Prompt:          "the prompt",
		Status:          types.StatusReview,
		Branch:          pushBranch,
		BaseRef:         "main",
		AutoMerge:       true,
		CurrentThreadID: "thread-push",
	}
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	worktreeMgr := git.NewWorktreeManager(s, cfgStore)
	appStreamMgr := newTestStreamMgr(t, s, worktreeMgr)
	te := newTestExecutorWith(t, Deps{
		Store:        s,
		ConfigStore:  cfgStore,
		AppStreamMgr: appStreamMgr,
		WorktreeMgr:  worktreeMgr,
		CommitQueue:  NewCommitQueue(),
	})

	wtPath, _, err := worktreeMgr.CreateWorktree(pushProjectID, pushTaskID, pushBranch, "main")
	if err != nil {
		t.Fatalf("create the task worktree: %v", err)
	}

	f := &pushFixture{te: te, s: s, task: task, dir: tmp, origin: origin, repo: repo, worktree: wtPath}
	// The branch is worth publishing only once it carries work of its own.
	testgit.WriteFile(t, wtPath, "a.txt", "one, edited by the task\n")
	testgit.Git(t, wtPath, "add", "a.txt")
	testgit.Git(t, wtPath, "commit", "-m", "the task's work")
	return f
}

// publishFromElsewhere clones the remote, commits on branch as someone else, and pushes it back.
func (f *pushFixture) publishFromElsewhere(t *testing.T, branch, file, content string) string {
	t.Helper()
	other := filepath.Join(f.dir, "other-"+strings.ReplaceAll(branch, "/", "-"))
	testgit.Git(t, f.dir, "clone", f.origin, other)
	testgit.Git(t, other, "checkout", "-B", branch, "origin/main")
	testgit.WriteFile(t, other, file, content)
	testgit.Git(t, other, "add", file)
	testgit.Git(t, other, "commit", "-m", "someone else's work on "+branch)
	testgit.Git(t, other, "push", "origin", branch)
	return testgit.GitOutput(t, other, "rev-parse", "HEAD")
}

// remoteHead is what the remote holds under a branch, or "" when it holds nothing there.
func remoteHead(t *testing.T, origin, branch string) string {
	t.Helper()
	cmd := git.Command(origin, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func localHead(t *testing.T, repo, ref string) string {
	t.Helper()
	return testgit.GitOutput(t, repo, "rev-parse", ref)
}

func threadNotes(t *testing.T, s *store.Store, taskID, threadID string) []string {
	t.Helper()
	rows, err := s.TaskMessages(taskID, threadID)
	if err != nil {
		t.Fatalf("read the thread: %v", err)
	}
	var out []string
	for _, m := range rows {
		out = append(out, m.Content)
	}
	return out
}

func notePresent(t *testing.T, s *store.Store, taskID, want string) bool {
	t.Helper()
	for _, note := range threadNotes(t, s, taskID, "thread-push") {
		if strings.Contains(note, want) {
			return true
		}
	}
	return false
}

// TestPushBranchPublishesTheBranchAndMergesNothing: the click's work reaches the remote under its own
// name, and the base branch — locally and on the remote — still holds what it held.
func TestPushBranchPublishesTheBranchAndMergesNothing(t *testing.T) {
	f := setupPush(t)
	baseBefore := localHead(t, f.repo, "main")

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}

	if got, want := remoteHead(t, f.origin, pushBranch), localHead(t, f.repo, pushBranch); got != want || got == "" {
		t.Errorf("the remote holds %q under %s, want the task branch tip %q", got, pushBranch, want)
	}
	if got := remoteHead(t, f.origin, "main"); got != baseBefore {
		t.Errorf("the remote's main moved from %s to %s — publishing must not merge", baseBefore, got)
	}
	if got := localHead(t, f.repo, "main"); got != baseBefore {
		t.Errorf("the local main moved from %s to %s — publishing must not merge", baseBefore, got)
	}
	if !notePresent(t, f.s, pushTaskID, "Branch "+pushBranch+" pushed to origin") {
		t.Errorf("the thread never said the branch was published: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
}

// TestPushBranchCatchesTheTaskUpWithTheRemoteBase: what someone else published to the base branch is
// merged into the task before it is pushed, even when this checkout never fetched it.
func TestPushBranchCatchesTheTaskUpWithTheRemoteBase(t *testing.T) {
	f := setupPush(t)
	theirs := f.publishFromElsewhere(t, "main", "b.txt", "two, rewritten elsewhere\n")

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}

	if err := git.Command(f.repo, "merge-base", "--is-ancestor", theirs, pushBranch).Run(); err != nil {
		t.Errorf("the task branch never took in %s, which the remote already held", theirs)
	}
	if remoteHead(t, f.origin, pushBranch) == "" {
		t.Error("the branch was not published")
	}
}

// TestPushBranchRefusesAProjectWithoutARemote: nothing is invented and nothing is created — the click is
// refused in the remote's own words, and the task keeps its work.
func TestPushBranchRefusesAProjectWithoutARemote(t *testing.T) {
	f := setupPush(t)
	testgit.Git(t, f.repo, "remote", "remove", "origin")

	err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task)
	if err == nil {
		t.Fatal("a project with no remote published something")
	}
	if !errs.IsConflict(err) {
		t.Errorf("a missing remote answers %v, want a refusal the person can act on", err)
	}
	if !strings.Contains(err.Error(), "origin") {
		t.Errorf("the refusal %q does not name the remote it could not reach", err)
	}
}

// TestPushBranchRefusesADivergedRemoteBranch: the remote already holds that name under other history, so
// a plain push is refused rather than forced over it.
func TestPushBranchRefusesADivergedRemoteBranch(t *testing.T) {
	f := setupPush(t)
	theirs := f.publishFromElsewhere(t, pushBranch, "b.txt", "a different history under the same name\n")

	err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task)
	if err == nil {
		t.Fatal("a diverged branch was published")
	}
	if remoteHead(t, f.origin, pushBranch) != theirs {
		t.Errorf("the remote's copy of the branch moved from %s to %s — nothing may be forced over it",
			theirs, remoteHead(t, f.origin, pushBranch))
	}
}

// TestPushBranchLeavesTheConflictToTheResolver: the catch-up conflicts, so the branch is flagged for the
// model and nothing is published over an unresolved conflict.
func TestPushBranchLeavesTheConflictToTheResolver(t *testing.T) {
	f := setupPush(t)
	f.publishFromElsewhere(t, "main", "a.txt", "one, rewritten elsewhere\n")

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
		t.Fatalf("a conflict interrupts the click rather than failing it: %v", err)
	}
	stored, err := f.s.TaskByID(pushTaskID)
	if err != nil {
		t.Fatalf("reload the task: %v", err)
	}
	if !stored.HasMergeConflict {
		t.Error("the catch-up conflict was not flagged for the resolver")
	}
	if remoteHead(t, f.origin, pushBranch) != "" {
		t.Error("a conflicted branch was published")
	}
}

// TestCommitAndMergePublishesNothingInPushMode: a run that ends with auto_merge on commits and stops. The
// person's click is what publishes a branch in this project.
func TestCommitAndMergePublishesNothingInPushMode(t *testing.T) {
	f := setupPush(t)
	testgit.WriteFile(t, f.worktree, "c.txt", "work still unstaged\n")
	testgit.Git(t, f.worktree, "add", "c.txt")

	if err := f.te.merge.CommitAndMerge(pushProjectID, pushTaskID, f.worktree, "a turn's work", true); err != nil {
		t.Fatalf("CommitAndMerge: %v", err)
	}

	if remoteHead(t, f.origin, pushBranch) != "" {
		t.Error("a run published the branch; only the click may")
	}
	if remoteHead(t, f.origin, "main") != localHead(t, f.repo, "main") {
		t.Error("a run merged into the base branch; auto_merge decides nothing in this project")
	}
}

// TestMergeBranchStillMergesASubtaskInPushMode: a child task's work lands on its parent's branch as it
// always did. The parent publishes that branch when its own click runs.
func TestMergeBranchStillMergesASubtaskInPushMode(t *testing.T) {
	f := setupPush(t)
	parent := &types.Task{
		ID:        "push-parent",
		ProjectID: pushProjectID,
		Title:     "Parent",
		Prompt:    "the prompt",
		Status:    types.StatusInProgress,
		Branch:    "task/parent",
		BaseRef:   "main",
		AutoMerge: true,
	}
	if err := f.s.CreateTask(parent); err != nil {
		t.Fatalf("create the parent task: %v", err)
	}
	testgit.Git(t, f.repo, "branch", "task/parent", "main")

	child := f.task
	child.ParentTaskID = parent.ID
	if err := f.s.UpdateTask(child); err != nil {
		t.Fatalf("adopt the parent: %v", err)
	}

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, child); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}

	if err := git.Command(f.repo, "merge-base", "--is-ancestor", pushBranch, "task/parent").Run(); err != nil {
		t.Error("the child's work never reached the parent's branch")
	}
	if remoteHead(t, f.origin, pushBranch) != "" || remoteHead(t, f.origin, "task/parent") != "" {
		t.Error("a subtask published a branch of its own")
	}
}

// publishedParent puts a parent above the fixture's task on branch. `done` is the state its click left it in,
// and `publish` is that click: without it the branch never reached the remote.
func (f *pushFixture) publishedParent(t *testing.T, id, branch string, done, publish bool) *types.Task {
	t.Helper()
	status := types.StatusInProgress
	if done {
		status = types.StatusDone
	}
	parent := &types.Task{
		ID: id, ProjectID: pushProjectID, Title: "Parent of " + id, Prompt: "the prompt",
		Status: status, Branch: branch, BaseRef: "main", AutoMerge: true, CurrentThreadID: "thread-" + id,
	}
	if err := f.s.CreateTask(parent); err != nil {
		t.Fatalf("create the parent task: %v", err)
	}
	testgit.Git(t, f.repo, "branch", branch, "main")
	if publish {
		project, err := f.s.Project(pushProjectID)
		if err != nil {
			t.Fatalf("read the project: %v", err)
		}
		if err := f.te.merge.PushBranch(pushProjectID, id, parent, project); err != nil {
			t.Fatalf("publish the parent's branch: %v", err)
		}
	}
	return parent
}

// adopt makes the fixture's task a child of parent.
func (f *pushFixture) adopt(t *testing.T, parent *types.Task) *types.Task {
	t.Helper()
	child := f.task
	child.ParentTaskID = parent.ID
	if err := f.s.UpdateTask(child); err != nil {
		t.Fatalf("adopt the parent: %v", err)
	}
	return child
}

// TestMergeBranchOfASubtaskPublishesAnAlreadyPublishedParent: the parent's click already published its branch,
// so the subtask's own delivery is the only one left that can carry its work to the remote, and the thread
// names the merge and the publish.
func TestMergeBranchOfASubtaskPublishesAnAlreadyPublishedParent(t *testing.T) {
	f := setupPush(t)
	parent := f.publishedParent(t, "push-parent", "task/parent", true, true)
	parentOnRemoteBefore := remoteHead(t, f.origin, "task/parent")
	if parentOnRemoteBefore == "" {
		t.Fatal("the fixture left the parent's branch unpublished")
	}
	child := f.adopt(t, parent)

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, child); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}

	childTip := localHead(t, f.repo, pushBranch)
	if remoteHead(t, f.origin, "task/parent") == parentOnRemoteBefore {
		t.Errorf("the remote still holds %s under %s — the subtask's work never left this repository",
			parentOnRemoteBefore, "task/parent")
	}
	if err := git.Command(f.origin, "merge-base", "--is-ancestor", childTip, "refs/heads/task/parent").Run(); err != nil {
		t.Error("the remote's copy of the parent's branch does not carry the subtask's commits")
	}
	if !notePresent(t, f.s, pushTaskID, "Branch task/publish merged into task/parent") {
		t.Errorf("the thread never said which branch was merged: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
	if !notePresent(t, f.s, pushTaskID, "Branch task/parent pushed to origin") {
		t.Errorf("the thread never said what was published: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
}

// TestMergeBranchLeavesAnUnpublishedParentToItsOwnClick: a branch the remote never carried is not waiting to be
// published, and publishing stays the parent's own act.
func TestMergeBranchLeavesAnUnpublishedParentToItsOwnClick(t *testing.T) {
	f := setupPush(t)
	parent := f.publishedParent(t, "push-parent", "task/parent", true, false)
	child := f.adopt(t, parent)

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, child); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}

	if err := git.Command(f.repo, "merge-base", "--is-ancestor", pushBranch, "task/parent").Run(); err != nil {
		t.Error("the subtask's work never reached the parent's branch")
	}
	if remoteHead(t, f.origin, "task/parent") != "" || remoteHead(t, f.origin, pushBranch) != "" {
		t.Error("a branch the remote never carried was published by a subtask's merge")
	}
}

// TestMergeBranchStopsAtAParentStillOnTheBoard: an ancestor that is not done has its own click coming, and that
// click carries every branch below it — so nothing is published past it.
func TestMergeBranchStopsAtAParentStillOnTheBoard(t *testing.T) {
	f := setupPush(t)
	parent := f.publishedParent(t, "push-parent", "task/parent", false, true)
	onRemote := remoteHead(t, f.origin, "task/parent")
	child := f.adopt(t, parent)

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, child); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}

	if got := remoteHead(t, f.origin, "task/parent"); got != onRemote {
		t.Errorf("the remote's copy of the parent's branch moved from %s to %s — that click has not happened yet",
			onRemote, got)
	}
	if remoteHead(t, f.origin, pushBranch) != "" {
		t.Error("a subtask published a branch of its own")
	}
}

// TestMergeBranchCarriesAGrandchildsWorkUpTwoBranches: the work lands on the parent's branch, that branch is
// merged up, and the one branch the remote carries is the one published.
func TestMergeBranchCarriesAGrandchildsWorkUpTwoBranches(t *testing.T) {
	f := setupPush(t)
	root := f.publishedParent(t, "push-root", "task/root", true, true)

	middle := &types.Task{
		ID: "push-middle", ProjectID: pushProjectID, Title: "Middle", Prompt: "the prompt",
		Status: types.StatusDone, Branch: "task/middle", BaseRef: "main", AutoMerge: true,
		ParentTaskID: root.ID, CurrentThreadID: "thread-push-middle",
	}
	if err := f.s.CreateTask(middle); err != nil {
		t.Fatalf("create the middle task: %v", err)
	}
	testgit.Git(t, f.repo, "branch", "task/middle", "main")
	if err := f.te.MergeBranch(pushProjectID, middle.ID, middle); err != nil {
		t.Fatalf("merge the middle task's branch: %v", err)
	}
	project, err := f.s.Project(pushProjectID)
	if err != nil {
		t.Fatalf("read the project: %v", err)
	}
	if err := f.te.merge.PushBranch(pushProjectID, root.ID, root, project); err != nil {
		t.Fatalf("publish the root's branch: %v", err)
	}

	child := f.adopt(t, middle)
	if err := f.te.MergeBranch(pushProjectID, pushTaskID, child); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}

	childTip := localHead(t, f.repo, pushBranch)
	if err := git.Command(f.origin, "merge-base", "--is-ancestor", childTip, "refs/heads/task/root").Run(); err != nil {
		t.Errorf("the remote's %s does not carry the grandchild's work: %v", "task/root", remoteHead(t, f.origin, "task/root"))
	}
	if !notePresent(t, f.s, pushTaskID, "Branch task/root pushed to origin") {
		t.Errorf("the thread never said what was published: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
}

// TestMergeBranchOfASubtaskReportsAPublishThatDidNotRun: the remote cannot be reached, so the work stayed here,
// and a delivery that stopped short is refused rather than reported as delivered. The remote stays configured:
// that is what makes this a silent remote rather than a repository with no remote at all.
func TestMergeBranchOfASubtaskReportsAPublishThatDidNotRun(t *testing.T) {
	f := setupPush(t)
	parent := f.publishedParent(t, "push-parent", "task/parent", true, true)
	child := f.adopt(t, parent)
	testgit.Git(t, f.repo, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))

	err := f.te.MergeBranch(pushProjectID, pushTaskID, child)
	if err == nil {
		t.Fatal("a subtask was delivered to a remote that could not be reached")
	}
	if !errs.IsConflict(err) {
		t.Errorf("an unreachable remote answers %v, want a refusal the person can act on", err)
	}
	if !notePresent(t, f.s, pushTaskID, "Branch task/publish merged into task/parent") {
		t.Errorf("the merge that did land went unreported: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
}

// TestMergeBranchOfASubtaskPublishesNothingWithoutARemote: a repository with no remote has nothing awaiting it,
// so the subtask is delivered where its work lands, and no push that could never run is refused on its behalf.
func TestMergeBranchOfASubtaskPublishesNothingWithoutARemote(t *testing.T) {
	f := setupPush(t)
	parent := f.publishedParent(t, "push-parent", "task/parent", true, true)
	child := f.adopt(t, parent)
	testgit.Git(t, f.repo, "remote", "remove", "origin")

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, child); err != nil {
		t.Fatalf("a repository with no remote was refused over a push that could never run: %v", err)
	}
	if err := git.Command(f.repo, "merge-base", "--is-ancestor", pushBranch, "task/parent").Run(); err != nil {
		t.Error("the subtask's work never reached the parent's branch")
	}
	if notePresent(t, f.s, pushTaskID, "pushed to origin") {
		t.Errorf("a repository with no remote claimed a publish: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
	if !notePresent(t, f.s, pushTaskID, "Branch task/publish merged into task/parent") {
		t.Errorf("the merge that did land went unreported: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
}

// TestPushBranchFailsWhenTheBranchIsGone: a name that is no longer a commit publishes nothing, and the person
// asked for this task's work to be published — so the answer has to reach them rather than close the card.
func TestPushBranchFailsWhenTheBranchIsGone(t *testing.T) {
	f := setupPush(t)
	stored := f.task
	stored.Branch = "task/never-made-abc123"

	err := f.te.MergeBranch(pushProjectID, pushTaskID, stored)
	if !errs.IsConflict(err) {
		t.Fatalf("MergeBranch = %v, want an errs.Conflict naming the branch that is gone", err)
	}
	if !strings.Contains(errs.Message(err), stored.Branch) {
		t.Errorf("the answer does not name the branch it could not read: %q", errs.Message(err))
	}
	if remoteHead(t, f.origin, stored.Branch) != "" {
		t.Error("a name that is not a commit was published")
	}
}

// TestPushBranchFailsWhenTheTaskHasNoBranch: publishing was asked for, and a task that never got a branch
// has nothing to publish under any name.
func TestPushBranchFailsWhenTheTaskHasNoBranch(t *testing.T) {
	f := setupPush(t)
	stored := f.task
	stored.Branch = ""

	err := f.te.MergeBranch(pushProjectID, pushTaskID, stored)
	if !errs.IsConflict(err) {
		t.Fatalf("MergeBranch = %v, want an errs.Conflict", err)
	}
	if remoteHead(t, f.origin, pushBranch) != "" {
		t.Error("a task with no branch published one of its own")
	}
}

// TestPushBranchReportsARefusedRepository: the publish lane reads the task's branch by the same reading the
// merge lane does, so a git that refused the project's folder is a fault the person sees, never a branch that
// went missing.
func TestPushBranchReportsARefusedRepository(t *testing.T) {
	f := setupPush(t)
	// git's own hook for pretending a directory belongs to someone else.
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")

	err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task)
	if !errs.IsOperation(err) {
		t.Fatalf("MergeBranch = %v, want an errs.Operation: no push ran, so the task must not read as published", err)
	}
	if msg := errs.Message(err); !strings.Contains(msg, pushBranch) {
		t.Errorf("the answer %q does not name the branch whose reading git refused", msg)
	}
}
