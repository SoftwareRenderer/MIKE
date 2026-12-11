package store

import "testing"

// Each provenance flag is the grant a deletion needs to remove the folder at Path, so each must survive
// every read shape.

func TestProjectClonedRoundTrips(t *testing.T) {
	s := testStore(t)

	written := newProject("proj-cloned", "Cloned", "/tmp/cloned")
	written.Cloned = true
	if err := s.CreateProject(written); err != nil {
		t.Fatalf("create the cloned project: %v", err)
	}
	if err := s.CreateProject(newProject("proj-added", "Added", "/tmp/added")); err != nil {
		t.Fatalf("create the added project: %v", err)
	}

	got, err := s.GetProject("proj-cloned")
	if err != nil {
		t.Fatalf("get the cloned project: %v", err)
	}
	if !got.Cloned {
		t.Error("a row stored cloned read back uncloned")
	}
	if got, err = s.GetProject("proj-added"); err != nil {
		t.Fatalf("get the added project: %v", err)
	}
	if got.Cloned {
		t.Error("a row stored without the flag read back cloned")
	}

	listed, err := s.ListProjects()
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("ListProjects = %d rows, want 2", len(listed))
	}
	for _, p := range listed {
		want := p.ID == "proj-cloned"
		if p.Cloned != want {
			t.Errorf("%s: cloned = %v, want %v", p.ID, p.Cloned, want)
		}
		if p.Initialized {
			t.Errorf("%s: a row written without the init flag read back initialized", p.ID)
		}
	}
}

// The two grants are separate columns: a folder this server initialized reads back initialized, not cloned.
func TestProjectInitializedRoundTrips(t *testing.T) {
	s := testStore(t)

	written := newProject("proj-init", "Initialized", "/tmp/initialized")
	written.Initialized = true
	if err := s.CreateProject(written); err != nil {
		t.Fatalf("create the initialized project: %v", err)
	}

	got, err := s.GetProject("proj-init")
	if err != nil {
		t.Fatalf("get the initialized project: %v", err)
	}
	if !got.Initialized {
		t.Error("a row stored initialized read back uninitialized")
	}
	if got.Cloned {
		t.Error("a row stored initialized read back cloned")
	}

	listed, err := s.ListProjects()
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("ListProjects = %d rows, want 1", len(listed))
	}
	if !listed[0].Initialized {
		t.Error("the initialized grant did not survive the list read")
	}
}
