package api

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"mike/backend/types"
)

// The manifest carries no rows, so for a file git moved without changing a line its two names are the
// whole answer.
func TestTaskDiffManifestNamesThePathThatMoved(t *testing.T) {
	h, s, _, worktreesDir := newTestGitHandler(t)
	projPath := t.TempDir()
	initGitRepo(t, projPath)
	if err := s.CreateProject(&types.Project{ID: "mv-proj", Name: "mv-proj", Path: projPath}); err != nil {
		t.Fatal(err)
	}
	task := &types.Task{ID: "mv-task", ProjectID: "mv-proj", Title: "move the note", Status: types.StatusInProgress, Branch: "task/mv-task"}
	if err := s.CreateTask(task); err != nil {
		t.Fatal(err)
	}
	writeWorktreeBytes(t, projPath, "notes.txt", []byte("one\ntwo\nthree\n"))
	mustRun(t, projPath, "git", "add", "--", "notes.txt")
	mustRun(t, projPath, "git", "commit", "-m", "a note to move")
	wtPath := filepath.Join(worktreesDir, "mv-proj", "mv-task")
	createWorktreeAt(t, projPath, wtPath, "task/mv-task")
	if err := os.MkdirAll(filepath.Join(wtPath, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustRun(t, wtPath, "git", "mv", "notes.txt", "docs/notes.txt")

	mux := newTestGitMux(h)
	mux.HandleFunc("GET /api/projects/{projectID}/tasks/{taskID}/diff/file", h.HandleTaskDiffFile)
	body := decodeJSONBody(t, doRequest(t, mux, http.MethodGet,
		"/api/projects/mv-proj/tasks/mv-task/diff").Body.Bytes())
	moved, _ := body["files"].(map[string]any)["docs/notes.txt"].(map[string]any)
	if moved == nil {
		t.Fatalf("the moved path is not in the manifest at all: %v", body["files"])
	}
	if moved["origPath"] != "notes.txt" {
		t.Errorf("origPath = %v, so the row shows a move as a new file with no origin", moved["origPath"])
	}
	if moved["hasWorking"] != true {
		t.Errorf("hasWorking = %v, so no section of the panel lists the move", moved["hasWorking"])
	}
	if moved["staged"] != true {
		t.Errorf("staged = %v, so the move is filed under Unstaged and the commit button never offers it", moved["staged"])
	}
	for _, name := range []string{"isNew", "isDeleted"} {
		if moved[name] == true {
			t.Errorf("%s = true on a file that neither appeared nor went away", name)
		}
	}

	// The panel reads /diff/file after the manifest, so the name has to be there too.
	one := decodeJSONBody(t, doRequest(t, mux, http.MethodGet,
		"/api/projects/mv-proj/tasks/mv-task/diff/file?path=docs/notes.txt").Body.Bytes())
	if one["origPath"] != "notes.txt" {
		t.Errorf("origPath = %v from /diff/file, so a re-read of one file loses where it came from", one["origPath"])
	}
}
