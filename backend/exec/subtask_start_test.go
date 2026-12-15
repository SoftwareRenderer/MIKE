package exec

import (
	"slices"
	"testing"

	"mike/backend/types"
)

// TestAutoStartNextSibling_ParentInBacklog starts no sibling while the parent sits in backlog. Only the
// first subtask runs; siblings stay idle in In Progress until a person moves the parent to In Progress.
func TestAutoStartNextSibling_ParentInBacklog(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	parentID := "parent-sibling-test"
	parent := &types.Task{
		ID:              parentID,
		ProjectID:       projectID,
		Title:           "Parent Task",
		Prompt:          "Parent prompt",
		Status:          types.StatusBacklog,
		CurrentThreadID: "thread-parent",
		LlamaServerURL:  "http://localhost:8080",
		ModelName:       "test-model",
	}
	te.store.CreateTask(parent)

	// moveAllDescendantsToInProgress moves both subtasks to In Progress.
	subtask1ID := "subtask1-sibling"
	subtask2ID := "subtask2-sibling"
	for i, id := range []string{subtask1ID, subtask2ID} {
		subtask := &types.Task{
			ID:              id,
			ProjectID:       projectID,
			Title:           "Subtask " + id,
			Prompt:          "Subtask prompt",
			Status:          types.StatusInProgress,
			ExecutionState:  types.ExecStateIdle,
			ParentTaskID:    parentID,
			CurrentThreadID: "thread-subtask-" + string(rune('1'+i)),
			LlamaServerURL:  "http://localhost:8080",
			ModelName:       "test-model",
		}
		te.store.CreateTask(subtask)
	}

	// Preparing the subtask creates the parent's branch; the parent stays in backlog.
	setup, err := te.prepareTaskExecution(projectID, subtask1ID, "", "", true)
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
	if parentFromDB.Status != types.StatusBacklog {
		t.Errorf("parent should stay in backlog, got status %q", parentFromDB.Status)
	}
	if parentFromDB.Branch == "" {
		t.Fatal("parent should have a branch")
	}

	subtask1, _ := te.store.GetTaskByID(subtask1ID)
	subtask1.Status = types.StatusReview
	subtask1.ExecutionState = types.ExecStateIdle
	te.store.UpdateTask(subtask1)

	setup.cancel()
	te.StopTask(subtask1ID)

	// AutoStartNextSibling starts no sibling while the parent sits in backlog.
	err = te.AutoStartNextSibling(projectID, subtask1ID, parentID)
	if err != nil {
		t.Fatalf("AutoStartNextSibling failed: %v", err)
	}

	te.taskMu.Lock()
	_, exists2 := te.tasks[subtask2ID]
	te.taskMu.Unlock()
	if exists2 {
		t.Error("subtask2 should NOT be registered in executor task map when parent is in backlog")
	}

	subtask2, _ := te.store.GetTaskByID(subtask2ID)
	if subtask2.ExecutionState == types.ExecStateRunning {
		t.Error("subtask2 should NOT be running — sibling should not auto-start when parent is in backlog")
	}
	if subtask2.Status != types.StatusInProgress {
		t.Errorf("subtask2 should stay in in_progress, got status %q", subtask2.Status)
	}
	if subtask2.ExecutionState != types.ExecStateIdle {
		t.Errorf("subtask2 should be idle, got execution_state %q", subtask2.ExecutionState)
	}

	parentFromDB, _ = te.store.GetTaskByID(parentID)
	if parentFromDB.Status != types.StatusBacklog {
		t.Errorf("parent should still be in backlog, got %q", parentFromDB.Status)
	}
}

// TestStartTaskUserInitiatedNotAutostarted leaves the Autostarted flag false for a start a person began,
// overwriting a stored true.
func TestStartTaskUserInitiatedNotAutostarted(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	taskID := "user-start-task"
	task := &types.Task{
		ID:              taskID,
		ProjectID:       projectID,
		Title:           "User Started Task",
		Prompt:          "Task prompt",
		Status:          types.StatusInProgress,
		ExecutionState:  types.ExecStateIdle,
		CurrentThreadID: "thread-user-start",
		LlamaServerURL:  "http://localhost:8080",
		ModelName:       "test-model",
		// A stored true must be overwritten to false.
		Autostarted: true,
	}
	if err := te.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	if err := te.StartTask(projectID, taskID, false); err != nil {
		t.Fatalf("StartTask failed: %v", err)
	}
	defer te.StopTask(taskID)

	got, err := te.store.GetTaskByID(taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Autostarted {
		t.Errorf("user-initiated StartTask should leave Autostarted=false")
	}
}

// TestStartSubtask_InheritsModelConfig gives a subtask with no LLM config the parent's config, so a
// subtask that plan-mode decomposition created can start with no model settings of its own.
func TestStartSubtask_InheritsModelConfig(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	parentID := "parent-model-inherit"
	parent := &types.Task{
		ID:              parentID,
		ProjectID:       projectID,
		Title:           "Parent Task",
		Prompt:          "Parent prompt",
		Status:          types.StatusInProgress,
		ExecutionState:  types.ExecStateIdle,
		CurrentThreadID: "thread-parent",
		LlamaServerURL:  "http://localhost:8080",
		ModelName:       "test-model",
	}
	te.store.CreateTask(parent)

	// The subtask carries no model config, as a plan-mode created subtask does.
	subtaskID := "subtask-no-model"
	subtask := &types.Task{
		ID:              subtaskID,
		ProjectID:       projectID,
		Title:           "Subtask No Model",
		Prompt:          "Subtask prompt",
		Status:          types.StatusInProgress,
		ExecutionState:  types.ExecStateIdle,
		ParentTaskID:    parentID,
		CurrentThreadID: "thread-subtask",
		// LlamaServerURL and ModelName are intentionally empty
	}
	te.store.CreateTask(subtask)

	subtaskFromDB, _ := te.store.GetTaskByID(subtaskID)
	if subtaskFromDB.LlamaServerURL != "" {
		t.Fatalf("subtask should have no LlamaServerURL initially, got %q", subtaskFromDB.LlamaServerURL)
	}
	if subtaskFromDB.ModelName != "" {
		t.Fatalf("subtask should have no ModelName initially, got %q", subtaskFromDB.ModelName)
	}

	// StartSubtask takes the model config from the parent.
	err := te.StartSubtask(projectID, subtaskID, false)
	if err != nil {
		t.Fatalf("StartSubtask failed: %v", err)
	}

	subtaskFromDB, _ = te.store.GetTaskByID(subtaskID)
	if subtaskFromDB.LlamaServerURL != "http://localhost:8080" {
		t.Errorf("subtask should inherit LlamaServerURL from parent, got %q", subtaskFromDB.LlamaServerURL)
	}
	if subtaskFromDB.ModelName != "test-model" {
		t.Errorf("subtask should inherit ModelName from parent, got %q", subtaskFromDB.ModelName)
	}

	te.taskMu.Lock()
	_, exists := te.tasks[subtaskID]
	te.taskMu.Unlock()
	if !exists {
		t.Error("subtask should be registered in executor task map")
	}

	te.StopTask(subtaskID)
}

// TestAutoStartNextSibling_AllDoneParentStaysInBacklog leaves the parent in backlog when every subtask is
// done: only a person starts it or moves it.
func TestAutoStartNextSibling_AllDoneParentStaysInBacklog(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	parentID := "parent-stay-backlog"
	parent := &types.Task{
		ID:              parentID,
		ProjectID:       projectID,
		Title:           "Parent Task",
		Prompt:          "Parent prompt",
		Status:          types.StatusBacklog,
		CurrentThreadID: "thread-parent",
		LlamaServerURL:  "http://localhost:8080",
		ModelName:       "test-model",
	}
	te.store.CreateTask(parent)

	subtaskID := "subtask-last-one"
	subtask := &types.Task{
		ID:              subtaskID,
		ProjectID:       projectID,
		Title:           "Last Subtask",
		Prompt:          "Subtask prompt",
		Status:          types.StatusInProgress,
		ExecutionState:  types.ExecStateIdle,
		ParentTaskID:    parentID,
		CurrentThreadID: "thread-subtask",
		LlamaServerURL:  "http://localhost:8080",
		ModelName:       "test-model",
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

	subtask, _ = te.store.GetTaskByID(subtaskID)
	subtask.Status = types.StatusDone
	subtask.ExecutionState = types.ExecStateCompleted
	te.store.UpdateTask(subtask)

	setup.cancel()
	te.StopTask(subtaskID)

	err = te.AutoStartNextSibling(projectID, subtaskID, parentID)
	if err != nil {
		t.Fatalf("AutoStartNextSibling failed: %v", err)
	}

	parentFromDB, _ := te.store.GetTaskByID(parentID)
	if parentFromDB.Status != types.StatusBacklog {
		t.Errorf("parent should stay in backlog after all children done, got status %q", parentFromDB.Status)
	}
	if parentFromDB.ExecutionState == types.ExecStateRunning {
		t.Error("parent should NOT be running — it was auto-started when it should stay in backlog")
	}
}

func containsTaskID(tasks []types.Task, id string) bool {
	return slices.ContainsFunc(tasks, func(task types.Task) bool { return task.ID == id })
}

// TestFindDeepestStartableSubtasks_DeepestFirst returns only the startable subtasks at the deepest level: a
// shallower startable sibling waits while a deeper branch still has pending work, and becomes a candidate
// once its subtree is done.
func TestFindDeepestStartableSubtasks_DeepestFirst(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	c1ID, c2ID, g1ID, g2ID := "c1-depth", "c2-depth", "g1-depth", "g2-depth"
	tasks := []*types.Task{
		{ID: c1ID, ProjectID: projectID, Title: "C1", Prompt: "c1", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle},
		{ID: c2ID, ProjectID: projectID, Title: "C2", Prompt: "c2", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle},
		{ID: g1ID, ProjectID: projectID, Title: "G1", Prompt: "g1", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: c1ID},
		{ID: g2ID, ProjectID: projectID, Title: "G2", Prompt: "g2", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: c1ID},
	}
	for _, tk := range tasks {
		if err := te.store.CreateTask(tk); err != nil {
			t.Fatal(err)
		}
	}
	c1, _ := te.store.GetTaskByID(c1ID)
	c2, _ := te.store.GetTaskByID(c2ID)

	// Deepest startable subtasks: G1 and G2 (C2, a shallower startable leaf,
	// waits for C1's subtree).
	deepest := te.FindDeepestStartableSubtasks([]types.Task{*c1, *c2})
	if len(deepest) != 2 || !containsTaskID(deepest, g1ID) || !containsTaskID(deepest, g2ID) {
		t.Fatalf("deepest = %v, want [g1 g2]", idsOf(deepest))
	}
	if containsTaskID(deepest, c2ID) {
		t.Errorf("c2 should not be a candidate while g1/g2 are pending")
	}

	// Once C1's children are done, C1 itself becomes startable at its level.
	for _, id := range []string{g1ID, g2ID} {
		tk, _ := te.store.GetTaskByID(id)
		tk.Status = types.StatusDone
		tk.ExecutionState = types.ExecStateCompleted
		te.store.UpdateTask(tk)
	}
	c1, _ = te.store.GetTaskByID(c1ID)
	c2, _ = te.store.GetTaskByID(c2ID)
	deepest = te.FindDeepestStartableSubtasks([]types.Task{*c1, *c2})
	if len(deepest) != 2 || !containsTaskID(deepest, c1ID) || !containsTaskID(deepest, c2ID) {
		t.Fatalf("deepest = %v, want [c1 c2]", idsOf(deepest))
	}
}

// TestFindDeepestStartableSubtasks_SkipsReviewBlocked treats a task with a child in Review as not
// startable — it waits for the child to reach Done — and finds its other pending children instead.
func TestFindDeepestStartableSubtasks_SkipsReviewBlocked(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	c1ID, r1ID, r2ID := "c1-review", "r1-review", "r2-review"
	tasks := []*types.Task{
		{ID: c1ID, ProjectID: projectID, Title: "C1", Prompt: "c1", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle},
		{ID: r1ID, ProjectID: projectID, Title: "R1", Prompt: "r1", Status: types.StatusReview, ExecutionState: types.ExecStateIdle, ParentTaskID: c1ID},
	}
	for _, tk := range tasks {
		if err := te.store.CreateTask(tk); err != nil {
			t.Fatal(err)
		}
	}
	c1, _ := te.store.GetTaskByID(c1ID)

	// C1 has a child in review — neither C1 nor R1 is startable.
	deepest := te.FindDeepestStartableSubtasks([]types.Task{*c1})
	if len(deepest) != 0 {
		t.Fatalf("deepest = %v, want none (C1 blocked on review child)", idsOf(deepest))
	}

	// A second child in a startable state is found.
	if err := te.store.CreateTask(&types.Task{ID: r2ID, ProjectID: projectID, Title: "R2", Prompt: "r2", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: c1ID}); err != nil {
		t.Fatal(err)
	}
	c1, _ = te.store.GetTaskByID(c1ID)
	deepest = te.FindDeepestStartableSubtasks([]types.Task{*c1})
	if len(deepest) != 1 || !containsTaskID(deepest, r2ID) {
		t.Fatalf("deepest = %v, want [r2]", idsOf(deepest))
	}
}

// TestFindStartableSubtasks_AllDepths checks that every ready task is a candidate at whatever depth
// its branch is ready at, so a ready leaf does not wait on a deeper branch. No task is returned
// together with one of its own descendants.
func TestFindStartableSubtasks_AllDepths(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	aID, bID, cID, g1ID, g2ID := "fa-a", "fa-b", "fa-c", "fa-g1", "fa-g2"
	revID, revChildID := "fa-review", "fa-review-child"
	tasks := []*types.Task{
		{ID: aID, Title: "A", Prompt: "a", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ProjectID: projectID},
		{ID: bID, Title: "B", Prompt: "b", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ProjectID: projectID},
		{ID: cID, Title: "C", Prompt: "c", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ProjectID: projectID},
		{ID: g1ID, Title: "G1", Prompt: "g1", Status: types.StatusBacklog, ProjectID: projectID, ParentTaskID: cID},
		{ID: g2ID, Title: "G2", Prompt: "g2", Status: types.StatusBacklog, ProjectID: projectID, ParentTaskID: cID},
		{ID: revID, Title: "Review", Prompt: "r", Status: types.StatusReview, ExecutionState: types.ExecStateIdle, ProjectID: projectID},
		{ID: revChildID, Title: "ReviewChild", Prompt: "rc", Status: types.StatusBacklog, ProjectID: projectID, ParentTaskID: revID},
	}
	for _, tk := range tasks {
		if err := te.store.CreateTask(tk); err != nil {
			t.Fatal(err)
		}
	}

	var roots []types.Task
	for _, id := range []string{aID, bID, cID, revID} {
		tk, err := te.store.GetTaskByID(id)
		if err != nil {
			t.Fatal(err)
		}
		roots = append(roots, *tk)
	}

	candidates := te.FindStartableSubtasks(roots)
	got := map[string]bool{}
	for _, c := range candidates {
		got[c.ID] = true
	}
	for _, want := range []string{aID, bID, g1ID, g2ID} {
		if !got[want] {
			t.Errorf("%s missing from candidates %v", want, idsOf(candidates))
		}
	}
	for _, unwanted := range []string{cID, revID, revChildID} {
		if got[unwanted] {
			t.Errorf("%s must not be a candidate, got %v", unwanted, idsOf(candidates))
		}
	}
}

// TestAutoStartNextSibling_ParallelStartsEachBranch checks that with the setting on, one finish
// releases every ready branch: the ready leaf and the ready task inside the sibling that is waiting
// on children. That waiting sibling itself stays unstarted.
func TestAutoStartNextSibling_ParallelStartsEachBranch(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	if err := te.store.SetConfigValue("run_siblings_parallel", "true"); err != nil {
		t.Fatal(err)
	}

	fixture := newParallelChainFixture(t, te, projectID)

	if err := te.AutoStartNextSibling(projectID, fixture.finishedID, fixture.parentID); err != nil {
		t.Fatalf("AutoStartNextSibling failed: %v", err)
	}

	for _, id := range []string{fixture.leafID, fixture.deepID} {
		tk, err := te.store.GetTaskByID(id)
		if err != nil {
			t.Fatal(err)
		}
		if !tk.Autostarted {
			t.Errorf("%s should have started autostarted: state=%q", id, tk.ExecutionState)
		}
	}
	waiter, _ := te.store.GetTaskByID(fixture.waitID)
	if waiter.Autostarted || te.hasLiveExecutor(fixture.waitID) {
		t.Errorf("%s must stay unstarted while its own child is unfinished", fixture.waitID)
	}
}

// TestAutoStartNextSibling_SequentialStartsOneBranch is the same tree with the setting off: one
// branch starts and the ready leaf keeps waiting for the next finish.
func TestAutoStartNextSibling_SequentialStartsOneBranch(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	fixture := newParallelChainFixture(t, te, projectID)

	if err := te.AutoStartNextSibling(projectID, fixture.finishedID, fixture.parentID); err != nil {
		t.Fatalf("AutoStartNextSibling failed: %v", err)
	}

	leaf, _ := te.store.GetTaskByID(fixture.leafID)
	if leaf.Autostarted || te.hasLiveExecutor(fixture.leafID) {
		t.Errorf("%s must not start in sequential mode", fixture.leafID)
	}
	deep, _ := te.store.GetTaskByID(fixture.deepID)
	if !deep.Autostarted {
		t.Errorf("%s should have started (deepest ready task): state=%q", fixture.deepID, deep.ExecutionState)
	}
}

// TestAutoStartNextSibling_NeverRestartsALiveExecutor: a task that already has an executor — running,
// or blocked waiting for a provider slot — keeps it. Starting it again would cancel it, replace its
// executor and drop its place in that provider's queue, and only the replacement would be reachable by
// StopTask. The guard skips that candidate, not the whole list.
func TestAutoStartNextSibling_NeverRestartsALiveExecutor(t *testing.T) {
	t.Parallel()

	t.Run("a descendant queued for a slot keeps its place", func(t *testing.T) {
		te, _, projectID := setupExecutorWithGitForSubtask(t)
		if err := te.store.SetConfigValue("run_siblings_parallel", "true"); err != nil {
			t.Fatal(err)
		}
		fixture := newParallelChainFixture(t, te, projectID)
		defer queueSubtaskForSlot(t, te, projectID, fixture.deepID)()

		before := liveExecutor(te, fixture.deepID)
		if before == nil {
			t.Fatal("expected a live executor for the queued task")
		}

		if err := te.AutoStartNextSibling(projectID, fixture.finishedID, fixture.parentID); err != nil {
			t.Fatalf("AutoStartNextSibling failed: %v", err)
		}

		if liveExecutor(te, fixture.deepID) != before {
			t.Errorf("queued task %s had its executor replaced", fixture.deepID)
		}
		reloaded, _ := te.store.GetTaskByID(fixture.deepID)
		if reloaded.Autostarted {
			t.Errorf("queued task %s was started again", fixture.deepID)
		}
		leaf, _ := te.store.GetTaskByID(fixture.leafID)
		if !leaf.Autostarted {
			t.Errorf("%s should still start alongside the skipped candidate", fixture.leafID)
		}
	})

	t.Run("a sibling already started is left alone", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)

		parentID := "psl-parent"
		// Parent in_progress, no LLM configured (so a hypothetical restart would
		// fall back to the first sibling without any network call).
		parent := &types.Task{ID: parentID, ProjectID: projectID, Title: "P", Prompt: "p", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle}
		te.store.CreateTask(parent)

		a := &types.Task{ID: "psl-a", ProjectID: projectID, Title: "A", Prompt: "a", Status: types.StatusReview, ExecutionState: types.ExecStateIdle, ParentTaskID: parentID}
		b := &types.Task{ID: "psl-b", ProjectID: projectID, Title: "B", Prompt: "b", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: parentID}
		c := &types.Task{ID: "psl-c", ProjectID: projectID, Title: "C", Prompt: "c", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: parentID}
		te.store.CreateTask(a)
		te.store.CreateTask(b)
		te.store.CreateTask(c)

		// B and C are already queued: each holds a live executor.
		te.taskMu.Lock()
		te.tasks[b.ID] = &executionState{}
		te.tasks[c.ID] = &executionState{}
		te.taskMu.Unlock()

		// A finished task continues the chain, and B and C are not restarted.
		if err := te.AutoStartNextSibling(projectID, a.ID, parentID); err != nil {
			t.Fatalf("AutoStartNextSibling: %v", err)
		}

		for _, id := range []string{b.ID, c.ID} {
			db, _ := te.store.GetTaskByID(id)
			if db.ExecutionState != types.ExecStateIdle {
				t.Fatalf("sibling %s was restarted (exec state %q); expected it to stay idle", id, db.ExecutionState)
			}
		}
	})
}

// threeLeafParent makes an in_progress parent with three backlog leaf subtasks. The parent has no LLM
// config, so a sequential tie-break falls back instead of calling out.
func threeLeafParent(t *testing.T, te *TaskExecutor, projectID, parentID string) *types.Task {
	t.Helper()
	parent := &types.Task{ID: parentID, ProjectID: projectID, Title: "Parent", Prompt: "parent prompt", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle}
	if err := te.store.CreateTask(parent); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{parentID + "-a", parentID + "-b", parentID + "-c"} {
		if err := te.store.CreateTask(&types.Task{ID: id, ProjectID: projectID, Title: "sub", Prompt: "sub prompt", Status: types.StatusBacklog, ParentTaskID: parent.ID, LlamaServerURL: "http://localhost:8080", ModelName: "test-model"}); err != nil {
			t.Fatal(err)
		}
	}
	return parent
}

// TestSubtasksToStart is the scheduling decision under one parent: with "run subtasks in parallel" every
// ready branch begins at once — a ready leaf alongside the ready task that waits inside a sibling — and
// without it a single branch, the deepest, begins. A task with an unfinished child of its own is never
// one of the picks.
func TestSubtasksToStart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		parallel bool
		deepOf   string // give this leaf a pending child of its own
		want     []string
		dontWant []string
	}{
		{
			name: "sequential starts one branch",
			want: nil,
		},
		{
			name:     "parallel starts every ready branch",
			parallel: true,
			want:     []string{"st-parent-a", "st-parent-b", "st-parent-c"},
		},
		{
			name:     "parallel at mixed depth leaves the waiting parent out",
			parallel: true,
			deepOf:   "st-parent-c",
			want:     []string{"st-parent-a", "st-parent-b", "st-parent-c-deep"},
			dontWant: []string{"st-parent-c"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			te, _, projectID := setupExecutorWithGitForSubtask(t)
			if tc.parallel {
				if err := te.store.SetConfigValue("run_siblings_parallel", "true"); err != nil {
					t.Fatal(err)
				}
			}
			parent := threeLeafParent(t, te, projectID, "st-parent")
			if tc.deepOf != "" {
				if err := te.store.CreateTask(&types.Task{
					ID: tc.deepOf + "-deep", ProjectID: projectID, Title: "deep", Prompt: "deep prompt",
					Status: types.StatusBacklog, ParentTaskID: tc.deepOf,
				}); err != nil {
					t.Fatal(err)
				}
			}
			children, err := te.store.GetChildren(parent.ID)
			if err != nil {
				t.Fatal(err)
			}

			ids := te.subtasksToStart(parent, children)
			if tc.want == nil {
				if len(ids) != 1 {
					t.Fatalf("sequential mode picked %d branches (%v), want 1", len(ids), ids)
				}
				return
			}
			if len(ids) != len(tc.want) {
				t.Fatalf("picked %v, want %v", ids, tc.want)
			}
			for _, id := range tc.want {
				if !slices.Contains(ids, id) {
					t.Errorf("%s should start, picked %v", id, ids)
				}
			}
			for _, id := range tc.dontWant {
				if slices.Contains(ids, id) {
					t.Errorf("%s must not start while its own child is unfinished, picked %v", id, ids)
				}
			}
		})
	}
}

// TestStartReadySubtasks_StartsReadyBranchesAndLeavesQueuedAlone: StartReadySubtasks is what a
// start route calls. Every ready branch starts, and the one already queued for a slot does not.
func TestStartReadySubtasks_StartsReadyBranchesAndLeavesQueuedAlone(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)
	if err := te.store.SetConfigValue("run_siblings_parallel", "true"); err != nil {
		t.Fatal(err)
	}
	parent := threeLeafParent(t, te, projectID, "srs-parent")
	queuedID := parent.ID + "-a"
	defer queueSubtaskForSlot(t, te, projectID, queuedID)()
	t.Cleanup(func() {
		for _, id := range []string{parent.ID + "-b", parent.ID + "-c", parent.ID} {
			_ = te.StopTask(id)
		}
	})

	started, firstErr := te.StartReadySubtasks(projectID, parent.ID)
	if firstErr != nil {
		t.Fatalf("StartReadySubtasks failed: %v", firstErr)
	}
	got := map[string]bool{}
	for _, id := range started {
		got[id] = true
	}
	for _, want := range []string{parent.ID + "-b", parent.ID + "-c"} {
		if !got[want] {
			t.Errorf("%s should have started, got %v", want, started)
		}
	}
	if got[queuedID] {
		t.Errorf("queued subtask %s was started a second time", queuedID)
	}
	reloaded, _ := te.store.GetTaskByID(queuedID)
	if reloaded.Autostarted {
		t.Errorf("queued subtask %s was started again", queuedID)
	}
}

// queueSubtaskForSlot leaves a task as one waiting for a provider slot: a live executor, and the
// in_progress+idle row acquireTaskSlot writes while it waits. The returned function cancels it.
func queueSubtaskForSlot(t *testing.T, te *TaskExecutor, projectID, taskID string) func() {
	t.Helper()
	setup, err := te.prepareTaskExecution(projectID, taskID, "", "", true)
	if err != nil {
		t.Fatalf("prepareTaskExecution failed: %v", err)
	}
	row, err := te.store.GetTaskByID(taskID)
	if err != nil {
		t.Fatal(err)
	}
	row.Status = types.StatusInProgress
	row.ExecutionState = types.ExecStateIdle
	if err := te.store.UpdateTask(row); err != nil {
		t.Fatal(err)
	}
	return setup.cancel
}

// TestAllChildrenDone covers the readiness predicate: no children, all done,
// one in review, one in backlog.
func TestAllChildrenDone(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	parentID := "parent-child-done"
	if err := te.store.CreateTask(&types.Task{ID: parentID, ProjectID: projectID, Title: "P", Prompt: "p", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle}); err != nil {
		t.Fatal(err)
	}

	// No children — vacuously done.
	if ok, err := te.AllChildrenDone(parentID); err != nil || !ok {
		t.Fatalf("no children: ok=%v err=%v, want true", ok, err)
	}

	children := []*types.Task{
		{ID: "cd-1", ProjectID: projectID, Title: "A", Prompt: "a", Status: types.StatusDone, ExecutionState: types.ExecStateCompleted, ParentTaskID: parentID},
		{ID: "cd-2", ProjectID: projectID, Title: "B", Prompt: "b", Status: types.StatusDone, ExecutionState: types.ExecStateCompleted, ParentTaskID: parentID},
	}
	for _, tk := range children {
		if err := te.store.CreateTask(tk); err != nil {
			t.Fatal(err)
		}
	}
	if ok, _ := te.AllChildrenDone(parentID); !ok {
		t.Fatal("all children done: ok=false, want true")
	}

	// One child in review — not done.
	tk, _ := te.store.GetTaskByID("cd-2")
	tk.Status = types.StatusReview
	tk.ExecutionState = types.ExecStateIdle
	te.store.UpdateTask(tk)
	if ok, _ := te.AllChildrenDone(parentID); ok {
		t.Fatal("child in review: ok=true, want false")
	}

	// One child in backlog — not done.
	tk.Status = types.StatusBacklog
	te.store.UpdateTask(tk)
	if ok, _ := te.AllChildrenDone(parentID); ok {
		t.Fatal("child in backlog: ok=true, want false")
	}
}

// TestAutoStartNextSibling_ReviewBlocksChainThenUnblocks runs the chain with a review gate (G → P → C1 →
// R1, plus G → C2): R1's review blocks C1 but bubbles up to start C2; R1 → Done unblocks C1; C1 → Done
// starts P; P and C2 done → G starts (the root runs last).
func TestAutoStartNextSibling_ReviewBlocksChainThenUnblocks(t *testing.T) {
	t.Parallel()
	te, _, projectID := setupExecutorWithGitForSubtask(t)

	gID, pID, c1ID, c2ID, r1ID := "g-root", "p-mid", "c1-mid2", "c2-side", "r1-leaf"
	tasks := []*types.Task{
		{ID: gID, ProjectID: projectID, Title: "G", Prompt: "G prompt", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, CurrentThreadID: "thread-g", LlamaServerURL: "http://localhost:8080", ModelName: "test-model"},
		{ID: pID, ProjectID: projectID, Title: "P", Prompt: "P prompt", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: gID, CurrentThreadID: "thread-p", LlamaServerURL: "http://localhost:8080", ModelName: "test-model"},
		{ID: c1ID, ProjectID: projectID, Title: "C1", Prompt: "C1 prompt", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: pID, CurrentThreadID: "thread-c1", LlamaServerURL: "http://localhost:8080", ModelName: "test-model"},
		{ID: c2ID, ProjectID: projectID, Title: "C2", Prompt: "C2 prompt", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: gID, CurrentThreadID: "thread-c2", LlamaServerURL: "http://localhost:8080", ModelName: "test-model"},
		{ID: r1ID, ProjectID: projectID, Title: "R1", Prompt: "R1 prompt", Status: types.StatusInProgress, ExecutionState: types.ExecStateIdle, ParentTaskID: c1ID},
	}
	for _, tk := range tasks {
		if err := te.store.CreateTask(tk); err != nil {
			t.Fatal(err)
		}
	}
	for id, thread := range map[string]string{gID: "thread-g", pID: "thread-p", c1ID: "thread-c1", c2ID: "thread-c2"} {
		seedThread(t, te.store, id, thread, "prompt")
	}

	// R1 finishes without auto-merge → Review (human gate).
	r1, _ := te.store.GetTaskByID(r1ID)
	r1.Status = types.StatusReview
	r1.ExecutionState = types.ExecStateIdle
	te.store.UpdateTask(r1)

	// 1) C1 and P do not start (blocked on R1 in review); G's other branch
	//    (C2) is started via bubble-up.
	if err := te.AutoStartNextSibling(projectID, r1ID, c1ID); err != nil {
		t.Fatalf("AutoStartNextSibling (review) failed: %v", err)
	}
	c1, _ := te.store.GetTaskByID(c1ID)
	if c1.ExecutionState == types.ExecStateRunning {
		t.Fatal("C1 must not start while its child R1 is in review")
	}
	p, _ := te.store.GetTaskByID(pID)
	if p.ExecutionState == types.ExecStateRunning {
		t.Fatal("P must not start while its subtree is blocked on review")
	}
	c2, _ := te.store.GetTaskByID(c2ID)
	if c2.Status != types.StatusReview || c2.ExecutionState != types.ExecStateIdle || !c2.Autostarted {
		t.Fatalf("C2 (G's other branch) should have started via bubble-up: status=%q state=%q autostarted=%v", c2.Status, c2.ExecutionState, c2.Autostarted)
	}

	// 2) R1 moved to Done → C1 starts.
	r1, _ = te.store.GetTaskByID(r1ID)
	r1.Status = types.StatusDone
	r1.ExecutionState = types.ExecStateCompleted
	te.store.UpdateTask(r1)
	if err := te.AutoStartNextSibling(projectID, r1ID, c1ID); err != nil {
		t.Fatalf("AutoStartNextSibling (r1 done) failed: %v", err)
	}
	c1, _ = te.store.GetTaskByID(c1ID)
	if c1.Status != types.StatusReview || c1.ExecutionState != types.ExecStateIdle || !c1.Autostarted {
		t.Fatalf("C1 should start (autostarted) once R1 is done: status=%q state=%q autostarted=%v", c1.Status, c1.ExecutionState, c1.Autostarted)
	}
	p, _ = te.store.GetTaskByID(pID)
	if p.ExecutionState == types.ExecStateRunning {
		t.Fatal("P must not start while C1 is still running")
	}

	// 3) C1 done → P starts.
	c1, _ = te.store.GetTaskByID(c1ID)
	c1.Status = types.StatusDone
	c1.ExecutionState = types.ExecStateCompleted
	te.store.UpdateTask(c1)
	if err := te.AutoStartNextSibling(projectID, c1ID, pID); err != nil {
		t.Fatalf("AutoStartNextSibling (c1 done) failed: %v", err)
	}
	p, _ = te.store.GetTaskByID(pID)
	if p.Status != types.StatusReview || p.ExecutionState != types.ExecStateIdle || !p.Autostarted {
		t.Fatalf("P should start (autostarted) once C1 is done: status=%q state=%q autostarted=%v", p.Status, p.ExecutionState, p.Autostarted)
	}

	// 4) C2 done and P done → G starts (root runs last).
	c2, _ = te.store.GetTaskByID(c2ID)
	c2.Status = types.StatusDone
	c2.ExecutionState = types.ExecStateCompleted
	te.store.UpdateTask(c2)
	p, _ = te.store.GetTaskByID(pID)
	p.Status = types.StatusDone
	p.ExecutionState = types.ExecStateCompleted
	te.store.UpdateTask(p)
	if err := te.AutoStartNextSibling(projectID, pID, gID); err != nil {
		t.Fatalf("AutoStartNextSibling (p done) failed: %v", err)
	}
	g, _ := te.store.GetTaskByID(gID)
	if g.Status != types.StatusReview || g.ExecutionState != types.ExecStateIdle || !g.Autostarted {
		t.Fatalf("G should start (autostarted) once all children are done: status=%q state=%q autostarted=%v", g.Status, g.ExecutionState, g.Autostarted)
	}
}

func idsOf(tasks []types.Task) []string {
	out := make([]string, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, t.ID)
	}
	return out
}
