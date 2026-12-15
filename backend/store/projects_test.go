package store

import (
	"testing"
	"time"

	"mike/backend/types"
)

func TestCreateAndGetProject(t *testing.T) {
	s := testStore(t)
	createdAt := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	proj := newProject("proj-1", "My Project", "/tmp/repo")
	proj.CreatedAt = createdAt
	proj.UpdatedAt = createdAt
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	got, err := s.GetProject("proj-1")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if got.ID != "proj-1" || got.Name != "My Project" || got.Path != "/tmp/repo" {
		t.Fatalf("unexpected project: %+v", got)
	}
	// The instants are the row's order in ListProjects, so they travel as text and come back as instants.
	if !got.CreatedAt.Equal(createdAt) || !got.UpdatedAt.Equal(createdAt) {
		t.Fatalf("timestamps read back (%v, %v), want both %v", got.CreatedAt, got.UpdatedAt, createdAt)
	}
}

func TestListProjects(t *testing.T) {
	s := testStore(t)
	// The projects are created in non-alphabetical order
	for _, name := range []string{"Charlie", "Alpha", "Bravo"} {
		proj := newProject(name, name, "/tmp/"+name)
		if err := s.CreateProject(proj); err != nil {
			t.Fatalf("create project: %v", err)
		}
	}

	projects, err := s.ListProjects()
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if len(projects) != 3 {
		t.Fatalf("expected 3 projects, got %d", len(projects))
	}
	names := []string{projects[0].Name, projects[1].Name, projects[2].Name}
	expected := []string{"Charlie", "Alpha", "Bravo"}
	if names[0] != expected[0] || names[1] != expected[1] || names[2] != expected[2] {
		t.Fatalf("unexpected order: %v", names)
	}
}

func TestUpdateProject(t *testing.T) {
	s := testStore(t)
	proj := newProject("proj-1", "Old Name", "/tmp/repo")
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	updated, err := s.UpdateProject("proj-1", "New Name")
	if err != nil {
		t.Fatalf("update project: %v", err)
	}
	if updated.Name != "New Name" {
		t.Fatalf("unexpected name: %s", updated.Name)
	}
}

// The board's badges come from one grouped read: counts per project and per column, with Done left out
// because a card that reached Done is no one's badge.
func TestGetAllProjectCounts(t *testing.T) {
	s := testStore(t)
	for _, id := range []string{"proj-1", "proj-2"} {
		if err := s.CreateProject(newProject(id, id, "/tmp/"+id)); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}

	seed := []struct {
		id, project string
		status      types.Status
	}{
		{"b1", "proj-1", types.StatusBacklog},
		{"b2", "proj-1", types.StatusBacklog},
		{"ip1", "proj-1", types.StatusInProgress},
		{"r1", "proj-1", types.StatusReview},
		{"d1", "proj-1", types.StatusDone},
		{"t2", "proj-2", types.StatusInProgress},
	}
	for _, task := range seed {
		tk := newTask(task.id, task.project)
		tk.Status = task.status
		if err := s.CreateTask(tk); err != nil {
			t.Fatalf("create %s: %v", task.id, err)
		}
	}

	counts := s.GetAllProjectCounts()
	for _, want := range []struct {
		project string
		c       types.ProjectCounts
	}{
		{"proj-1", types.ProjectCounts{Backlog: 2, InProgress: 1, Review: 1}},
		{"proj-2", types.ProjectCounts{InProgress: 1}},
	} {
		c, ok := counts[want.project]
		if !ok {
			t.Fatalf("no counts for %s: %v", want.project, counts)
		}
		if c != want.c {
			t.Errorf("%s counts = %+v, want %+v (Done is never counted)", want.project, c, want.c)
		}
	}
}

func TestProjectUniquePath(t *testing.T) {
	s := testStore(t)
	proj1 := newProject("proj-1", "test", "/tmp/same-path")
	if err := s.CreateProject(proj1); err != nil {
		t.Fatalf("create project 1: %v", err)
	}

	proj2 := newProject("proj-2", "test2", "/tmp/same-path")
	err := s.CreateProject(proj2)
	if err == nil {
		t.Fatal("expected error for duplicate project path")
	}
}

// checkProjectReads holds both reads of one row to the same reading: GetProject for the settings dialog,
// ListProjects for the sidebar, which builds its own rows from the same column list.
func checkProjectReads(t *testing.T, s *Store, id string, want func(*testing.T, *types.Project)) {
	t.Helper()
	got, err := s.GetProject(id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	want(t, got)

	listed, err := s.ListProjects()
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	var row *types.Project
	for i := range listed {
		if listed[i].ID == id {
			row = &listed[i]
		}
	}
	if row == nil {
		t.Fatalf("%s is not in ListProjects", id)
	}
	want(t, row)
}

func wantText(t *testing.T, column, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %q, want %q", column, got, want)
	}
}
