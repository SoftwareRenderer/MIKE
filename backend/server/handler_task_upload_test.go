package server

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// taskUploadProject seeds an unsandboxed project whose directory is a real git repository, one task, and
// that task's worktree — the directory an upload lands in, and the one whose git state is part of the claim.
func taskUploadProject(t *testing.T, id string) (*Server, string) {
	t.Helper()
	s := testServer(t)
	t.Setenv("TMPDIR", t.TempDir())

	repo := t.TempDir()
	sandboxFSProject(t, s, id, "Uploads "+id, repo, false)
	testgit.Git(t, repo, "init")
	testgit.Git(t, repo, "config", "user.email", "test@test.com")
	testgit.Git(t, repo, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# up\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testgit.Git(t, repo, "add", "README.md")
	testgit.Git(t, repo, "commit", "-m", "Initial")

	now := time.Now().UTC()
	// The branch is set because the deletion path takes the worktree only when the row names a branch.
	if err := s.store.CreateTask(&types.Task{
		ID: "t1", ProjectID: id, Title: "t1", Prompt: "prompt", Status: types.StatusBacklog,
		Branch: "task/t1", ExecutionState: types.ExecStateIdle, CurrentThreadID: "main", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := s.store.CreateThread(&types.TaskThread{ID: "main", TaskID: "t1", Name: "Main", CreatedAt: now}); err != nil {
		t.Fatalf("create thread: %v", err)
	}

	wtPath, _, err := s.executor.WorktreeMgr().CreateWorktree(id, "t1", "task/t1", "HEAD")
	if err != nil {
		t.Fatalf("create worktree: %v", err)
	}
	return s, wtPath
}

// postTaskUpload sends one "file" part; nil content leaves the part out entirely.
func postTaskUpload(t *testing.T, s *Server, projectID, taskID, filename string, content []byte, uploadID ...string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	if content != nil {
		part, err := w.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if len(uploadID) > 0 {
		if err := w.WriteField("upload_id", uploadID[0]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projectID+"/tasks/"+taskID+"/uploads", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return testResponseAuth(t, s, req)
}

func TestTaskUploadAnswersThePathItWrote(t *testing.T) {
	s, wtPath := taskUploadProject(t, "up-basic")

	rr := postTaskUpload(t, s, "up-basic", "t1", "report.pdf", []byte("%PDF-1.7\x00\xff"))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rr.Code, rr.Body.String())
	}
	got := mustJSON[map[string]string](t, rr.Body)
	path := got["path"]
	if path == "" {
		t.Fatalf("no path in the response: %s", rr.Body.String())
	}
	if want := filepath.Join(wtPath, ".mike-uploads", "report.pdf"); path != want {
		t.Errorf("path = %q, want the task's own worktree: %q", path, want)
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the path in the response holds nothing readable: %v", err)
	}
	if string(written) != "%PDF-1.7\x00\xff" {
		t.Errorf("bytes changed on the way through the form: %q", written)
	}
	// The upload is git's to discard if it shows in the task's status, so it does not.
	if out := strings.TrimSpace(testgit.GitOutput(t, wtPath, "status", "--porcelain")); out != "" {
		t.Errorf("the upload shows in the task's git status:\n%s", out)
	}
}

func TestTaskUploadRefusesAnOversizedDeferredUploadID(t *testing.T) {
	s, _ := taskUploadProject(t, "up-deferred-id")
	rr := postTaskUpload(t, s, "up-deferred-id", "t1", "report.pdf", []byte("first"), strings.Repeat("x", 257))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
}

func TestTaskUploadReusesADeferredUploadID(t *testing.T) {
	s, wtPath := taskUploadProject(t, "up-deferred")

	first := postTaskUpload(t, s, "up-deferred", "t1", "report.pdf", []byte("first"), "create-1:file-1")
	if first.Code != http.StatusOK {
		t.Fatalf("first upload = %d: %s", first.Code, first.Body.String())
	}
	second := postTaskUpload(t, s, "up-deferred", "t1", "report.pdf", []byte("first"), "create-1:file-1")
	if second.Code != http.StatusOK {
		t.Fatalf("retry upload = %d: %s", second.Code, second.Body.String())
	}
	firstPath := mustJSON[map[string]string](t, first.Body)["path"]
	secondPath := mustJSON[map[string]string](t, second.Body)["path"]
	if firstPath != secondPath {
		t.Fatalf("retry path = %q, want %q", secondPath, firstPath)
	}
	entries, err := os.ReadDir(filepath.Join(wtPath, ".mike-uploads"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("retry left %d uploads, want one", len(entries))
	}
}

// TestTaskUploadRefusesATaskWithNoWorktree refuses a task with no worktree: the worktree is where the file
// lands, and preparing an environment is not a side effect of this call.
func TestTaskUploadRefusesATaskWithNoWorktree(t *testing.T) {
	s, wtPath := taskUploadProject(t, "up-noworktree")
	if err := os.RemoveAll(wtPath); err != nil {
		t.Fatal(err)
	}

	rr := postTaskUpload(t, s, "up-noworktree", "t1", "report.pdf", []byte("x"))
	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), "start the task") {
		t.Errorf("refusal %q does not say what to do about it", rr.Body.String())
	}
}

func TestTaskUploadRefusesRequestsWithoutAFileOrWithoutATask(t *testing.T) {
	s, _ := taskUploadProject(t, "up-refuse")

	if rr := postTaskUpload(t, s, "up-refuse", "t1", "", nil); rr.Code != http.StatusBadRequest {
		t.Errorf("no file part: status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	// Go's multipart reader strips directories off a filename, so `../x` arrives as `x`; the
	// one-segment rule is held at the executor, and a long name is the case here.
	if rr := postTaskUpload(t, s, "up-refuse", "t1", strings.Repeat("x", 300)+".txt", []byte("x")); rr.Code != http.StatusBadRequest {
		t.Errorf("name over the filesystem's limit: status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	if rr := postTaskUpload(t, s, "up-refuse", "no-such-task", "note.txt", []byte("x")); rr.Code != http.StatusNotFound {
		t.Errorf("unknown task: status = %d, want 404: %s", rr.Code, rr.Body.String())
	}
}

// TestUploadRefusesNotAFormAs400AndKeeps413ForSize gives the two refusals of the one helper both upload
// routes read their body through two different answers: a body over the cap is a size problem, and a body
// that is not a multipart form at all is the request of the caller.
func TestUploadRefusesNotAFormAs400AndKeeps413ForSize(t *testing.T) {
	s, _ := taskUploadProject(t, "up-shape")

	notAForm := func(path string) *http.Request {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("not a multipart body"))
		req.Header.Set("Content-Type", "text/plain")
		return req
	}
	if rr := testResponseAuth(t, s, notAForm("/api/projects/up-shape/tasks/t1/uploads")); rr.Code != http.StatusBadRequest {
		t.Errorf("task upload, body not a form: status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	if rr := testResponseAuth(t, s, notAForm("/api/fs/upload?project=up-shape")); rr.Code != http.StatusBadRequest {
		t.Errorf("fs upload, body not a form: status = %d, want 400: %s", rr.Code, rr.Body.String())
	}
	// The sentence is the proof the request reached the body reader rather than being refused by a
	// middleware on the way to it.
	if rr := testResponseAuth(t, s, notAForm("/api/projects/up-shape/tasks/t1/uploads")); !strings.Contains(rr.Body.String(), "multipart form") {
		t.Errorf("refusal %q did not come from the body reader", rr.Body.String())
	}

	oversize := bytes.Repeat([]byte("x"), int(fileLimit(s)+1))
	if rr := postTaskUpload(t, s, "up-shape", "t1", "big.bin", oversize); rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("task upload over the cap: status = %d, want 413: %s", rr.Code, rr.Body.String())
	} else if !strings.Contains(rr.Body.String(), "MB") {
		// A refusal that leaves the size out is a size problem the user cannot act on.
		t.Errorf("refusal %q does not name the limit the user is over", rr.Body.String())
	}
}

// TestUploadedFilesLiveAndDieWithTheirTask deletes an upload with its task and with nothing else. Every other
// transition that stops the executor or the sandbox leaves the file where the message says it is, including
// the sandbox stop, and the deletion of the task takes the worktree that holds them.
func TestUploadedFilesLiveAndDieWithTheirTask(t *testing.T) {
	s, wtPath := taskUploadProject(t, "up-keep")

	rr := postTaskUpload(t, s, "up-keep", "t1", "report.pdf", []byte("%PDF"))
	if rr.Code != http.StatusOK {
		t.Fatalf("upload = %d: %s", rr.Code, rr.Body.String())
	}
	upload := filepath.Join(wtPath, ".mike-uploads", "report.pdf")
	if _, err := os.Stat(upload); err != nil {
		t.Fatalf("the upload did not land: %v", err)
	}

	keep := func(what string) {
		t.Helper()
		if _, err := os.Stat(upload); err != nil {
			t.Errorf("%s deleted the task's upload: %v", what, err)
		}
	}

	s.executor.StopTask("t1")
	keep("stopping the task")

	s.executor.StopSandbox("t1")
	keep("stopping the task's sandbox")

	rr = testResponseAuth(t, s, testRequest(http.MethodPut, "/api/projects/up-keep/tasks/t1", map[string]any{"operating_mode": "plan"}))
	if rr.Code != http.StatusOK {
		t.Fatalf("mode change = %d: %s", rr.Code, rr.Body.String())
	}
	keep("changing the mount mode")

	rr = testResponseAuth(t, s, testRequest(http.MethodDelete, "/api/projects/up-keep/tasks/t1", nil))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("delete task = %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(upload); !os.IsNotExist(err) {
		t.Errorf("the deleted task's upload survived: %v", err)
	}
	if _, err := os.Stat(wtPath); !os.IsNotExist(err) {
		t.Errorf("the worktree that holds the uploads survived: %v", err)
	}
}
