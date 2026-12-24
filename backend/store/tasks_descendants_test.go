package store

import (
	"fmt"
	"testing"
	"time"
)

// seedTree writes root plus the generations below it, to the given depth. depth 0 is the root. A
// task's CreatedAt rises with its depth, so sibling order (created_at DESC) cannot mask generation order.
func seedTree(t *testing.T, s *Store, projectID string, depth int) map[string]string {
	t.Helper()
	parents := map[string]string{}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var add func(parent string, d int, label string)
	add = func(parent string, d int, label string) {
		id := fmt.Sprintf("%s-%s", label, parent)
		if parent == "" {
			id = label
		}
		task := newTask(id, projectID)
		task.CreatedAt = base.Add(time.Duration(d) * time.Hour)
		task.ParentTaskID = parent
		if err := s.CreateTask(task); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		parents[id] = parent
		if d < depth {
			add(id, d+1, "a")
			add(id, d+1, "b")
		}
	}
	add("", 0, "root")
	return parents
}

func TestGetAllDescendantsReturnsEachRowOnce(t *testing.T) {
	s, err := NewStore(t.TempDir() + "/d.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(newProject("p1", "p1", "/tmp/p1")); err != nil {
		t.Fatal(err)
	}
	parents := seedTree(t, s, "p1", 4) // root + 2 + 4 + 8 + 16 = 30 descendants

	got, err := s.AllDescendants("root")
	if err != nil {
		t.Fatalf("AllDescendants: %v", err)
	}

	seen := map[string]bool{}
	for _, d := range got {
		if seen[d.ID] {
			t.Errorf("row %s appears twice in the subtree", d.ID)
		}
		seen[d.ID] = true
	}

	// Every seeded row except the root is a descendant of the root.
	want := len(parents) - 1
	if len(got) != want {
		t.Errorf("got %d descendants, want %d", len(got), want)
	}
	for _, d := range got {
		if d.ID == "root" {
			t.Errorf("the walked root reported as its own descendant")
		}
		if _, seeded := parents[d.ID]; !seeded {
			t.Errorf("row %s was never seeded", d.ID)
		}
	}
}

// eachDescendant() and branchRows() write a branch leaves-first by reversing this list. That holds
// only while a parent precedes its own descendants.
func TestGetAllDescendantsPutsAParentBeforeItsDescendants(t *testing.T) {
	s, err := NewStore(t.TempDir() + "/o.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(newProject("p1", "p1", "/tmp/p1")); err != nil {
		t.Fatal(err)
	}
	// seedTree's parent map is the authority on who is whose child; an id is not parseable, because a
	// label is joined to a parent id that contains the separator itself.
	parents := seedTree(t, s, "p1", 4)

	got, err := s.AllDescendants("root")
	if err != nil {
		t.Fatal(err)
	}
	pos := map[string]int{}
	for i, d := range got {
		pos[d.ID] = i
	}
	// Reversing a list with this property puts every node after all of its descendants, which is what
	// leaves-first means.
	for child, parent := range parents {
		if parent == "" || parent == "root" {
			continue
		}
		p, ok := pos[parent]
		if !ok {
			t.Fatalf("parent %s of %s is missing from the list", parent, child)
		}
		if p > pos[child] {
			t.Errorf("parent %s (pos %d) came after its child %s (pos %d); reversing the list would write the child first",
				parent, p, child, pos[child])
		}
	}
}

// A task can name a parent in another project, so the walk must follow parent_task_id alone.
func TestGetAllDescendantsFollowsAParentAcrossProjects(t *testing.T) {
	s, err := NewStore(t.TempDir() + "/x.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(newProject("p1", "p1", "/tmp/p1")); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(newProject("p2", "p2", "/tmp/p2")); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(newTask("root", "p1")); err != nil {
		t.Fatal(err)
	}
	child := newTask("elsewhere", "p2") // a p2 row parented to a p1 task
	child.ParentTaskID = "root"
	if err := s.CreateTask(child); err != nil {
		t.Fatal(err)
	}

	got, err := s.AllDescendants("root")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "elsewhere" {
		t.Errorf("a cross-project descendant was missed: %v", got)
	}
}

// Nothing stops parent_task_id from forming a cycle, so the walk must end on its own.
func TestGetAllDescendantsTerminatesOnAParentCycle(t *testing.T) {
	s, err := NewStore(t.TempDir() + "/c.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(newProject("p1", "p1", "/tmp/p1")); err != nil {
		t.Fatal(err)
	}
	a, b := newTask("a", "p1"), newTask("b", "p1")
	if err := s.CreateTask(a); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(b); err != nil {
		t.Fatal(err)
	}
	a.ParentTaskID = "b"
	if err := s.UpdateTask(a); err != nil {
		t.Fatal(err)
	}
	b.ParentTaskID = "a" // a → b → a
	if err := s.UpdateTask(b); err != nil {
		t.Fatal(err)
	}

	got, err := s.AllDescendants("a")
	if err != nil {
		t.Fatalf("a cycle is a data fault, not a failed read: %v", err)
	}
	for _, d := range got {
		if d.ID == "a" {
			t.Errorf("the walked row reported as its own descendant")
		}
	}
	if len(got) > 2 {
		t.Errorf("cycle produced %d rows; each reachable row should appear once, not once per lap", len(got))
	}
}

func TestGetAllDescendantsOfAMissingTaskIsEmpty(t *testing.T) {
	s, err := NewStore(t.TempDir() + "/m.db")
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.AllDescendants("no-such-task")
	if err != nil {
		t.Fatalf("a missing task reads empty, not as an error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("got %d rows for a task no row names", len(got))
	}
}

func TestHasPausedAncestorReportsAnUnreadableBranch(t *testing.T) {
	s := testStore(t)
	seedProject(t, s, "p1")
	child := newTask("child", "p1")
	if err := s.CreateTask(child); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Exec(`DROP TABLE tasks`); err != nil {
		t.Fatalf("inject ancestor read fault: %v", err)
	}
	paused, err := s.HasPausedAncestor("child")
	if err == nil {
		t.Fatal("an unreadable ancestor was treated as an unpaused branch")
	}
	if paused {
		t.Fatal("an unreadable ancestor was reported as paused")
	}
}

func TestHasPausedAncestorRejectsACycle(t *testing.T) {
	s := testStore(t)
	seedProject(t, s, "p1")
	a, b := newTask("a", "p1"), newTask("b", "p1")
	if err := s.CreateTask(a); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(b); err != nil {
		t.Fatal(err)
	}
	a.ParentTaskID = "b"
	if err := s.UpdateTask(a); err != nil {
		t.Fatal(err)
	}
	b.ParentTaskID = "a"
	if err := s.UpdateTask(b); err != nil {
		t.Fatal(err)
	}
	if _, err := s.HasPausedAncestor("a"); err == nil {
		t.Fatal("a parent cycle was treated as an unpaused branch")
	}
}

// HandleClearDone uses this set to skip the subtree walk for a Done task that has no child.
func TestParentTaskIDsNamesOnlyRowsWithAChild(t *testing.T) {
	s, err := NewStore(t.TempDir() + "/pt.db")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(newProject("p1", "p1", "/tmp/p1")); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateProject(newProject("p2", "p2", "/tmp/p2")); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(newTask("root", "p1")); err != nil {
		t.Fatal(err)
	}
	leaf := newTask("leaf", "p1")
	leaf.ParentTaskID = "root"
	if err := s.CreateTask(leaf); err != nil {
		t.Fatal(err)
	}
	elsewhere := newTask("elsewhere", "p2") // a p2 row, child of a p1 row
	elsewhere.ParentTaskID = "root"
	if err := s.CreateTask(elsewhere); err != nil {
		t.Fatal(err)
	}

	got, err := s.ParentTaskIDs()
	if err != nil {
		t.Fatal(err)
	}
	if !got["root"] {
		t.Error("root has two children and is absent from the set")
	}
	if got["leaf"] || got["elsewhere"] {
		t.Error("a row no other row names as its parent is in the set")
	}
	if len(got) != 1 {
		t.Errorf("the set holds %v, want just root", got)
	}
}
