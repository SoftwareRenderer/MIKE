package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
	wt := addTaskWorktree(t, s, projID, taskID)
	return taskID, wt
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
	worktree := addTaskWorktree(t, s, projID, taskID)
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

func TestHandleFSSearch(t *testing.T) {
	s := testServer(t)
	cookie, csrfToken := loginTestCSRF(t, s)

	tmpDir := t.TempDir()
	mkdirTestTree(t, filepath.Join(tmpDir, "src", "components"))
	mkdirTestTree(t, filepath.Join(tmpDir, "node_modules", "pkg"))
	writeTestFile(t, filepath.Join(tmpDir, "README.md"), "readme")
	writeTestFile(t, filepath.Join(tmpDir, "src", "app.ts"), "app")
	writeTestFile(t, filepath.Join(tmpDir, "src", "components", "Button.svelte"), "button")
	writeTestFile(t, filepath.Join(tmpDir, "src", "utils.ts"), "utils")
	writeTestFile(t, filepath.Join(tmpDir, "node_modules", "pkg", "index.js"), "pkg")
	writeTestFile(t, filepath.Join(tmpDir, ".hidden"), "hidden")

	projectID := "test-search-project"
	if err := s.store.CreateProject(&types.Project{ID: projectID, Name: "Test Search", Path: tmpDir}); err != nil {
		t.Fatalf("create project: %v", err)
	}

	t.Run("searches files by name", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=app&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := result["results"].([]any)
		if len(results) != 1 {
			t.Fatalf("expected 1 result, got %d", len(results))
		}
		first := results[0].(map[string]any)
		if first["path"] != "src/app.ts" {
			t.Fatalf("expected src/app.ts, got %v", first["path"])
		}
	})

	t.Run("searches files by path segment", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=src&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := result["results"].([]any)
		if len(results) < 2 {
			t.Fatalf("expected at least 2 results, got %d", len(results))
		}
	})

	t.Run("returns all files with empty query", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := result["results"].([]any)
		// Every file under the root except those under node_modules and every dot-prefixed name
		if len(results) != 4 {
			paths := make([]string, len(results))
			for i, r := range results {
				paths[i] = r.(map[string]any)["path"].(string)
			}
			t.Fatalf("expected 4 results, got %d: %v", len(results), paths)
		}
	})

	t.Run("excludes ignored directories", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=pkg&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := toAnySlice(result["results"])
		if len(results) != 0 {
			t.Fatalf("expected 0 results (node_modules excluded), got %d", len(results))
		}
	})

	t.Run("excludes dot-prefixed files", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=hidden&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := toAnySlice(result["results"])
		if len(results) != 0 {
			t.Fatalf("expected 0 results (.hidden is never searched), got %d", len(results))
		}
	})

	t.Run("rejects missing project parameter", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=test", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("rejects path traversal via project param", func(t *testing.T) {
		// A project name that walks out of the allowed roots is refused before any tree is named.
		req := testRequest(http.MethodGet, "/api/fs/search?q=test&project=../../etc", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d: %s", rr.Code, rr.Body.String())
		}
	})

	t.Run("filename search lists more than ten files", func(t *testing.T) {
		for i := 0; i < 20; i++ {
			filename := filepath.Join(tmpDir, fmt.Sprintf("file%02d.txt", i))
			writeTestFile(t, filename, fmt.Sprintf("content %d", i))
		}
		req := testRequest(http.MethodGet, "/api/fs/search?q=file&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		if results := result["results"].([]any); len(results) != 20 {
			t.Fatalf("filename search is capped below searchLimit: got %d of 20 files", len(results))
		}
	})

	t.Run("content search stops at the ceiling inside one file", func(t *testing.T) {
		// The ceiling has to stop the scan of one file, not just the walk, or a single file answers twice
		// what the request asked for.
		var many strings.Builder
		for i := 0; i < 2*searchLimit; i++ {
			many.WriteString("needle line\n")
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "many.txt"), []byte(many.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		req := testRequest(http.MethodGet, "/api/fs/search?q=needle&content=1&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		if results := result["results"].([]any); len(results) != searchLimit {
			t.Fatalf("expected exactly %d results, got %d", searchLimit, len(results))
		}
		// The panel cannot tell 1000 matches from 1000+ by row count, so a stopped walk has to say so.
		if result["truncated"] != true {
			t.Errorf("expected truncated=true when the ceiling stopped the walk, got %v", result["truncated"])
		}
	})

	t.Run("says the answer is complete when the walk ran to the end", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=README&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		if len(result["results"].([]any)) == 0 {
			t.Fatal("the fixture's README.md was not found")
		}
		if result["truncated"] != false {
			t.Errorf("expected truncated=false for an answer the ceiling did not reach, got %v", result["truncated"])
		}
	})

	writeTestFile(t, filepath.Join(tmpDir, "greeting.txt"), "Hello world\nGoodbye world\n")
	writeTestFile(t, filepath.Join(tmpDir, "src", "app.ts"), "const x = 42;\nfunction hello() { return 'hi'; }\n")
	writeTestFile(t, filepath.Join(tmpDir, "src", "utils.ts"), "// utility functions\nexport function format(s: string) { return s.trim(); }\n")
	writeTestFile(t, filepath.Join(tmpDir, "binary.dat"), "hello\x00world\x00data")

	t.Run("content search finds matching lines", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=hello&content=1&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := result["results"].([]any)
		// "Hello world" matches greeting.txt, and "function hello()" matches app.ts.
		found := false
		for _, r := range results {
			m := r.(map[string]any)
			if m["path"] == "src/app.ts" {
				if m["line"].(float64) != 2 {
					t.Fatalf("expected line 2, got %v", m["line"])
				}
				found = true
			}
		}
		if !found {
			t.Fatalf("expected to find match in src/app.ts, got: %v", results)
		}
	})

	t.Run("content search with case sensitivity", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=Hello&case=1&content=1&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := result["results"].([]any)
		// Only "Hello world" in greeting.txt line 1 matches; "hello()" in app.ts does not, so the search is case-sensitive.
		var foundGreeting, foundApp bool
		for _, r := range results {
			m := r.(map[string]any)
			if m["path"] == "greeting.txt" {
				foundGreeting = true
			}
			if m["path"] == "src/app.ts" {
				foundApp = true
			}
		}
		if !foundGreeting {
			t.Fatal("expected match in greeting.txt")
		}
		if foundApp {
			t.Fatal("expected NO match in src/app.ts (case sensitive)")
		}
	})

	t.Run("content search with regex", func(t *testing.T) {
		q := url.QueryEscape(`export\s+function`)
		req := testRequest(http.MethodGet, "/api/fs/search?q="+q+"&regex=1&content=1&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := result["results"].([]any)
		found := false
		for _, r := range results {
			m := r.(map[string]any)
			if m["path"] == "src/utils.ts" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected regex match in src/utils.ts, got: %v", results)
		}
	})

	t.Run("content search with whole word", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=hi&word=1&content=1&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := result["results"].([]any)
		// "hi" matches in app.ts as a word, but not inside "utility" in utils.ts.
		found := false
		for _, r := range results {
			m := r.(map[string]any)
			if m["path"] == "src/app.ts" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected whole-word match for 'hi' in src/app.ts, got: %v", results)
		}
	})

	t.Run("binary file skipped for content search but matched by filename", func(t *testing.T) {
		// A content search for "hello" does not match inside binary.dat.
		req := testRequest(http.MethodGet, "/api/fs/search?q=hello&content=1&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}
		result := mustJSON[map[string]any](t, rr.Body)
		results := result["results"].([]any)
		for _, r := range results {
			m := r.(map[string]any)
			if m["path"] == "binary.dat" {
				t.Fatalf("expected binary.dat to be skipped in content search, but found: %v", m)
			}
		}
		// A filename search still finds it.
		req2 := testRequest(http.MethodGet, "/api/fs/search?q=binary&project="+projectID, nil)
		withAuthCSRF(req2, cookie, csrfToken)
		rr2 := testResponse(t, s, req2)
		if rr2.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr2.Code, rr2.Body.String())
		}
		result2 := mustJSON[map[string]any](t, rr2.Body)
		results2 := result2["results"].([]any)
		found := false
		for _, r := range results2 {
			m := r.(map[string]any)
			if m["path"] == "binary.dat" {
				found = true
			}
		}
		if !found {
			t.Fatal("expected binary.dat in filename search")
		}
	})

	t.Run("invalid regex returns error", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/search?q=[invalid&regex=1&content=1&project="+projectID, nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
		}
	})
}

// TestFSSearchFilenamePattern decides which names a filename-mode pattern answers with: one compiled
// pattern per request, bounded by the whole-word toggle when it is on, and a pattern that does not compile
// matches nothing rather than failing the request.
func TestFSSearchFilenamePattern(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	base := t.TempDir()
	for _, name := range []string{"a.go", "b.txt", "handler.go", "ahandlerb.go"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte("package a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.CreateProject(&types.Project{ID: "fs-rx", Name: "FS Regex Project", Path: base}); err != nil {
		t.Fatal(err)
	}

	search := func(q string, wholeWord bool) []string {
		t.Helper()
		v := url.Values{"project": {"fs-rx"}, "q": {q}, "regex": {"1"}}
		if wholeWord {
			v.Set("word", "1")
		}
		req := testRequest(http.MethodGet, "/api/fs/search?"+v.Encode(), nil)
		withAuthCSRF(req, cookie, csrf)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("search %q: got %d: %s", q, rr.Code, rr.Body.String())
		}
		var resp struct {
			Results []struct {
				Path string `json:"path"`
			} `json:"results"`
		}
		if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
			t.Fatalf("decode search response: %v", err)
		}
		paths := make([]string, 0, len(resp.Results))
		for _, r := range resp.Results {
			paths = append(paths, r.Path)
		}
		return paths
	}

	if got := search(`\.go$`, false); !slices.Equal(got, []string{"a.go", "ahandlerb.go", "handler.go"}) {
		t.Errorf("pattern matched %v, want the three .go names and not b.txt", got)
	}
	// An unbalanced paren is not a valid pattern: the request still succeeds and nothing matches.
	if got := search(`(`, false); len(got) != 0 {
		t.Errorf("invalid pattern matched %v, want no results", got)
	}
	if got := search(`handler`, true); len(got) != 1 || got[0] != "handler.go" {
		t.Errorf("whole-word pattern matched %v, want exactly [handler.go]", got)
	}
	// Without the toggle the same pattern is a plain substring test, so the longer name answers too.
	if got := search(`handler`, false); len(got) != 2 {
		t.Errorf("pattern without the whole-word toggle matched %v, want both files", got)
	}
	if got := search(`^handler\.go$`, true); len(got) != 1 || got[0] != "handler.go" {
		t.Errorf("anchored whole-word pattern matched %v, want exactly [handler.go]", got)
	}
}

// TestFSSearchSkipsDotNames reaches no dot-prefixed file or directory in either half of a search, and keeps
// the non-dot caches out as well. One token sits in most files of the fixture, so a single content query
// answers both halves.
func TestFSSearchSkipsDotNames(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)
	base := t.TempDir()
	for rel, content := range map[string]string{
		".env":                      "token = dot-search-token\n",
		".gitignore":                "build/\n",
		".github/workflows/ci.yml":  "name: dot-search-token\n",
		".vscode/settings.json":     "dot-search-token in the editor settings\n",
		"main.go":                   "package main // dot-search-token\n",
		".git/config":               "dot-search-token from the git directory\n",
		"node_modules/pkg/leak.txt": "dot-search-token from node_modules\n",
	} {
		full := filepath.Join(base, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.CreateProject(&types.Project{ID: "fs-dots", Name: "FS Dots Project", Path: base}); err != nil {
		t.Fatal(err)
	}

	type searchResp struct {
		Results []struct {
			Path string `json:"path"`
		} `json:"results"`
	}

	search := func(q string, content bool) map[string]bool {
		t.Helper()
		v := url.Values{"project": {"fs-dots"}, "q": {q}}
		if content {
			v.Set("content", "1")
		}
		req := testRequest(http.MethodGet, "/api/fs/search?"+v.Encode(), nil)
		withAuthCSRF(req, cookie, csrf)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("search %q: %d %s", q, rr.Code, rr.Body.String())
		}
		var resp searchResp
		if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
			t.Fatalf("decode search response: %v", err)
		}
		got := map[string]bool{}
		for _, r := range resp.Results {
			got[r.Path] = true
		}
		return got
	}

	for _, q := range []string{"ci.yml", "env", "gitignore", "settings"} {
		if names := search(q, false); len(names) != 0 {
			t.Errorf("filename search for %q reached a dot-prefixed name: %v", q, names)
		}
	}
	if names := search("main", false); !names["main.go"] {
		t.Errorf("filename search lost the ordinary file: %v", names)
	}

	contents := search("dot-search-token", true)
	if !contents["main.go"] {
		t.Errorf("content search missed the ordinary file: %v", contents)
	}
	for _, skip := range []string{".env",
		filepath.Join(".github", "workflows", "ci.yml"),
		filepath.Join(".vscode", "settings.json"),
		filepath.Join(".git", "config"),
		filepath.Join("node_modules", "pkg", "leak.txt")} {
		if contents[skip] {
			t.Errorf("content search read into %s, which no search walks", skip)
		}
	}
}

// TestSearchSlotsBound makes a search that cannot get a walk slot wait for one, and ends that wait when its
// request ends.
func TestSearchSlotsBound(t *testing.T) {
	slots := make(searchSlots, 2)

	first, err := slots.acquire(t.Context())
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	second, err := slots.acquire(t.Context())
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	defer second()

	type outcome struct {
		release func()
		err     error
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	admitted := make(chan outcome, 1)
	go func() {
		release, err := slots.acquire(ctx)
		admitted <- outcome{release: release, err: err}
	}()

	select {
	case got := <-admitted:
		t.Fatalf("a third walk was admitted while both slots were held: %v", got.err)
	case <-time.After(50 * time.Millisecond):
	}

	// The freed slot goes to the waiter, so both are held again for what follows.
	first()
	var third func()
	select {
	case got := <-admitted:
		if got.err != nil {
			t.Fatalf("waiter after a release: %v", got.err)
		}
		third = got.release
		defer third()
	case <-time.After(2 * time.Second):
		t.Fatal("the released slot was never taken")
	}

	// A spent release neither blocks nor frees a slot the search does not hold.
	first()

	// Both slots are held again, so this waiter's only way out is its own context.
	blocked, cancelBlocked := context.WithCancel(t.Context())
	blockedErr := make(chan error, 1)
	go func() {
		_, err := slots.acquire(blocked)
		blockedErr <- err
	}()
	cancelBlocked()
	select {
	case err := <-blockedErr:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a wait with no reader ended with %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the cancelled wait never ended")
	}
}
