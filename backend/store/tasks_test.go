package store

import (
	"strings"
	"testing"
	"time"

	"mike/backend/types"
)

func TestCreateAndGetTask(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	// The board reads a task by its project and its id; the card URL reads it by id alone, since the
	// alphabet is unique across projects.
	for _, get := range []struct {
		name string
		read func() (*types.Task, error)
	}{
		{"by project and id", func() (*types.Task, error) { return s.GetTask("proj-1", "task-1") }},
		{"by id alone", func() (*types.Task, error) { return s.GetTaskByID("task-1") }},
	} {
		got, err := get.read()
		if err != nil {
			t.Fatalf("%s: %v", get.name, err)
		}
		if got.ID != "task-1" || got.ProjectID != "proj-1" || got.Status != types.StatusBacklog {
			t.Fatalf("%s: unexpected task: %+v", get.name, got)
		}
	}
}

func TestGetTasksByProject(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Created newest-last in the loop; the board query returns newest created first.
	base := time.Now().UTC().Truncate(time.Second)
	for i, id := range []string{"task-1", "task-2", "task-3"} {
		task := newTask(id, "proj-1")
		task.CreatedAt = base.Add(time.Duration(i) * time.Second)
		task.UpdatedAt = task.CreatedAt
		if err := s.CreateTask(task); err != nil {
			t.Fatalf("create task %s: %v", id, err)
		}
	}

	tasks, err := s.GetTasksByProject("proj-1")
	if err != nil {
		t.Fatalf("get tasks: %v", err)
	}
	if len(tasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(tasks))
	}
	// The order is newest created first (rowid DESC keeps equal timestamps stable).
	if tasks[0].ID != "task-3" || tasks[1].ID != "task-2" || tasks[2].ID != "task-1" {
		t.Fatalf("unexpected order: %v, %v, %v", tasks[0].ID, tasks[1].ID, tasks[2].ID)
	}
}

func TestUpdateTask(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	task := newTask("task-1", "proj-1")
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	// Update status; starting a run claims the in-flight state.
	task.Status = types.StatusInProgress
	task.ExecutionState = types.ExecStateRunning
	if err := s.UpdateTaskClaimingExecution(task); err != nil {
		t.Fatalf("update task: %v", err)
	}

	got, err := s.GetTask("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.Status != types.StatusInProgress || got.ExecutionState != types.ExecStateRunning {
		t.Fatalf("unexpected status: %s, %s", got.Status, got.ExecutionState)
	}
}

// The gc sweep asks for every task id there is, because a task it does not know is a worktree whose
// objects it may collect out from under a live run.
func TestGetAllTaskIDs(t *testing.T) {
	s := testStore(t)
	for _, id := range []string{"proj-1", "proj-2"} {
		if err := s.CreateProject(newProject(id, id, "/tmp/"+id)); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	want := []string{"task-1", "task-2", "other-proj-task"}
	for _, id := range want {
		project := "proj-1"
		if id == "other-proj-task" {
			project = "proj-2"
		}
		if err := s.CreateTask(newTask(id, project)); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}

	ids, err := s.GetAllTaskIDs()
	if err != nil {
		t.Fatalf("get all task IDs: %v", err)
	}
	got := map[string]bool{}
	for _, id := range ids {
		if got[id] {
			t.Fatalf("task %s named twice", id)
		}
		got[id] = true
	}
	if len(got) != len(want) {
		t.Fatalf("%d ids (%v), want %d", len(got), ids, len(want))
	}
	for _, id := range want {
		if !got[id] {
			t.Fatalf("%s is missing from %v — a task outside the first project would be gc's to collect", id, ids)
		}
	}
}

func TestTaskBoolFields(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	task := newTask("task-1", "proj-1")
	task.AutoCommit = true

	task.OperatingMode = "plan"
	task.TitleGenerating = true
	task.TitleLLM = true
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	got, err := s.GetTask("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if !got.AutoCommit || !got.IsPlanMode() || !got.TitleGenerating || !got.TitleLLM {
		t.Fatalf("bool fields not preserved: %+v", got)
	}
}

func TestTaskTitleAndMarkAreStoredTogether(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}
	task := newTask("task-1", "proj-1")
	task.Title = "first line of the prompt"
	task.TitleGenerating = true
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	if err := s.SetTaskTitle("proj-1", "task-1", "Fix login flake"); err != nil {
		t.Fatalf("set task title: %v", err)
	}
	marked, err := s.GetTask("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if !marked.TitleLLM || marked.TitleGenerating {
		t.Fatalf("the generated title was stored without its mark: title=%q title_llm=%v title_generating=%v", marked.Title, marked.TitleLLM, marked.TitleGenerating)
	}

	marked.Title = "retyped by a person"
	marked.TitleLLM = false
	if err := s.UpdateTask(marked); err != nil {
		t.Fatalf("update task: %v", err)
	}
	again, err := s.GetTask("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if again.TitleLLM {
		t.Errorf("a person's title kept the model's mark: title=%q title_llm=%v", again.Title, again.TitleLLM)
	}
}

func TestTaskParentTaskID(t *testing.T) {
	s := testStoreWithProject(t, "proj-1")
	parent := newTask("parent-1", "proj-1")
	if err := s.CreateTask(parent); err != nil {
		t.Fatalf("create parent task: %v", err)
	}

	child := newTask("child-1", "proj-1")
	child.ParentTaskID = "parent-1"
	if err := s.CreateTask(child); err != nil {
		t.Fatalf("create child task: %v", err)
	}

	got, err := s.GetTask("proj-1", "child-1")
	if err != nil {
		t.Fatalf("get child task: %v", err)
	}
	if got.ParentTaskID != "parent-1" {
		t.Fatalf("unexpected parent_task_id: %s", got.ParentTaskID)
	}
}

func TestTaskCascadeDelete(t *testing.T) {
	s := testStoreWithTask(t, "proj-1", "task-1")

	msg := newMessage("msg-1", "task-1", "user", "hello")
	if err := s.CreateTaskMessage(msg); err != nil {
		t.Fatalf("create message: %v", err)
	}

	// Delete task — its own row goes, and its messages cascade with it.
	if err := s.DeleteTask("proj-1", "task-1"); err != nil {
		t.Fatalf("delete task: %v", err)
	}
	if _, err := s.GetTask("proj-1", "task-1"); err == nil {
		t.Fatal("the task row is still readable after DeleteTask")
	}

	msgs, err := s.GetTaskMessages("task-1", "")
	if err != nil {
		t.Fatalf("get messages: %v", err)
	}
	if len(msgs) != 0 {
		t.Fatalf("expected 0 messages after cascade delete, got %d", len(msgs))
	}
}

func TestTaskCreatedAtUpdatedAt(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	createdAt := time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC)
	task := newTask("task-1", "proj-1")
	task.CreatedAt = createdAt
	task.UpdatedAt = createdAt
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	got, err := s.GetTask("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if !got.CreatedAt.Equal(createdAt) {
		t.Fatalf("created_at mismatch: %v vs %v", got.CreatedAt, createdAt)
	}

	time.Sleep(10 * time.Millisecond)
	if err := s.UpdateTask(got); err != nil {
		t.Fatalf("update task: %v", err)
	}

	got2, err := s.GetTask("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task after update: %v", err)
	}
	if got2.UpdatedAt.Before(got.UpdatedAt) {
		t.Fatalf("updated_at should have increased")
	}
}

func TestTaskSessionCost(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "test", "/tmp/test")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	task := newTask("task-1", "proj-1")
	task.SessionCost = 0.42
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	got, err := s.GetTask("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if got.SessionCost != 0.42 {
		t.Fatalf("expected session_cost 0.42, got %f", got.SessionCost)
	}

	got.SessionCost = 1.23
	if err := s.UpdateTask(got); err != nil {
		t.Fatalf("update task: %v", err)
	}

	got2, err := s.GetTask("proj-1", "task-1")
	if err != nil {
		t.Fatalf("get task after update: %v", err)
	}
	if got2.SessionCost != 1.23 {
		t.Fatalf("expected session_cost 1.23, got %f", got2.SessionCost)
	}

	task2 := newTask("task-2", "proj-1")
	if err := s.CreateTask(task2); err != nil {
		t.Fatalf("create task2: %v", err)
	}
	got3, err := s.GetTask("proj-1", "task-2")
	if err != nil {
		t.Fatalf("get task2: %v", err)
	}
	if got3.SessionCost != 0 {
		t.Fatalf("expected default session_cost 0, got %f", got3.SessionCost)
	}
}

// --- execution_state ownership guard ---

// newTaskInState creates a task row already sitting in the given execution state.
func newTaskInState(t *testing.T, s *Store, id, projectID string, status types.Status, execState types.ExecutionState) {
	t.Helper()
	task := newTask(id, projectID)
	task.Status = status
	task.ExecutionState = execState
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
}

// TestSetTaskAssignedPortsIsTargeted pins that ports are written while a run is live and
// cleared when it ends, so the write leaves status and execution_state alone.
func TestSetTaskAssignedPortsIsTargeted(t *testing.T) {
	s := testStore(t)
	if err := s.CreateProject(newProject("proj-ports", "ports", "/tmp/ports")); err != nil {
		t.Fatalf("create project: %v", err)
	}

	past := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	task := newTask("task-ports", "proj-ports")
	task.Status = types.StatusInProgress
	task.ExecutionState = types.ExecStateRunning
	task.CreatedAt = past
	task.UpdatedAt = past
	task.MovedAt = past
	if err := s.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	ports := []types.AssignedPort{{HostPort: 32100, ContainerPort: 8080}}
	if err := s.SetTaskAssignedPorts("task-ports", "proj-ports", ports); err != nil {
		t.Fatalf("set ports: %v", err)
	}
	after, err := s.GetTaskByID("task-ports")
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	if len(after.AssignedPorts) != 1 || after.AssignedPorts[0].HostPort != 32100 || after.AssignedPorts[0].ContainerPort != 8080 {
		t.Fatalf("assigned_ports not stored: %+v", after.AssignedPorts)
	}
	if after.ExecutionState != types.ExecStateRunning || after.Status != types.StatusInProgress {
		t.Fatalf("ports write changed run columns: %s/%s", after.Status, after.ExecutionState)
	}
	if !after.MovedAt.Equal(past) {
		t.Fatalf("ports write must not move the card: moved_at %v, want %v", after.MovedAt, past)
	}
	if !after.UpdatedAt.After(past) {
		t.Fatalf("updated_at should advance, got %v", after.UpdatedAt)
	}

	// Clearing stores the same empty encoding UpdateTask writes.
	if err := s.SetTaskAssignedPorts("task-ports", "proj-ports", nil); err != nil {
		t.Fatalf("clear ports: %v", err)
	}
	cleared, err := s.GetTaskByID("task-ports")
	if err != nil {
		t.Fatalf("get task after clear: %v", err)
	}
	if len(cleared.AssignedPorts) != 0 {
		t.Fatalf("ports not cleared: %+v", cleared.AssignedPorts)
	}
	if cleared.ExecutionState != types.ExecStateRunning {
		t.Fatalf("clearing ports changed execution_state: %s", cleared.ExecutionState)
	}

	// Scoped to the owning project.
	if err := s.SetTaskAssignedPorts("task-ports", "other-project", ports); err != nil {
		t.Fatalf("set ports (wrong project): %v", err)
	}
	if after, _ := s.GetTaskByID("task-ports"); len(after.AssignedPorts) != 0 {
		t.Fatalf("wrong-project write must not apply, got %+v", after.AssignedPorts)
	}
}

// TestInFlightStatesSQLIsTheGoSet pins that the pool GetRunningSandboxedTasks hands the supervisor to
// pause is what types.ExecutionState.InFlight says. Both sides are derived here.
func TestInFlightStatesSQLIsTheGoSet(t *testing.T) {
	for _, state := range []types.ExecutionState{
		types.ExecStateIdle, types.ExecStateRunning, types.ExecStatePullingImage,
		types.ExecStatePaused, types.ExecStateCompleted, types.ExecStateFailed,
	} {
		inSQL := strings.Contains(inFlightStates, "'"+string(state)+"'")
		if inSQL != state.InFlight() {
			t.Errorf("%q: inFlightStates says %t, types.ExecutionState.InFlight says %t", state, inSQL, state.InFlight())
		}
	}
}
