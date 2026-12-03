package server

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// fsOpsProject creates a non-sandboxed project at <temp>/repo holding `files`, whose keys are
// repository-relative paths.
func fsOpsProject(t *testing.T, s *Server, id string, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	for rel, content := range files {
		full := filepath.Join(repo, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.store.CreateProject(&types.Project{ID: id, Name: "FS Ops Project", Path: repo}); err != nil {
		t.Fatal(err)
	}
	return repo
}

// fsOpsPost runs one of the batch routes and decodes the answer. It returns the status so a test
// can expect a failure.
func fsOpsPost(t *testing.T, s *Server, route, project, task string, body any) (int, fsOpsResponse) {
	t.Helper()
	cookie, csrf := loginTestCSRF(t, s)
	q := url.Values{"project": {project}}
	if task != "" {
		q.Set("task", task)
	}
	req := testRequest(http.MethodPost, "/api/fs/"+route+"?"+q.Encode(), body)
	withAuthCSRF(req, cookie, csrf)
	rr := testResponse(t, s, req)
	var res fsOpsResponse
	if rr.Code == http.StatusOK {
		res = mustJSON[fsOpsResponse](t, rr.Body)
	}
	return rr.Code, res
}

// fsRenamePost runs POST /api/fs/rename, whose answer is one path rather than a batch.
func fsRenamePost(t *testing.T, s *Server, project, path, name string) (int, string) {
	t.Helper()
	cookie, csrf := loginTestCSRF(t, s)
	req := testRequest(http.MethodPost, "/api/fs/rename?project="+project, map[string]string{
		"path": path, "name": name,
	})
	withAuthCSRF(req, cookie, csrf)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusOK {
		return rr.Code, rr.Body.String()
	}
	return rr.Code, mustJSON[map[string]string](t, rr.Body)["path"]
}

// fsOpsGitRepo is a project row over a real git checkout, so a worktree can be created from it.
func fsOpsGitRepo(t *testing.T, s *Server, id string, files map[string]string) string {
	t.Helper()
	repo := fsOpsProject(t, s, id, files)
	testgit.Git(t, repo, "init")
	testgit.Git(t, repo, "config", "user.email", "test@test.com")
	testgit.Git(t, repo, "config", "user.name", "Test")
	testgit.Git(t, repo, "add", ".")
	testgit.Git(t, repo, "commit", "-m", "commit")
	return repo
}

func TestFSDeleteRemovesFilesAndDirectories(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-del", map[string]string{
		"a.txt":          "a",
		"keep.txt":       "keep",
		"dir/b.txt":      "b",
		"dir/deep/c.txt": "c",
	})

	status, res := fsOpsPost(t, s, "delete", "fs-ops-del", "", map[string]any{
		"paths": []string{filepath.Join(repo, "a.txt"), filepath.Join(repo, "dir")},
	})
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if len(res.Done) != 2 || len(res.Failed) != 0 {
		t.Fatalf("done/failed = %+v / %+v", res.Done, res.Failed)
	}
	for _, gone := range []string{"a.txt", "dir"} {
		if _, err := os.Lstat(filepath.Join(repo, gone)); !os.IsNotExist(err) {
			t.Errorf("%s survived the delete", gone)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, "keep.txt")); err != nil {
		t.Errorf("a path outside the batch was removed: %v", err)
	}
}

func TestFSDeleteRefusesTreeRootsAndGitPaths(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-del-root", map[string]string{
		"a.txt":       "a",
		".git/config": "[core]",
	})

	// One item failing is still a successful request: 200, with the reason beside that path.
	status, res := fsOpsPost(t, s, "delete", "fs-ops-del-root", "", map[string]any{
		"paths": []string{repo, filepath.Join(repo, ".git")},
	})
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if len(res.Done) != 0 || len(res.Failed) != 2 {
		t.Fatalf("done/failed = %+v / %+v", res.Done, res.Failed)
	}
	if !strings.Contains(res.Failed[0].Reason, "cannot be deleted") {
		t.Errorf("root refusal said %q", res.Failed[0].Reason)
	}
	if !strings.Contains(res.Failed[1].Reason, ".git") {
		t.Errorf("git refusal said %q", res.Failed[1].Reason)
	}
	if _, err := os.Stat(filepath.Join(repo, "a.txt")); err != nil {
		t.Errorf("the checkout was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "config")); err != nil {
		t.Errorf("the git directory was removed: %v", err)
	}
}

func TestFSDeleteStaysInsideTheProject(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-del-escape", map[string]string{"a.txt": "a"})
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	testgit.WriteFile(t, outside, "secret.txt", "host secret")
	link := filepath.Join(repo, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{secret, filepath.Join(link, "secret.txt"), filepath.Join(repo, "..")} {
		req := testRequest(http.MethodPost, "/api/fs/delete?project=fs-ops-del-escape", map[string]any{
			"paths": []string{path},
		})
		cookie, csrf := loginTestCSRF(t, s)
		withAuthCSRF(req, cookie, csrf)
		if rr := testResponse(t, s, req); rr.Code != http.StatusBadRequest {
			t.Errorf("delete of %q: status %d, want 400: %s", path, rr.Code, rr.Body.String())
		}
	}
	if _, err := os.Stat(secret); err != nil {
		t.Errorf("a delete reached outside the project: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "a.txt")); err != nil {
		t.Errorf("the project was removed by a refused request: %v", err)
	}
}

// TestFSDeleteRefusesWorktreeGitPointer refuses the .git pointer file of a worktree, whose deletion breaks
// every worktree of the repository.
func TestFSDeleteRefusesWorktreeGitPointer(t *testing.T) {
	s := testServer(t)
	projID := "fs-ops-del-pointer"
	fsOpsGitRepo(t, s, projID, map[string]string{"f.txt": "base"})

	taskID := createTestTask(t, s, projID, "delete pointer")
	worktree, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	_, res := fsOpsPost(t, s, "delete", projID, taskID, map[string]any{
		"paths": []string{filepath.Join(worktree, ".git")},
	})
	if len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Reason, ".git") {
		t.Fatalf("failed = %+v, want the .git refusal", res.Failed)
	}
	if _, err := os.Stat(filepath.Join(worktree, ".git")); err != nil {
		t.Fatalf("the worktree's .git pointer was deleted: %v", err)
	}
}

// TestFSCopyReportsWhereEachRowLanded answers where each copy went: `to` is where the copy went and `renamed`
// is the server admitting it chose a different name. A destination folder that already holds the name takes
// `name copy`, `name copy2`, … rather than overwriting or failing.
func TestFSCopyReportsWhereEachRowLanded(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-copy", map[string]string{
		"report.txt":      "one",
		"report copy.txt": "two",
		"note.md":         "note",
		"docs/x.md":       "x",
	})

	t.Run("into the folder that already holds the name", func(t *testing.T) {
		status, res := fsOpsPost(t, s, "copy", "fs-ops-copy", "", map[string]any{
			"paths": []string{filepath.Join(repo, "report.txt")},
			"dest":  repo,
		})
		if status != http.StatusOK {
			t.Fatalf("status = %d", status)
		}
		if len(res.Done) != 1 || len(res.Failed) != 0 {
			t.Fatalf("done/failed = %+v / %+v", res.Done, res.Failed)
		}
		want := filepath.Join(repo, "report copy2.txt")
		if res.Done[0].To != want || !res.Done[0].Renamed {
			t.Errorf("to = %q (renamed %v), want %q", res.Done[0].To, res.Done[0].Renamed, want)
		}
		if got, err := os.ReadFile(want); err != nil || string(got) != "one" {
			t.Errorf("renamed copy content = %q, %v", got, err)
		}
		if _, err := os.Stat(filepath.Join(repo, "report.txt")); err != nil {
			t.Errorf("a copy removed its source: %v", err)
		}
	})

	t.Run("into another folder, where the name is free", func(t *testing.T) {
		status, res := fsOpsPost(t, s, "copy", "fs-ops-copy", "", map[string]any{
			"paths": []string{filepath.Join(repo, "note.md")},
			"dest":  filepath.Join(repo, "docs"),
		})
		if status != http.StatusOK || len(res.Done) != 1 || res.Done[0].Renamed {
			t.Fatalf("status %d, done/failed = %+v / %+v", status, res.Done, res.Failed)
		}
		if res.Done[0].To != filepath.Join(repo, "docs", "note.md") {
			t.Errorf("to = %q", res.Done[0].To)
		}
		if got, err := os.ReadFile(filepath.Join(repo, "docs", "note.md")); err != nil || string(got) != "note" {
			t.Errorf("copied content = %q, %v", got, err)
		}
	})
}

func TestFSCopyRefusesAGitDestination(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-git-dest", map[string]string{"a.txt": "a", ".git/config": "[core]"})

	status, _ := fsOpsPost(t, s, "copy", "fs-ops-git-dest", "", map[string]any{
		"paths": []string{filepath.Join(repo, "a.txt")}, "dest": filepath.Join(repo, ".git"),
	})
	if status != http.StatusBadRequest {
		t.Errorf("copy into .git: status %d, want 400", status)
	}
	if _, err := os.Lstat(filepath.Join(repo, ".git", "a.txt")); !os.IsNotExist(err) {
		t.Error("the copy landed inside .git")
	}
}

// TestFSMoveStaysInsideTheProject resolves every path of the batch against the one tree the request named
// before anything is removed or written, so a move never lands half-done, whichever row of the request was
// the one that left the project.
func TestFSMoveStaysInsideTheProject(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-move-escape", map[string]string{"a.txt": "a", "one.txt": "1", "two.txt": "2"})
	outside := t.TempDir()
	testgit.WriteFile(t, outside, "b.txt", "b")
	testgit.WriteFile(t, outside, "ghost.txt", "ghost")

	t.Run("a source outside the project", func(t *testing.T) {
		if status, _ := fsOpsPost(t, s, "move", "fs-ops-move-escape", "", map[string]any{
			"paths": []string{filepath.Join(outside, "b.txt")}, "dest": repo,
		}); status != http.StatusBadRequest {
			t.Errorf("status %d, want 400", status)
		}
		if _, err := os.Stat(filepath.Join(outside, "b.txt")); err != nil {
			t.Errorf("a file outside the project was moved: %v", err)
		}
	})

	t.Run("a destination outside the project", func(t *testing.T) {
		if status, _ := fsOpsPost(t, s, "move", "fs-ops-move-escape", "", map[string]any{
			"paths": []string{filepath.Join(repo, "a.txt")}, "dest": outside,
		}); status != http.StatusBadRequest {
			t.Errorf("status %d, want 400", status)
		}
		if _, err := os.Stat(filepath.Join(repo, "a.txt")); err != nil {
			t.Errorf("the refused request moved the in-project file: %v", err)
		}
	})

	t.Run("one row of a batch outside the project moves nothing", func(t *testing.T) {
		status, _ := fsOpsPost(t, s, "move", "fs-ops-move-escape", "", map[string]any{
			"paths": []string{filepath.Join(repo, "one.txt"), filepath.Join(outside, "ghost.txt"), filepath.Join(repo, "two.txt")},
			"dest":  repo,
		})
		if status != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", status)
		}
		for _, name := range []string{"one.txt", "two.txt"} {
			if _, err := os.Stat(filepath.Join(repo, name)); err != nil {
				t.Errorf("%s moved although the batch was refused: %v", name, err)
			}
		}
	})
}

func TestFSMoveIntoItsOwnFolderChangesNothing(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-move-here", map[string]string{"a.txt": "a"})

	status, res := fsOpsPost(t, s, "move", "fs-ops-move-here", "", map[string]any{
		"paths": []string{filepath.Join(repo, "a.txt")},
		"dest":  repo,
	})
	if status != http.StatusOK || len(res.Done) != 1 || res.Done[0].Renamed {
		t.Fatalf("status %d, done/failed = %+v / %+v", status, res.Done, res.Failed)
	}
	if _, err := os.Stat(filepath.Join(repo, "a.txt")); err != nil {
		t.Errorf("a no-op move lost the file: %v", err)
	}
	if entries, err := os.ReadDir(repo); err != nil || len(entries) != 1 {
		t.Errorf("a no-op move made %v entries: %v", entries, err)
	}
}

// TestFSMoveBetweenCheckoutAndWorktree allows moving a file between the project checkout and the worktree of
// the task the request named, because a request naming a task may touch both.
func TestFSMoveBetweenCheckoutAndWorktree(t *testing.T) {
	s := testServer(t)
	projID := "fs-ops-wt-move"
	repo := fsOpsGitRepo(t, s, projID, map[string]string{"seed.txt": "seed", "notes.md": "notes"})
	taskID := createTestTask(t, s, projID, "cross-tree move")
	worktree, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	status, res := fsOpsPost(t, s, "move", projID, taskID, map[string]any{
		"paths": []string{filepath.Join(repo, "notes.md")},
		"dest":  worktree,
	})
	if status != http.StatusOK || len(res.Done) != 1 {
		t.Fatalf("status %d, done/failed = %+v / %+v", status, res.Done, res.Failed)
	}
	if _, err := os.Stat(filepath.Join(worktree, "notes.md")); err != nil {
		t.Errorf("the file did not arrive in the worktree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "notes.md")); !os.IsNotExist(err) {
		t.Errorf("the checkout still holds the moved file: %v", err)
	}
}

// fsOpsWriteFile writes one file at a path the test chose.
func fsOpsWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestFSMoveRefusesTheProjectCheckoutRoot keeps the checkout on disk: it is inside the jail, so only the
// protection list refuses it, for a move as much as for a delete.
func TestFSMoveRefusesTheProjectCheckoutRoot(t *testing.T) {
	s := testServer(t)
	projID := "fs-ops-move-root"
	repo := fsOpsGitRepo(t, s, projID, map[string]string{"seed.txt": "seed", "keep.txt": "keep"})
	taskID := createTestTask(t, s, projID, "move the root")
	worktree, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}

	for _, route := range []string{"move", "delete"} {
		status, res := fsOpsPost(t, s, route, projID, taskID, map[string]any{
			"paths": []string{repo},
			"dest":  worktree,
		})
		if status != http.StatusOK || len(res.Done) != 0 || len(res.Failed) != 1 {
			t.Fatalf("%s: status %d, done/failed = %+v / %+v", route, status, res.Done, res.Failed)
		}
		if !strings.Contains(res.Failed[0].Reason, "cannot be deleted or moved") {
			t.Errorf("%s: reason = %q, want the protected-directory refusal", route, res.Failed[0].Reason)
		}
	}
	for _, name := range []string{"seed.txt", "keep.txt"} {
		if _, err := os.Stat(filepath.Join(repo, name)); err != nil {
			t.Fatalf("the project folder no longer holds %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err != nil {
		t.Errorf("the checkout is no longer a repository: %v", err)
	}
}

// TestFSDeleteAndMoveRefuseAFolderHoldingAnotherProject asks the project list, not containment: one project
// may be cloned inside another's folder, so containment cannot say whether MIKE owns what is in there.
func TestFSDeleteAndMoveRefuseAFolderHoldingAnotherProject(t *testing.T) {
	s := testServer(t)
	base := t.TempDir()
	outer := filepath.Join(base, "outer")
	inner := filepath.Join(outer, "inner")
	for _, d := range []string{outer, inner} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	fsOpsWriteFile(t, filepath.Join(outer, "mine.txt"), "mine")
	fsOpsWriteFile(t, filepath.Join(inner, "theirs.txt"), "theirs")
	if err := s.store.CreateProject(&types.Project{ID: "fs-ops-outer", Name: "Outer", Path: outer}); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateProject(&types.Project{ID: "fs-ops-inner", Name: "Inner", Path: inner}); err != nil {
		t.Fatal(err)
	}

	status, res := fsOpsPost(t, s, "delete", "fs-ops-outer", "", map[string]any{"paths": []string{inner}})
	if status != http.StatusOK || len(res.Done) != 0 || len(res.Failed) != 1 {
		t.Fatalf("delete: status %d, done/failed = %+v / %+v", status, res.Done, res.Failed)
	}
	if _, err := os.Stat(filepath.Join(inner, "theirs.txt")); err != nil {
		t.Errorf("deleting the outer project's folder destroyed the inner project: %v", err)
	}

	// A different folder, so the move is not the no-op the paste short-circuits into "done".
	movedTo := filepath.Join(outer, "moved-to")
	if err := os.MkdirAll(movedTo, 0o755); err != nil {
		t.Fatal(err)
	}
	status, res = fsOpsPost(t, s, "move", "fs-ops-outer", "", map[string]any{"paths": []string{inner}, "dest": movedTo})
	if status != http.StatusOK || len(res.Done) != 0 || len(res.Failed) != 1 {
		t.Fatalf("move: status %d, done/failed = %+v / %+v", status, res.Done, res.Failed)
	}
	if _, err := os.Stat(filepath.Join(inner, "theirs.txt")); err != nil {
		t.Errorf("moving the outer project's folder destroyed the inner project: %v", err)
	}
}

// TestFSMoveNeedsItsOwnTask refuses a task of another project, which cannot point this request at its
// worktree.
func TestFSMoveNeedsItsOwnTask(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-foreign", map[string]string{"a.txt": "a"})
	fsOpsProject(t, s, "fs-ops-other", map[string]string{"b.txt": "b"})
	foreign := createTestTask(t, s, "fs-ops-other", "not mine")

	status, _ := fsOpsPost(t, s, "move", "fs-ops-foreign", foreign, map[string]any{
		"paths": []string{filepath.Join(repo, "a.txt")},
		"dest":  repo,
	})
	if status == http.StatusOK {
		t.Fatal("a move scoped to a task the project does not own succeeded")
	}
}

// fsOpsWorktree starts a task of `projID`, gives it a worktree, puts `files` in it, and returns the task
// id and the worktree path.
func fsOpsWorktree(t *testing.T, s *Server, projID, prompt string, files map[string]string) (string, string) {
	t.Helper()
	taskID := createTestTask(t, s, projID, prompt)
	worktree, _, err := s.executor.WorktreeMgr().CreateWorktree(projID, taskID, "task/"+taskID, "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	for rel, body := range files {
		fsOpsWriteFile(t, filepath.Join(worktree, rel), body)
	}
	return taskID, worktree
}

// TestFSCopyFromAnotherProject reads the paths from the tree `fromProject` names and writes them into the
// tree of the request.
func TestFSCopyFromAnotherProject(t *testing.T) {
	s := testServer(t)
	src := fsOpsGitRepo(t, s, "fs-ops-cross-src", map[string]string{"a.txt": "a", "pkg/b.txt": "b"})
	dst := fsOpsGitRepo(t, s, "fs-ops-cross-dst", map[string]string{"keep.txt": "k"})

	status, res := fsOpsPost(t, s, "copy", "fs-ops-cross-dst", "", map[string]any{
		"paths":       []string{filepath.Join(src, "a.txt"), filepath.Join(src, "pkg")},
		"dest":        dst,
		"fromProject": "fs-ops-cross-src",
	})
	if status != http.StatusOK || len(res.Done) != 2 || len(res.Failed) != 0 {
		t.Fatalf("status %d, done/failed = %+v / %+v", status, res.Done, res.Failed)
	}
	// The answer names each destination the way the caller named it, in the order it named them.
	for i, to := range []string{filepath.Join(dst, "a.txt"), filepath.Join(dst, "pkg")} {
		if res.Done[i].To != to {
			t.Errorf("done[%d].To = %q, want %q", i, res.Done[i].To, to)
		}
	}
	if got, err := os.ReadFile(filepath.Join(dst, "a.txt")); err != nil || string(got) != "a" {
		t.Errorf("the file did not cross: %q, %v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "pkg", "b.txt")); err != nil || string(got) != "b" {
		t.Errorf("the folder did not cross: %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(src, "a.txt")); err != nil {
		t.Errorf("a copy took from the source project: %v", err)
	}
}

// TestFSCutFromAnotherProject lands a cut across projects in the destination and leaves the source tree
// holding nothing of its own.
func TestFSCutFromAnotherProject(t *testing.T) {
	s := testServer(t)
	src := fsOpsGitRepo(t, s, "fs-ops-cut-src", map[string]string{"pkg/b.txt": "b"})
	dst := fsOpsGitRepo(t, s, "fs-ops-cut-dst", map[string]string{"keep.txt": "k"})

	status, res := fsOpsPost(t, s, "move", "fs-ops-cut-dst", "", map[string]any{
		"paths":       []string{filepath.Join(src, "pkg")},
		"dest":        dst,
		"fromProject": "fs-ops-cut-src",
	})
	if status != http.StatusOK || len(res.Done) != 1 || len(res.Failed) != 0 {
		t.Fatalf("status %d, done/failed = %+v / %+v", status, res.Done, res.Failed)
	}
	if got, err := os.ReadFile(filepath.Join(dst, "pkg", "b.txt")); err != nil || string(got) != "b" {
		t.Errorf("the folder did not arrive: %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(src, "pkg")); !os.IsNotExist(err) {
		t.Errorf("the cut left the source behind: %v", err)
	}
}

// TestFSCopyBetweenTaskWorktrees copies a paste from the Explorer of one task into another, inside one project
// and across two: each side is jailed to the worktree of its own task.
func TestFSCopyBetweenTaskWorktrees(t *testing.T) {
	s := testServer(t)
	fsOpsGitRepo(t, s, "fs-ops-wtsrc", map[string]string{"seed.txt": "seed"})
	fsOpsGitRepo(t, s, "fs-ops-wtdst", map[string]string{"seed.txt": "seed"})

	srcTask, srcWT := fsOpsWorktree(t, s, "fs-ops-wtsrc", "donor", map[string]string{"note.md": "note"})
	dstTask, dstWT := fsOpsWorktree(t, s, "fs-ops-wtdst", "recipient", nil)

	status, res := fsOpsPost(t, s, "copy", "fs-ops-wtdst", dstTask, map[string]any{
		"paths":       []string{filepath.Join(srcWT, "note.md")},
		"dest":        dstWT,
		"fromProject": "fs-ops-wtsrc",
		"fromTask":    srcTask,
	})
	if status != http.StatusOK || len(res.Done) != 1 || len(res.Failed) != 0 {
		t.Fatalf("across projects: status %d, done/failed = %+v / %+v", status, res.Done, res.Failed)
	}
	if _, err := os.Stat(filepath.Join(dstWT, "note.md")); err != nil {
		t.Fatalf("the file did not reach the other project's worktree: %v", err)
	}

	// Inside one project the two worktrees are still two trees, so this is a copy and not a rename.
	fsOpsGitRepo(t, s, "fs-ops-wtsame", map[string]string{"seed.txt": "seed"})
	one, oneWT := fsOpsWorktree(t, s, "fs-ops-wtsame", "donor", map[string]string{"x.txt": "x"})
	two, twoWT := fsOpsWorktree(t, s, "fs-ops-wtsame", "recipient", nil)
	status, res = fsOpsPost(t, s, "copy", "fs-ops-wtsame", two, map[string]any{
		"paths":       []string{filepath.Join(oneWT, "x.txt")},
		"dest":        twoWT,
		"fromProject": "fs-ops-wtsame",
		"fromTask":    one,
	})
	if status != http.StatusOK || len(res.Done) != 1 || len(res.Failed) != 0 {
		t.Fatalf("within a project: status %d, done/failed = %+v / %+v", status, res.Done, res.Failed)
	}
	if _, err := os.Stat(filepath.Join(twoWT, "x.txt")); err != nil {
		t.Errorf("the sibling worktree got nothing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(oneWT, "x.txt")); err != nil {
		t.Errorf("a copy emptied the donor worktree: %v", err)
	}
}

// TestFSCrossPasteCannotReachBeyondEitherJail keeps two jails and never merges them: a source cannot come from
// the checkout of the destination, and a destination cannot be a folder in the source's.
func TestFSCrossPasteCannotReachBeyondEitherJail(t *testing.T) {
	s := testServer(t)
	src := fsOpsGitRepo(t, s, "fs-ops-jail-src", map[string]string{"a.txt": "a"})
	dst := fsOpsGitRepo(t, s, "fs-ops-jail-dst", map[string]string{"b.txt": "b"})

	if status, _ := fsOpsPost(t, s, "copy", "fs-ops-jail-dst", "", map[string]any{
		"paths":       []string{filepath.Join(dst, "b.txt")},
		"dest":        dst,
		"fromProject": "fs-ops-jail-src",
	}); status == http.StatusOK {
		t.Error("a source inside the destination project was accepted")
	}
	if status, _ := fsOpsPost(t, s, "copy", "fs-ops-jail-dst", "", map[string]any{
		"paths":       []string{filepath.Join(src, "a.txt")},
		"dest":        src,
		"fromProject": "fs-ops-jail-src",
	}); status == http.StatusOK {
		t.Error("a destination inside the source project was accepted")
	}
	if _, err := os.Stat(filepath.Join(dst, "a.txt")); !os.IsNotExist(err) {
		t.Errorf("a refused paste still wrote: %v", err)
	}
}

// TestFSSourceTaskNeedsItsOwnProject refuses a source task alone: it names a worktree but not the project
// whose jail reads it, and a scope with no project has no jail.
func TestFSSourceTaskNeedsItsOwnProject(t *testing.T) {
	s := testServer(t)
	src := fsOpsGitRepo(t, s, "fs-ops-src-needs", map[string]string{"a.txt": "a"})
	dst := fsOpsGitRepo(t, s, "fs-ops-dst-needs", map[string]string{"b.txt": "b"})
	srcTask, srcWT := fsOpsWorktree(t, s, "fs-ops-src-needs", "donor", map[string]string{"n.md": "n"})

	if status, _ := fsOpsPost(t, s, "copy", "fs-ops-dst-needs", "", map[string]any{
		"paths":    []string{filepath.Join(srcWT, "n.md")},
		"dest":     dst,
		"fromTask": srcTask,
	}); status != http.StatusBadRequest {
		t.Errorf("fromTask alone: status %d, want 400", status)
	}
	if _, err := os.Stat(filepath.Join(src, "a.txt")); err != nil {
		t.Errorf("the refused request disturbed the source: %v", err)
	}
}

// TestFSSourceTaskMustBelongToItsProject runs the ownership check that a single-tree request runs on the
// source side too.
func TestFSSourceTaskMustBelongToItsProject(t *testing.T) {
	s := testServer(t)
	fsOpsGitRepo(t, s, "fs-ops-own-src", map[string]string{"a.txt": "a"})
	dst := fsOpsGitRepo(t, s, "fs-ops-own-dst", map[string]string{"b.txt": "b"})
	foreignTask, foreignWT := fsOpsWorktree(t, s, "fs-ops-own-dst", "not the donor", map[string]string{"secret.md": "secret"})

	if status, _ := fsOpsPost(t, s, "copy", "fs-ops-own-dst", "", map[string]any{
		"paths":       []string{filepath.Join(foreignWT, "secret.md")},
		"dest":        dst,
		"fromProject": "fs-ops-own-src",
		"fromTask":    foreignTask,
	}); status == http.StatusOK {
		t.Fatal("a source task from another project was honoured")
	}
}

// TestFSDeleteCannotReadFromAnotherProject keeps the two-tree read for the paste: only the paste reads and
// writes two trees.
func TestFSDeleteCannotReadFromAnotherProject(t *testing.T) {
	s := testServer(t)
	src := fsOpsGitRepo(t, s, "fs-ops-del-src", map[string]string{"a.txt": "a"})
	dst := fsOpsGitRepo(t, s, "fs-ops-del-dst", map[string]string{"b.txt": "b"})

	if status, _ := fsOpsPost(t, s, "delete", "fs-ops-del-dst", "", map[string]any{
		"paths":       []string{filepath.Join(dst, "b.txt")},
		"fromProject": "fs-ops-del-src",
	}); status != http.StatusBadRequest {
		t.Errorf("delete with fromProject: status %d, want 400", status)
	}
	if _, err := os.Stat(filepath.Join(dst, "b.txt")); err != nil {
		t.Errorf("the refused delete removed the file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(src, "a.txt")); err != nil {
		t.Errorf("the refused delete reached the other project: %v", err)
	}
}

func TestFSRename(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-rename", map[string]string{"old.txt": "body", "taken.txt": "t"})

	status, newPath := fsRenamePost(t, s, "fs-ops-rename", filepath.Join(repo, "old.txt"), "new.txt")
	if status != http.StatusOK {
		t.Fatalf("rename: %d %s", status, newPath)
	}
	if newPath != filepath.Join(repo, "new.txt") {
		t.Errorf("path = %q", newPath)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "new.txt")); err != nil || string(got) != "body" {
		t.Errorf("renamed content = %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(repo, "old.txt")); !os.IsNotExist(err) {
		t.Errorf("the old name survived: %v", err)
	}

	// A name already taken is refused, not replaced with a generated one.
	status, _ = fsRenamePost(t, s, "fs-ops-rename", filepath.Join(repo, "new.txt"), "taken.txt")
	if status != http.StatusConflict {
		t.Errorf("rename onto a taken name: status %d, want 409", status)
	}
	if _, err := os.Stat(filepath.Join(repo, "new.txt")); err != nil {
		t.Errorf("a refused rename moved the file: %v", err)
	}

	for _, name := range []string{"", ".", "..", "a/b", "sub/../x"} {
		if status, _ := fsRenamePost(t, s, "fs-ops-rename", filepath.Join(repo, "new.txt"), name); status == http.StatusOK {
			t.Errorf("rename to %q succeeded", name)
		}
	}
}

func TestFSRenameStaysInsideTheProject(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-rename-escape", map[string]string{"a.txt": "a", ".git/config": "[core]"})
	outside := t.TempDir()
	testgit.WriteFile(t, outside, "secret.txt", "host secret")
	link := filepath.Join(repo, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}

	if status, _ := fsRenamePost(t, s, "fs-ops-rename-escape", filepath.Join(link, "secret.txt"), "renamed.txt"); status != http.StatusBadRequest {
		t.Errorf("rename through a symlink: status %d, want 400", status)
	}
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Errorf("a rename reached outside the project: %v", err)
	}

	// A path inside .git is refused here even though the project jail would allow it.
	if status, _ := fsRenamePost(t, s, "fs-ops-rename-escape", filepath.Join(repo, ".git", "config"), "c.txt"); status != http.StatusBadRequest {
		t.Errorf("rename of a .git path: status %d, want 400", status)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "config")); err != nil {
		t.Errorf("the refused rename moved the git configuration: %v", err)
	}
}

func TestFSCopyRefusesOversizedFile(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-big", map[string]string{"small.txt": "small"})
	big := filepath.Join(repo, "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(64<<20 + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()

	_, res := fsOpsPost(t, s, "copy", "fs-ops-big", "", map[string]any{
		"paths": []string{big},
		"dest":  repo,
	})
	if len(res.Failed) != 1 || !strings.Contains(res.Failed[0].Reason, "too large") {
		t.Fatalf("failed = %+v, want the size refusal", res.Failed)
	}
	if _, err := os.Lstat(filepath.Join(repo, "big copy.bin")); !os.IsNotExist(err) {
		t.Fatal("an oversized copy was made anyway")
	}
}

func TestFSOpsRequestShape(t *testing.T) {
	s := testServer(t)
	repo := fsOpsProject(t, s, "fs-ops-shape", map[string]string{"a.txt": "a"})
	repoFile := filepath.Join(repo, "a.txt")

	t.Run("an empty batch is refused", func(t *testing.T) {
		if status, _ := fsOpsPost(t, s, "delete", "fs-ops-shape", "", map[string]any{"paths": []string{}}); status != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", status)
		}
	})

	t.Run("a batch larger than the cap is refused", func(t *testing.T) {
		paths := make([]string, 0, maxFSOpsBatch+1)
		for i := 0; i <= maxFSOpsBatch; i++ {
			paths = append(paths, repoFile)
		}
		if status, _ := fsOpsPost(t, s, "delete", "fs-ops-shape", "", map[string]any{"paths": paths}); status != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", status)
		}
		if _, err := os.Stat(repoFile); err != nil {
			t.Errorf("the refused batch removed the file: %v", err)
		}
	})

	t.Run("a paste needs a destination", func(t *testing.T) {
		if status, _ := fsOpsPost(t, s, "copy", "fs-ops-shape", "", map[string]any{"paths": []string{repoFile}}); status != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", status)
		}
	})

	t.Run("a destination that is a file is refused", func(t *testing.T) {
		if status, _ := fsOpsPost(t, s, "copy", "fs-ops-shape", "", map[string]any{
			"paths": []string{repoFile}, "dest": repoFile,
		}); status != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", status)
		}
	})

	t.Run("a file operation without a project is refused", func(t *testing.T) {
		cookie, csrf := loginTestCSRF(t, s)
		req := testRequest(http.MethodPost, "/api/fs/delete", map[string]any{"paths": []string{repoFile}})
		withAuthCSRF(req, cookie, csrf)
		if rr := testResponse(t, s, req); rr.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400: %s", rr.Code, rr.Body.String())
		}
		if _, err := os.Stat(repoFile); err != nil {
			t.Errorf("a request without a project removed a file: %v", err)
		}
	})
}
