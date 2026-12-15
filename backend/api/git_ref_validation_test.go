package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// refMatrixRepo is the repository every target of the matrix reads: the one commit initGitRepo
// writes, a second commit adding refdiff.txt on top of it, and base-branch pinned to the first
// commit — so an accepted comparison names two trees that differ by a file nobody can mistake for
// another, and an accepted log can tell its two histories apart by subject.
func refMatrixRepo(t *testing.T) string {
	t.Helper()
	projPath := t.TempDir()
	initGitRepo(t, projPath)
	testgit.Git(t, projPath, "branch", "base-branch", "HEAD")
	createFile(t, projPath, "refdiff.txt", "the second commit's line\n")
	testgit.Git(t, projPath, "add", "refdiff.txt")
	testgit.Git(t, projPath, "commit", "-m", "add refdiff")
	return projPath
}

func TestGitRefValidation(t *testing.T) {
	// A log that answers the matrix repository's full history: the second commit is on top, so a
	// route that ignored the ref it was given and read HEAD would still answer this.
	fullHistory := func(t *testing.T, rr *httptest.ResponseRecorder) {
		requireSubjects(t, decodedGitLog(t, rr).Commits, "add refdiff", "Initial commit")
	}
	// The task-log fixture moves the task branch ahead of what its worktree has checked out, so
	// these two subjects are what only the task's own branch can answer with.
	taskBranchHistory := func(t *testing.T, rr *httptest.ResponseRecorder) {
		requireSubjects(t, decodedGitLog(t, rr).Commits, "task branch work", "Initial commit")
	}

	targets := []struct {
		name string
		// setup builds the fixture and returns the mux plus a URL builder for one ref
		// position (each route exposes its refs under different parameter names). The empty
		// parameter name asks for an accepted row's raw query string.
		setup func(t *testing.T) (mux *http.ServeMux, url func(param, value string) string)
		// params are the ref positions the matrix poisons; each takes the others' defaults.
		params []string
		// ref builds the value under test from a bare invalid character. The diff routes
		// take full revs, so the character is embedded in a rev-looking string there.
		ref func(ch string) string
		// accepted is the other half of the contract: the spellings the route must answer for,
		// and what the answer must hold. A row naming no ref exercises the route's own default —
		// HEAD for a project, the task's branch for a task.
		accepted []acceptedRef
	}{
		{
			name: "project log",
			setup: func(t *testing.T) (*http.ServeMux, func(string, string) string) {
				h, s, _, _ := newTestGitHandler(t)
				projPath := refMatrixRepo(t)
				if err := s.CreateProject(&types.Project{ID: "log-char-proj", Name: "log-char-proj", Path: projPath}); err != nil {
					t.Fatal(err)
				}
				return newTestGitMux(h), func(param, value string) string {
					if param == "" {
						return "/api/projects/log-char-proj/git/log?" + value
					}
					return "/api/projects/log-char-proj/git/log?branch=" + value + "&full=1"
				}
			},
			params: []string{"branch"},
			ref:    func(ch string) string { return ch },
			accepted: []acceptedRef{
				{query: "branch=HEAD&full=1", check: fullHistory},
				{query: "full=1", check: fullHistory}, // no branch at all: the default is HEAD
				{query: "branch=base-branch&full=1", check: func(t *testing.T, rr *httptest.ResponseRecorder) {
					log := decodedGitLog(t, rr)
					requireSubjects(t, log.Commits, "Initial commit")
					if log.CurrentBranch == "" {
						t.Error("current_branch was not resolved for the project checkout")
					}
				}},
			},
		},
		{
			name: "project diff",
			setup: func(t *testing.T) (*http.ServeMux, func(string, string) string) {
				h, s, _, _ := newTestGitHandler(t)
				projPath := refMatrixRepo(t)
				if err := s.CreateProject(&types.Project{ID: "refval-diff-proj", Name: "refval-diff-proj", Path: projPath}); err != nil {
					t.Fatal(err)
				}
				return newTestGitMux(h), func(param, value string) string {
					if param == "" {
						return "/api/projects/refval-diff-proj/git/diff?" + value
					}
					if param == "base" {
						return "/api/projects/refval-diff-proj/git/diff?base=" + value + "&head=HEAD"
					}
					return "/api/projects/refval-diff-proj/git/diff?base=HEAD&head=" + value
				}
			},
			params: []string{"base", "head"},
			ref:    func(ch string) string { return "feat" + ch + "branch" },
			accepted: []acceptedRef{
				{query: "base=base-branch&head=HEAD", check: func(t *testing.T, rr *httptest.ResponseRecorder) {
					requireParsedDiffFiles(t, rr, "refdiff.txt")
				}},
			},
		},
		{
			name: "task log",
			setup: func(t *testing.T) (*http.ServeMux, func(string, string) string) {
				h, s, _, worktreesDir := newTestGitHandler(t)
				projPath := t.TempDir()
				initGitRepo(t, projPath)
				if err := s.CreateProject(&types.Project{ID: "refval-tasklog-proj", Name: "refval-tasklog-proj", Path: projPath}); err != nil {
					t.Fatal(err)
				}
				task := &types.Task{ID: "refval-tasklog-task", ProjectID: "refval-tasklog-proj",
					Title: "log task", Status: types.StatusInProgress, Branch: "main"}
				if err := s.CreateTask(task); err != nil {
					t.Fatal(err)
				}
				wtPath := filepath.Join(worktreesDir, "refval-tasklog-proj", task.ID)
				createWorktreeAt(t, projPath, wtPath, "main")
				// The task branch moves ahead of what the worktree has checked out, so the
				// route's default rev is distinguishable from the worktree's HEAD.
				createFile(t, wtPath, "on-task-branch.txt", "work on the task branch\n")
				testgit.Git(t, wtPath, "add", "on-task-branch.txt")
				testgit.Git(t, wtPath, "commit", "-m", "task branch work")
				testgit.Git(t, wtPath, "checkout", "-q", "-B", "head-is-behind", "HEAD~1")
				return newTestGitMux(h), func(param, value string) string {
					if param == "" {
						return "/api/projects/refval-tasklog-proj/tasks/refval-tasklog-task/git/log?" + value
					}
					return "/api/projects/refval-tasklog-proj/tasks/refval-tasklog-task/git/log?branch=" + value + "&full=1"
				}
			},
			params: []string{"branch"},
			ref:    func(ch string) string { return ch },
			accepted: []acceptedRef{
				{query: "branch=main&full=1", check: taskBranchHistory},
				// The absent branch is the task's own, not the worktree's checked-out one.
				{query: "full=1", check: taskBranchHistory},
				{query: "branch=head-is-behind&full=1", check: func(t *testing.T, rr *httptest.ResponseRecorder) {
					requireSubjects(t, decodedGitLog(t, rr).Commits, "Initial commit")
				}},
			},
		},
		{
			name: "task diff",
			setup: func(t *testing.T) (*http.ServeMux, func(string, string) string) {
				h, s, _, worktreesDir := newTestGitHandler(t)
				projPath := refMatrixRepo(t)
				if err := s.CreateProject(&types.Project{ID: "refval-taskdiff-proj", Name: "refval-taskdiff-proj", Path: projPath}); err != nil {
					t.Fatal(err)
				}
				task := &types.Task{ID: "refval-taskdiff-task", ProjectID: "refval-taskdiff-proj",
					Title: "diff task", Status: types.StatusInProgress, Branch: "main"}
				if err := s.CreateTask(task); err != nil {
					t.Fatal(err)
				}
				createWorktreeAt(t, projPath, filepath.Join(worktreesDir, "refval-taskdiff-proj", task.ID), "main")
				return newTestGitMux(h), func(param, value string) string {
					if param == "" {
						return "/api/projects/refval-taskdiff-proj/tasks/refval-taskdiff-task/diff?" + value
					}
					return "/api/projects/refval-taskdiff-proj/tasks/refval-taskdiff-task/diff?" + param + "=" + value
				}
			},
			params: []string{"base", "head"},
			ref:    func(ch string) string { return "feat" + ch + "branch" },
			accepted: []acceptedRef{
				{query: "base=base-branch&head=HEAD&parsed=1", check: func(t *testing.T, rr *httptest.ResponseRecorder) {
					requireParsedFilesIn(t, rr, "refdiff.txt")
				}},
			},
		},
	}

	// The space is URL-encoded because that is how it arrives from a browser.
	encoded := map[string]string{" ": "feat%20branch"}

	for _, tgt := range targets {
		t.Run(tgt.name, func(t *testing.T) {
			mux, url := tgt.setup(t)

			for _, param := range tgt.params {
				// Dash-prefixed refs are sent verbatim — that is exactly the shape git would
				// misread as an option.
				for _, option := range []string{"-foo", "--format=json"} {
					t.Run(param+"/"+option, func(t *testing.T) {
						rr := doRequest(t, mux, "GET", url(param, option))
						if rr.Code != http.StatusBadRequest {
							t.Fatalf("%s=%q: status = %d, want 400; body: %s",
								param, option, rr.Code, rr.Body.String())
						}
					})
				}

				for _, ch := range invalidBranchChars {
					value, ok := encoded[ch]
					if !ok {
						value = tgt.ref(ch)
					}
					t.Run(param+"/"+strings.TrimSpace(ch), func(t *testing.T) {
						rr := doRequest(t, mux, "GET", url(param, value))
						if rr.Code != http.StatusBadRequest {
							t.Fatalf("%s=%q: status = %d, want 400; body: %s",
								param, value, rr.Code, rr.Body.String())
						}
					})
				}
			}

			for _, acc := range tgt.accepted {
				t.Run("accepted/"+acc.query, func(t *testing.T) {
					rr := doRequest(t, mux, "GET", url("", acc.query))
					if rr.Code != http.StatusOK {
						t.Fatalf("query %q: status = %d, want 200; body: %s", acc.query, rr.Code, rr.Body.String())
					}
					acc.check(t, rr)
				})
			}
		})
	}
}
