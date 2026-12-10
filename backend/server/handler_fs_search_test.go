package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// fsSearchGet sends one file search as the task view's @ picker sends it: with a project and a task.
func fsSearchGet(t *testing.T, s *Server, projectID, taskID string) *httptest.ResponseRecorder {
	t.Helper()
	v := url.Values{"project": {projectID}, "task": {taskID}, "q": {""}}
	req := testRequest(http.MethodGet, "/api/fs/search?"+v.Encode(), nil)
	cookie, csrf := loginTestCSRF(t, s)
	withAuthCSRF(req, cookie, csrf)
	return testResponse(t, s, req)
}

// fsSearchTask sends the search and reports the directory the server walked and the file paths it returned.
func fsSearchTask(t *testing.T, s *Server, projectID, taskID string) (root string, paths []string) {
	t.Helper()
	rr := fsSearchGet(t, s, projectID, taskID)
	if rr.Code != http.StatusOK {
		t.Fatalf("search of task %s: %d %s", taskID, rr.Code, rr.Body.String())
	}
	answer := mustJSON[struct {
		Root    string `json:"root"`
		Results []struct {
			Path string `json:"path"`
		} `json:"results"`
	}](t, rr.Body)
	paths = make([]string, 0, len(answer.Results))
	for _, r := range answer.Results {
		paths = append(paths, r.Path)
	}
	return answer.Root, paths
}

// fsSearchProjectRoot is the project directory as this handler reports it. The handler answers with the path
// it accepted after resolving symlinks, so the test compares against that same resolved path.
func fsSearchProjectRoot(t *testing.T, repo string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatalf("resolve %s: %v", repo, err)
	}
	return resolved
}

// fsSearchWorktreeOf registers a task that has run, and reports it with the worktree the handler walks for
// it — the tree the task's own agent writes into during a run.
func fsSearchWorktreeOf(t *testing.T, s *Server, projID, title string) (taskID, worktree string) {
	t.Helper()
	taskID = createTestTask(t, s, projID, title)
	wt, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	return taskID, wt
}

// fsSearchContent asks the content half of a search and reports each match. The helpers above decode the
// filename half only, which is all the @ picker reads.
func fsSearchContent(t *testing.T, s *Server, projectID, taskID, query string) []searchResult {
	t.Helper()
	v := url.Values{"project": {projectID}, "task": {taskID}, "q": {query}, "content": {"1"}}
	req := testRequest(http.MethodGet, "/api/fs/search?"+v.Encode(), nil)
	cookie, csrf := loginTestCSRF(t, s)
	withAuthCSRF(req, cookie, csrf)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("content search of task %s: %d %s", taskID, rr.Code, rr.Body.String())
	}
	return mustJSON[struct {
		Results []searchResult `json:"results"`
	}](t, rr.Body).Results
}

// TestFSSearchOfATaskAnswersFromItsWorktree answers the @ picker in a task's chat input from that task's
// worktree. The file that exists only in the project directory shows the search was limited to the worktree.
func TestFSSearchOfATaskAnswersFromItsWorktree(t *testing.T) {
	s := testServer(t)
	repo := testgit.Repo(t)
	const projID = "fs-search-worktree"
	if err := s.store.CreateProject(&types.Project{ID: projID, Name: "FS Search Worktree", Path: repo}); err != nil {
		t.Fatal(err)
	}
	// Written but never committed: the file is in the project directory and in no worktree made from its
	// history.
	testgit.WriteFile(t, repo, "project-only.txt", "project\n")

	taskID := createTestTask(t, s, projID, "search the worktree")
	worktree, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	testgit.WriteFile(t, worktree, "worktree-only.txt", "worktree\n")

	root, paths := fsSearchTask(t, s, projID, taskID)
	if root != filepath.Clean(worktree) {
		t.Errorf("root = %q, want the task's worktree %q", root, filepath.Clean(worktree))
	}
	for _, want := range []string{"README.md", "worktree-only.txt"} {
		if !slices.Contains(paths, want) {
			t.Errorf("results = %v, want the worktree file %q", paths, want)
		}
	}
	if slices.Contains(paths, "project-only.txt") {
		t.Errorf("results = %v, want no file that only the project checkout holds", paths)
	}
}

// TestFSSearchOfATaskWithoutAWorktreeAnswersFromTheProject answers from the project directory for a task that
// never ran, which has no worktree directory because the executor creates one when the task starts. The
// project's directory is the only one holding files that task can name.
func TestFSSearchOfATaskWithoutAWorktreeAnswersFromTheProject(t *testing.T) {
	s := testServer(t)
	repo := testgit.Repo(t)
	const projID = "fs-search-no-worktree"
	if err := s.store.CreateProject(&types.Project{ID: projID, Name: "FS Search No Worktree", Path: repo}); err != nil {
		t.Fatal(err)
	}
	testgit.WriteFile(t, repo, "project-only.txt", "project\n")

	taskID := createTestTask(t, s, projID, "search before starting")

	root, paths := fsSearchTask(t, s, projID, taskID)
	if want := fsSearchProjectRoot(t, repo); root != want {
		t.Errorf("root = %q, want the project checkout %q", root, want)
	}
	for _, want := range []string{"README.md", "project-only.txt"} {
		if !slices.Contains(paths, want) {
			t.Errorf("results = %v, want the project file %q", paths, want)
		}
	}
}

// TestFSSearchOfAMissingTaskIsRefused honours a task only when it belongs to the project the same request
// names. Without that check, a request naming a task that does not exist is answered with the project's own
// files, because a missing worktree falls back to that directory.
func TestFSSearchOfAMissingTaskIsRefused(t *testing.T) {
	s := testServer(t)
	repo := testgit.Repo(t)
	const projID = "fs-search-missing-task"
	if err := s.store.CreateProject(&types.Project{ID: projID, Name: "FS Search Missing Task", Path: repo}); err != nil {
		t.Fatal(err)
	}

	rr := fsSearchGet(t, s, projID, "no-such-task")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rr.Code, strings.TrimSpace(rr.Body.String()))
	}
}

// TestFSSearchOfATaskOfAnotherProjectIsRefused refuses a request that pairs one project with another
// project's task: the two arrive uncorrelated. The handler answers some task requests with the requesting
// project's own files, so an unchecked task would be answered instead of refused. A task of another project is
// refused exactly as a missing one is, so the status code cannot be used to ask whether a task exists.
func TestFSSearchOfATaskOfAnotherProjectIsRefused(t *testing.T) {
	s := testServer(t)
	repoA := testgit.Repo(t)
	if err := s.store.CreateProject(&types.Project{ID: "fs-search-a", Name: "FS Search A", Path: repoA}); err != nil {
		t.Fatal(err)
	}
	testgit.WriteFile(t, repoA, "project-a-only.txt", "a\n")
	if err := s.store.CreateProject(&types.Project{ID: "fs-search-b", Name: "FS Search B", Path: testgit.Repo(t)}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateTask(&types.Task{ID: "tb", ProjectID: "fs-search-b", Title: "tb", Status: types.StatusBacklog}); err != nil {
		t.Fatal(err)
	}

	rr := fsSearchGet(t, s, "fs-search-a", "tb")
	if rr.Code == http.StatusOK {
		t.Fatalf("a task of another project was honoured: %s", rr.Body.String())
	}
	if rr.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", rr.Code, strings.TrimSpace(rr.Body.String()))
	}

	// The same request against a task of another project that has a worktree. The worktree directory is found
	// by task id alone, so a request whose task was never checked against its project answers with a different
	// project's files.
	const foreignWorktreeTask = "tb-with-worktree"
	if err := s.store.CreateTask(&types.Task{ID: foreignWorktreeTask, ProjectID: "fs-search-b", Title: "tb2", Status: types.StatusInProgress}); err != nil {
		t.Fatal(err)
	}
	worktreeB, _, err := s.executor.WorktreeMgr().CreateWorktree("fs-search-b", foreignWorktreeTask, "task/"+foreignWorktreeTask, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	testgit.WriteFile(t, worktreeB, "project-b-only.txt", "b\n")

	if rr := fsSearchGet(t, s, "fs-search-a", foreignWorktreeTask); rr.Code != http.StatusNotFound {
		t.Fatalf("a worktree of another project was reached: status %d, %s", rr.Code, strings.TrimSpace(rr.Body.String()))
	}
}

// TestFSSearchContentDoesNotFollowASymlinkOutOfTheTree reads no bytes through a link planted in the tree a
// content search walks. The tree is a task worktree the task's own agent writes into during a run, and every
// matched line is answered to the browser, so a followed link is a read primitive onto any file the server
// can reach.
func TestFSSearchContentDoesNotFollowASymlinkOutOfTheTree(t *testing.T) {
	s := testServer(t)
	const projID = "fs-search-content-symlink"
	repo := testgit.Repo(t)
	if err := s.store.CreateProject(&types.Project{ID: projID, Name: "FS Search Content Symlink", Path: repo}); err != nil {
		t.Fatal(err)
	}
	taskID, worktree := fsSearchWorktreeOf(t, s, projID, "search a planted link")

	const marker = "outside-tree-secret"
	secret := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(secret, []byte("first line\n"+marker+"\nthird line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(worktree, "linked.txt")); err != nil {
		t.Fatalf("plant the link this search must refuse: %v", err)
	}
	testgit.WriteFile(t, worktree, "notes.txt", "first line\nneedle here\n")

	// The query matches the linked file's first line and the ordinary file's, so an answer naming only the
	// ordinary file is the link being refused, not a search that read nothing.
	hits := fsSearchContent(t, s, projID, taskID, "first line")
	for _, h := range hits {
		if h.Path != "notes.txt" {
			t.Errorf("match %+v came from outside the walked tree, want only the ordinary file", h)
		}
	}
	if len(hits) == 0 {
		t.Error("the ordinary file was not searched either")
	}
	if hits := fsSearchContent(t, s, projID, taskID, marker); len(hits) != 0 {
		t.Errorf("content search of the secret's line = %+v, want no result", hits)
	}
}

// TestFSSearchContentSkipsANameThatIsNotARegularFile searches past a named pipe. Opening one waits for a
// writer that never comes, and a search holds one of only two walk slots, so the pipe a task created would
// take half the process's search capacity for the life of the server.
func TestFSSearchContentSkipsANameThatIsNotARegularFile(t *testing.T) {
	s := testServer(t)
	const projID = "fs-search-content-fifo"
	repo := testgit.Repo(t)
	if err := s.store.CreateProject(&types.Project{ID: projID, Name: "FS Search Content FIFO", Path: repo}); err != nil {
		t.Fatal(err)
	}
	taskID, worktree := fsSearchWorktreeOf(t, s, projID, "search a planted pipe")
	testgit.WriteFile(t, worktree, "notes.txt", "first line\nneedle here\n")
	mkFifo(t, filepath.Join(worktree, "pipe"))

	// The request answering is the other half of this test: an open of the name, rather than of the file the
	// walk recognised, never returns.
	hits := fsSearchContent(t, s, projID, taskID, "needle")
	if len(hits) != 1 || hits[0].Path != "notes.txt" || hits[0].Text != "needle here" {
		t.Errorf("content search = %+v, want the ordinary file's one match", hits)
	}
}

// TestContentReaderRefusesALinkOrAnIrregularNameAtItsPath asks scanFile the question the walk cannot answer
// for it: a DirEntry reported the entry's type when the directory was read, and the task owns the directory
// that name sits in, so by the open it can hold anything.
func TestContentReaderRefusesALinkOrAnIrregularNameAtItsPath(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("needle outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "linked.txt")); err != nil {
		t.Fatalf("plant the link this open must refuse: %v", err)
	}
	mkFifo(t, filepath.Join(dir, "pipe"))
	testgit.WriteFile(t, dir, "notes.txt", "needle inside\n")

	m := newLineMatcher("needle", false, false, false, nil)
	rows := []struct {
		name string
		want []searchResult
	}{
		{"linked.txt", nil},
		{"pipe", nil},
		{"notes.txt", []searchResult{{Path: "notes.txt", Line: 1, Text: "needle inside"}}},
	}
	for _, row := range rows {
		var got []searchResult
		(&contentReader{}).scanFile(filepath.Join(dir, row.name), m, func(lineNum int, line []byte) bool {
			got = append(got, searchResult{Path: row.name, Line: lineNum, Text: string(line)})
			return true
		})
		if !slices.Equal(got, row.want) {
			t.Errorf("scanFile(%s) reported %v, want %v", row.name, got, row.want)
		}
	}
}
