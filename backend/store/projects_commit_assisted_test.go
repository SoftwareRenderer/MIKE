package store

import (
	"database/sql"
	"testing"
)

// TestProjectCommitAssistedByDefaultsOff pins that a row which never answered gets no trailer, whether it
// was created without an answer or inserted without the column.
func TestProjectCommitAssistedByDefaultsOff(t *testing.T) {
	s := testStore(t)

	if err := s.CreateProject(newProject("proj-new", "New", "/tmp/new")); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := s.Exec(`INSERT INTO projects (id, name, path, created_at, updated_at) VALUES ('proj-old', 'Old', '/tmp/old', '2024-01-01T00:00:00Z', '2024-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert row without the column: %v", err)
	}

	for _, id := range []string{"proj-new", "proj-old"} {
		got, err := s.Project(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got.AssistedByEnabled() {
			t.Errorf("%s: trailer reads on, want off", id)
		}
	}
}

// TestProjectCommitAssistedByLineRoundTrip: the project's own trailer line survives create, read and list;
// a row that never wrote one reads back blank, which asks for the default; and clearing the line stores
// NULL, the spelling a row written before the column existed already carries.
func TestProjectCommitAssistedByLineRoundTrip(t *testing.T) {
	s := testStore(t)

	p := newProject("proj-line", "Line", "/tmp/line")
	p.CommitAssistedByLine = "Co-authored-by: Jane <jane@example.com>"
	if err := s.CreateProject(p); err != nil {
		t.Fatalf("create project: %v", err)
	}

	got, err := s.Project("proj-line")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	wantText(t, "commit_assisted_by_line", got.CommitAssistedByLine, p.CommitAssistedByLine)

	listed, err := s.ListProjects()
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if len(listed) != 1 || listed[0].CommitAssistedByLine != p.CommitAssistedByLine {
		t.Errorf("ListProjects = %+v, want the stored line back", listed)
	}

	// A row that never wrote a line, and one inserted while the column was still missing, both read as blank.
	if err := s.CreateProject(newProject("proj-untouched", "Untouched", "/tmp/untouched")); err != nil {
		t.Fatalf("create the untouched project: %v", err)
	}
	if _, err := s.Exec(`INSERT INTO projects (id, name, path, created_at, updated_at) VALUES ('proj-old', 'Old', '/tmp/old', '2024-01-01T00:00:00Z', '2024-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("insert row without the column: %v", err)
	}
	for _, id := range []string{"proj-untouched", "proj-old"} {
		row, err := s.Project(id)
		if err != nil {
			t.Fatalf("get %s: %v", id, err)
		}
		wantText(t, id+" commit_assisted_by_line", row.CommitAssistedByLine, "")
	}

	if err := s.UpdateProjectCommitAssistedByLine("proj-line", "Assisted-by: MyTool:v2"); err != nil {
		t.Fatalf("set the line: %v", err)
	}
	if got, err = s.Project("proj-line"); err != nil {
		t.Fatalf("get project: %v", err)
	}
	wantText(t, "commit_assisted_by_line", got.CommitAssistedByLine, "Assisted-by: MyTool:v2")

	if err := s.UpdateProjectCommitAssistedByLine("proj-line", ""); err != nil {
		t.Fatalf("clear the line: %v", err)
	}
	if got, err = s.Project("proj-line"); err != nil {
		t.Fatalf("get project: %v", err)
	}
	wantText(t, "commit_assisted_by_line", got.CommitAssistedByLine, "")
	var stored *string
	if err := s.QueryRow(`SELECT commit_assisted_by_line FROM projects WHERE id = 'proj-line'`, func(row *sql.Row) error {
		return row.Scan(&stored)
	}); err != nil {
		t.Fatalf("read the column: %v", err)
	}
	if stored != nil {
		t.Errorf("clearing the line stored %q, want NULL", *stored)
	}
}

// TestUpdateProjectCommitAssistedBy pins that an explicit "off" is stored as an answer, not collapsed
// into the default.
func TestUpdateProjectCommitAssistedBy(t *testing.T) {
	s := testStore(t)
	off := false
	proj := newProject("proj-1", "One", "/tmp/one")
	proj.CommitAssistedBy = &off
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	got, err := s.Project("proj-1")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if got.CommitAssistedBy == nil || *got.CommitAssistedBy {
		t.Fatalf("an explicit off did not survive the insert: %v", got.CommitAssistedBy)
	}

	if err := s.UpdateProjectCommitAssistedBy("proj-1", true); err != nil {
		t.Fatalf("turn trailer on: %v", err)
	}
	if got, err = s.Project("proj-1"); err != nil {
		t.Fatalf("get project: %v", err)
	}
	if got.CommitAssistedBy == nil || !*got.CommitAssistedBy {
		t.Fatalf("trailer did not turn on: %v", got.CommitAssistedBy)
	}

	if err := s.UpdateProjectCommitAssistedBy("proj-1", false); err != nil {
		t.Fatalf("turn trailer off: %v", err)
	}
	projects, err := s.ListProjects()
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if len(projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(projects))
	}
	if projects[0].AssistedByEnabled() {
		t.Fatalf("the list read lost the stored off: %v", projects[0].CommitAssistedBy)
	}
}
