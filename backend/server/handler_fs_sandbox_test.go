package server

import (
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/sandbox"
	"mike/backend/testutil/sandboxcheck"
	"mike/backend/types"
)

// sandboxFSProject creates a project directly in the store and returns it.
func sandboxFSProject(t *testing.T, s *Server, id, name, path string, sandboxEnabled bool) *types.Project {
	t.Helper()
	p := &types.Project{ID: id, Name: name, Path: path, SandboxEnabled: sandboxEnabled}
	if err := s.store.CreateProject(p); err != nil {
		t.Fatalf("create project %s: %v", id, err)
	}
	return p
}

// fsProject loads a project created by sandboxFSProject, the way the fs
// handlers see it — validateFSPath takes the project the handler already
// loaded, not the request.
func fsProject(t *testing.T, s *Server, projectID string) *types.Project {
	t.Helper()
	if projectID == "" {
		return nil // directory-picker flow: no project constraint
	}
	p, err := s.store.GetProject(projectID)
	if err != nil {
		t.Fatalf("get project %s: %v", projectID, err)
	}
	return p
}

// TestValidateFSPathSandboxMountScoping verifies that /home/sandbox/* client
// paths are accepted only as the requesting project's own sandbox mount (and
// only for sandbox-enabled projects), and rejected everywhere else — including
// other mounts and host paths that merely live under /home/sandbox.
func TestValidateFSPathSandboxMountScoping(t *testing.T) {
	s := testServer(t)
	dir := t.TempDir()

	sandboxFSProject(t, s, "sbx", "sbxproj", filepath.Join(dir, "repo-sbx"), true)
	sandboxFSProject(t, s, "plain", "plainproj", filepath.Join(dir, "repo-plain"), false)

	tests := []struct {
		name      string
		projectID string
		path      string
		wantErr   bool
	}{
		// Sandbox-enabled project: own mount is allowed.
		{name: "sandbox own mount file", projectID: "sbx", path: "/home/sandbox/sbxproj/file.txt", wantErr: false},
		{name: "sandbox own mount root", projectID: "sbx", path: "/home/sandbox/sbxproj", wantErr: false},

		// Sandbox-enabled project: any other /home/sandbox path is rejected.
		{name: "sandbox other project mount", projectID: "sbx", path: "/home/sandbox/plainproj/file.txt", wantErr: true},
		{name: "sandbox prefix-lookalike mount", projectID: "sbx", path: "/home/sandbox/sbxproj2/file.txt", wantErr: true},
		{name: "sandbox host tree escape", projectID: "sbx", path: "/home/sandbox/MIKE/go.mod", wantErr: true},

		// Non-sandbox project: /home/sandbox paths are always rejected.
		{name: "non-sandbox own mount name", projectID: "plain", path: "/home/sandbox/plainproj/file.txt", wantErr: true},
		{name: "non-sandbox other path", projectID: "plain", path: "/home/sandbox/anything", wantErr: true},

		// Host paths are unaffected by the sandbox rule.
		{name: "project root file", projectID: "plain", path: filepath.Join(dir, "repo-plain", "a.go"), wantErr: false},
		{name: "relative path not under workspace", projectID: "plain", path: ".worktrees/x", wantErr: true},
		{name: "outside everything", projectID: "plain", path: "/etc/passwd", wantErr: true},

		// Traversal via .. is cleaned away and then rejected.
		{name: "dotdot escape via sandbox prefix", projectID: "sbx", path: "/home/sandbox/../../etc/passwd", wantErr: true},

		// No project: directory-picker flow has no constraint.
		{name: "no project picker path", projectID: "", path: "/etc", wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := s.validateFSPath(fsProject(t, s, tt.projectID), "", tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateFSPath(%q, project=%q) error = %v, wantErr %v", tt.path, tt.projectID, err, tt.wantErr)
			}
		})
	}
}

// TestValidateFSPathWorktreeRoot is the other half of the jail: the worktree of the task the request
// named is allowed, and the workspace directory that holds it is not — a project-scoped request must
// not reach another project's worktrees.
func TestValidateFSPathWorktreeRoot(t *testing.T) {
	s := testServer(t)
	cfg, err := s.configStore.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	plain := sandboxFSProject(t, s, "plain", "plainproj", filepath.Join(dir, "repo-plain"), false)

	own := filepath.Join(cfg.WorkspaceDir, "plain", "task-a")
	if err := os.MkdirAll(own, 0o755); err != nil {
		t.Fatal(err)
	}
	// The named task's own worktree is the point of the extra root.
	if _, err := s.validateFSPath(plain, own, filepath.Join(own, "f.go")); err != nil {
		t.Errorf("the request's own worktree was rejected: %v", err)
	}
	// Another task of the same project, and another project entirely, are not.
	if _, err := s.validateFSPath(plain, own, filepath.Join(cfg.WorkspaceDir, "plain", "task-b", "f.go")); err == nil {
		t.Error("a sibling task worktree was accepted")
	}
	if _, err := s.validateFSPath(plain, own, filepath.Join(cfg.WorkspaceDir, "other", "task-c", "f.go")); err == nil {
		t.Error("another project's task worktree was accepted")
	}
	// Without a task there is no worktree root at all: the project checkout only.
	if _, err := s.validateFSPath(plain, "", filepath.Join(cfg.WorkspaceDir, "plain", "task-a", "f.go")); err == nil {
		t.Error("the workspace dir is still a root when no task was named")
	}
	// The project checkout stays allowed.
	if _, err := s.validateFSPath(plain, own, filepath.Join(dir, "repo-plain", "a.go")); err != nil {
		t.Errorf("the project root was rejected: %v", err)
	}
}

// TestFSForeignTaskIsRejected is the ownership rule: ?project and ?task are separate query
// parameters and must be correlated, or a task of another project aims the whole request — the
// worktree, and for a sandboxed project the container — at someone else's task.
func TestFSForeignTaskIsRejected(t *testing.T) {
	s := testServer(t)
	cookie, csrf := loginTestCSRF(t, s)

	a := sandboxFSProject(t, s, "own", "ownproj", t.TempDir(), false)
	b := sandboxFSProject(t, s, "other", "otherproj", t.TempDir(), false)
	foreign := createTestTask(t, s, b.ID, "a task of the other project")

	// The foreign task id alone reaches nothing, whichever fs endpoint asks.
	for _, target := range []string{
		"/api/fs?" + url.Values{"path": {b.Path}, "project": {a.ID}, "task": {foreign}}.Encode(),
		"/api/fs/read?" + url.Values{"path": {"x.go"}, "project": {a.ID}, "task": {foreign}}.Encode(),
	} {
		req := testRequest(http.MethodGet, target, nil)
		withAuthCSRF(req, cookie, csrf)
		if rr := testResponse(t, s, req); rr.Code == http.StatusOK {
			t.Errorf("%s: a task of another project was honoured (%s)", target, rr.Body.String())
		}
	}

	// mkdir is the one with a side effect: it must not run in the foreign task's tree.
	marker := filepath.Join(s.configStore.WorkspaceDir(), "other", foreign, "pwned")
	req := testRequest(http.MethodPost, "/api/fs/mkdir?"+url.Values{"project": {a.ID}, "task": {foreign}}.Encode(),
		map[string]string{"path": marker})
	withAuthCSRF(req, cookie, csrf)
	if rr := testResponse(t, s, req); rr.Code == http.StatusOK {
		t.Errorf("mkdir accepted a foreign task: %s", rr.Body.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("mkdir created %s under a task of another project", marker)
	}

	// A task parameter with no project to own it is a client error, not a bare browse.
	req = testRequest(http.MethodGet, "/api/fs?"+url.Values{"task": {foreign}}.Encode(), nil)
	withAuthCSRF(req, cookie, csrf)
	if rr := testResponse(t, s, req); rr.Code != http.StatusBadRequest {
		t.Errorf("task without project: got %d, want 400: %s", rr.Code, rr.Body.String())
	}
}

// TestValidateFSPathCraftedProjectName verifies a project name containing
// path separators cannot widen the sandbox-mount allow-set.
func TestValidateFSPathCraftedProjectName(t *testing.T) {
	s := testServer(t)
	dir := t.TempDir()
	evil := sandboxFSProject(t, s, "evil", "a/../../b", filepath.Join(dir, "repo-evil"), true)

	// MountPath cleans, so the mount is /home/b — neither the cleaned path it
	// implies nor a lookalike under the mount root may be accepted.
	if _, err := s.validateFSPath(evil, "", "/home/sandbox/b/x"); err == nil {
		t.Error("crafted project name widened the allow-set: /home/sandbox/b/x was accepted")
	}
	if _, err := s.validateFSPath(evil, "", "/home/sandbox/a/../../b/x"); err == nil {
		// Cleaned to /home/b/x — not under /home/sandbox, so it must fail
		// the project-root/workspace checks.
		t.Error("crafted project name widened the allow-set: dotdot mount path was accepted")
	}
}

// TestFSMkdirProjectScoped verifies that project-scoped mkdir is validated
// while the no-project directory-picker flow is not.
func TestFSMkdirProjectScoped(t *testing.T) {
	s := testServer(t)
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo-plain")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	_ = sandboxFSProject(t, s, "plain", "plainproj", repo, false)

	cookie, csrf := loginTestCSRF(t, s)

	doMkdir := func(projectID, path string) int {
		body := map[string]string{"path": path}
		q := url.Values{}
		if projectID != "" {
			q.Set("project", projectID)
		}
		req := testRequest(http.MethodPost, "/api/fs/mkdir?"+q.Encode(), body)
		withAuthCSRF(req, cookie, csrf)
		rr := testResponse(t, s, req)
		return rr.Code
	}

	// Inside the project (existing parent) → ok.
	if code := doMkdir("plain", filepath.Join(repo, "sub", "newdir")); code != http.StatusOK {
		t.Errorf("in-project mkdir: got %d, want 200", code)
	}
	// Outside the project → rejected (validation runs before the parent check).
	outside := filepath.Join(dir, "outside-mkdir")
	if code := doMkdir("plain", outside); code != http.StatusBadRequest {
		t.Errorf("outside-project mkdir: got %d, want 400", code)
	}
	// No project (picker flow) → still allowed anywhere.
	picker := filepath.Join(dir, "picker-mkdir")
	if code := doMkdir("", picker); code != http.StatusOK {
		t.Errorf("no-project picker mkdir: got %d, want 200", code)
	}
}

// TestValidateFSPathContainerSpellingNamesTheHostFile: the container spelling is a name inside the
// project's container, so what validateFSPath() hands back has to be the host file it stands for, jailed
// like every other path.
func TestValidateFSPathContainerSpellingNamesTheHostFile(t *testing.T) {
	s := testServer(t)
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo-host-form")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	proj := sandboxFSProject(t, s, "hostform", "hostformproj", repo, true)

	wantBase, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.validateFSPath(proj, "", "/home/sandbox/hostformproj/sub/f.go")
	if err != nil {
		t.Fatalf("the project's own container path was refused: %v", err)
	}
	if strings.HasPrefix(got, sandbox.MountRootPath()+string(filepath.Separator)) {
		t.Errorf("validateFSPath returned the container spelling %q; a caller that opens it resolves no symlink", got)
	}
	if want := filepath.Join(wantBase, "sub", "f.go"); got != want {
		t.Errorf("returned %q, want the host file %q", got, want)
	}

	// A request naming a task is about that task's tree, so the spelling lands in its worktree.
	wt := filepath.Join(dir, "task-wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	wtBase, err := filepath.EvalSymlinks(wt)
	if err != nil {
		t.Fatal(err)
	}
	got, err = s.validateFSPath(proj, wt, "/home/sandbox/hostformproj/sub/f.go")
	if err != nil {
		t.Fatalf("the task's container path was refused: %v", err)
	}
	if want := filepath.Join(wtBase, "sub", "f.go"); got != want {
		t.Errorf("with a task worktree returned %q, want %q", got, want)
	}
}

// TestValidateFSPathMountShapedHostPathStillResolvesLinks is the escape: a project whose host path is
// shaped exactly like its own mount made the container spelling and the host path one string, so the
// accepted answer was unresolved and the caller read through a committed link.
func TestValidateFSPathMountShapedHostPathStillResolvesLinks(t *testing.T) {
	s := testServer(t)
	name := "mikeshapelink"
	// The collision is a host path equal to the container mount, so the test aims the mount at its own
	// tree: the product's root sits under a directory this user does not own, and a test must not create
	// it there.
	t.Cleanup(sandbox.SetMountRoot(filepath.Join(t.TempDir(), "mount")))
	root := sandbox.MountPath(name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("build the host path shaped like the mount at %s: %v", root, err)
	}

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("host secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "real.txt"), []byte("inside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	proj := sandboxFSProject(t, s, "shaped", name, root, true)

	// The control: an ordinary file in the project still answers.
	if _, err := s.validateFSPath(proj, "", filepath.Join(root, "real.txt")); err != nil {
		t.Fatalf("an ordinary in-project read was refused: %v", err)
	}

	if got, err := s.validateFSPath(proj, "", filepath.Join(root, "link", "secret.txt")); err == nil {
		t.Errorf("read through a committed symlink was accepted as %q; its bytes are outside the project", got)
	}
	// The same path spelled the container way is the request the browser actually sends. It is the same
	// string here — which is the collision — so a fix that answers only one spelling shows up here.
	if got, err := s.validateFSPath(proj, "", filepath.Join(sandbox.MountPath(name), "link", "secret.txt")); err == nil {
		t.Errorf("the container spelling read through a committed symlink and was accepted as %q", got)
	}
}

// TestFSSandboxPathRoundTripsThroughSymlinkedProjectPath: a project registered through a symlink puts
// the jail's resolved answer and the caller's root in different trees, and the container path built from
// them still has to name the directory that was asked for.
func TestFSSandboxPathRoundTripsThroughSymlinkedProjectPath(t *testing.T) {
	s := testServer(t)
	realDir := t.TempDir()
	linkDir := t.TempDir()
	linked := filepath.Join(linkDir, "repo")
	if err := os.Symlink(realDir, linked); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(realDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	proj := sandboxFSProject(t, s, "rt", "rtproj", linked, true)
	spelling := filepath.Join(sandbox.MountPath("rtproj"), "sub", "f.go")

	host, err := s.validateFSPath(proj, "", spelling)
	if err != nil {
		t.Fatalf("the project's own container path was refused: %v", err)
	}
	back, ok := fsSandboxPath(proj.Path, proj, host)
	if !ok || back != spelling {
		t.Errorf("round trip of the jail's answer %q = (%q, %v), want the directory asked for (%q, true)",
			host, back, ok, spelling)
	}

	// A task worktree under the linked tree gives the same answer, rooted on the worktree.
	wt := filepath.Join(linked, "wt")
	if err := os.MkdirAll(filepath.Join(realDir, "wt"), 0o755); err != nil {
		t.Fatal(err)
	}
	host, err = s.validateFSPath(proj, wt, spelling)
	if err != nil {
		t.Fatalf("the task's container path was refused: %v", err)
	}
	back, ok = fsSandboxPath(wt, proj, host)
	if !ok || back != spelling {
		t.Errorf("task worktree round trip of %q = (%q, %v), want (%q, true)", host, back, ok, spelling)
	}

	// A file of the checkout named by a request that also named a task has no place in that container,
	// which mounts only the worktree: no container path, not a ".."-stepping one beside the mount.
	if got, ok := fsSandboxPath(filepath.Join(realDir, "wt"), proj, filepath.Join(realDir, "sub", "f.go")); ok {
		t.Errorf("a checkout file was given the container path %q inside a container that cannot see it", got)
	}
}

// TestFSRoutesOfASandboxedProjectActOnTheHostBytes: a sandboxed project's worktree is a host directory
// the container bind-mounts, so the paste and the folder download read and write it with the server's own
// privileges, from a tree the task controls.
func TestFSRoutesOfASandboxedProjectActOnTheHostBytes(t *testing.T) {
	s := testServer(t)
	sandboxcheck.RequireAvailable(t, s.sandboxMgr)
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "notes.txt"), []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sandboxFSProject(t, s, "sb-hostpath", "sbhost", repo, true)
	mount := sandbox.MountPath("sbhost")

	// The browser sends the container spelling; the bytes it moves are the host's.
	status, res := fsOpsPost(t, s, "copy", "sb-hostpath", "", map[string]any{
		"paths": []string{mount + "/src/notes.txt"},
		"dest":  mount + "/src",
	})
	if status != http.StatusOK || len(res.Done) != 1 {
		t.Fatalf("paste of a sandboxed project's own file: status %d, done %+v", status, res.Done)
	}
	if copied, err := os.ReadFile(filepath.Join(repo, "src", "notes copy.txt")); err != nil || string(copied) != "notes\n" {
		t.Errorf("the paste did not move the host bytes the container spelling names: %q, %v", copied, err)
	}

	rr := downloadAsk(t, s, "sb-hostpath", "", mount+"/src")
	if rr.Code != http.StatusOK {
		t.Fatalf("download of a sandboxed project's folder: %d %s", rr.Code, rr.Body.String())
	}
	if got := unpackArchive(t, rr.Body)["src/notes.txt"]; got != "notes\n" {
		t.Errorf("the archive's src/notes.txt = %q, want the host file's bytes", got)
	}
}

// TestFSListingOfASandboxedProjectReadsHostBytesWithNoContainer: a sandboxed listing reads the host
// directory the container bind-mounts and answers in the container spelling, and starts no container —
// a paused task must stay paused when someone opens its files.
func TestFSListingOfASandboxedProjectReadsHostBytesWithNoContainer(t *testing.T) {
	s := testServer(t)
	sandboxcheck.RequireAvailable(t, s.sandboxMgr)
	repo := t.TempDir()
	for _, d := range []string{"src/sub", "build"} {
		if err := os.MkdirAll(filepath.Join(repo, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"src/notes.txt":     "notes\n",
		"src/sub/deep.txt":  "deep\n",
		"plain.txt":         "plain\n",
		".gitignore":        "build/\n",
		"build/generated.c": "generated\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	// A linked directory inside the tree is browsable; one outside it is not.
	outside := t.TempDir()
	if err := os.Symlink(filepath.Join(repo, "src", "sub"), filepath.Join(repo, "link-in")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "link-out")); err != nil {
		t.Fatal(err)
	}

	sandboxFSProject(t, s, "sb-listing", "sblisting", repo, true)
	mount := sandbox.MountPath("sblisting")

	path, isRepo, entries := fsListingBody(t, s, "sb-listing", mount)
	if path != mount {
		t.Errorf("the listing answered %q, want the container spelling %q", path, mount)
	}
	if !isRepo {
		t.Error("a sandboxed project's own repository did not answer isGitRepo")
	}
	rows := map[string]fsEntry{}
	for _, e := range entries {
		rows[e.Name] = e
	}
	if _, ok := rows[".git"]; ok {
		t.Error("the listing offered a .git row")
	}
	if _, ok := rows[".."]; ok {
		t.Error("the mount root offered a parent row")
	}
	for name, want := range map[string]bool{"src": true, "link-in": true, "link-out": false, "plain.txt": false} {
		row, ok := rows[name]
		if !ok {
			t.Errorf("no row for %q", name)
			continue
		}
		if row.IsDir != want {
			t.Errorf("%q isDir = %v, want %v", name, row.IsDir, want)
		}
		if wantPath := filepath.Join(mount, name); row.Path != wantPath {
			t.Errorf("%q path = %q, want the container spelling %q", name, row.Path, wantPath)
		}
	}
	if !rows["build"].Ignored {
		t.Error("build/ is in .gitignore and was not marked ignored")
	}
	if s.sandboxMgr.ContainerIsRunning(sandbox.ProjectKey("sb-listing")) {
		t.Error("listing a sandboxed project's folder started its container")
	}

	// A row below the root offers the parent the browser came from, in the same spelling.
	_, _, sub := fsListingBody(t, s, "sb-listing", filepath.Join(mount, "src"))
	var parent *fsEntry
	for i, e := range sub {
		if e.Name == ".." {
			parent = &sub[i]
		}
	}
	if parent == nil {
		t.Fatal("a folder below the mount offered no parent row")
	}
	if parent.Path != mount {
		t.Errorf("the parent row is %q, want %q", parent.Path, mount)
	}
}

// TestFSMkdirOfASandboxedProjectMakesTheHostDirectory: a sandboxed mkdir writes the host directory the
// container spelling names, and the jail still refuses one outside the tree.
func TestFSMkdirOfASandboxedProjectMakesTheHostDirectory(t *testing.T) {
	s := testServer(t)
	sandboxcheck.RequireAvailable(t, s.sandboxMgr)
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	sandboxFSProject(t, s, "sb-mkdir", "sbmk", repo, true)
	mount := sandbox.MountPath("sbmk")

	cookie, csrf := loginTestCSRF(t, s)
	post := func(path string) int {
		req := testRequest(http.MethodPost, "/api/fs/mkdir?project=sb-mkdir", map[string]string{"path": path})
		withAuthCSRF(req, cookie, csrf)
		return testResponse(t, s, req).Code
	}
	if code := post(filepath.Join(mount, "src", "newdir")); code != http.StatusOK {
		t.Fatalf("mkdir in a sandboxed project: got %d, want 200", code)
	}
	if info, err := os.Stat(filepath.Join(repo, "src", "newdir")); err != nil || !info.IsDir() {
		t.Errorf("the host directory the container spelling names is missing: %v", err)
	}
	if code := post(filepath.Join(filepath.Dir(repo), "elsewhere")); code != http.StatusBadRequest {
		t.Errorf("mkdir outside the project: got %d, want 400", code)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(repo), "elsewhere")); err == nil {
		t.Error("a refused mkdir still made the directory")
	}
	if s.sandboxMgr.ContainerIsRunning(sandbox.ProjectKey("sb-mkdir")) {
		t.Error("creating a folder started the container")
	}
}

// TestFSCrossProjectPasteUsesEachSidesOwnMount: each side is translated by the project of the scope it was
// resolved against, so a source path wearing the destination's mount names no file.
func TestFSCrossProjectPasteUsesEachSidesOwnMount(t *testing.T) {
	s := testServer(t)
	sandboxcheck.RequireAvailable(t, s.sandboxMgr)
	srcRepo, dstRepo := t.TempDir(), t.TempDir()
	fsOpsWriteFile(t, filepath.Join(srcRepo, "note.md"), "note\n")
	fsOpsWriteFile(t, filepath.Join(dstRepo, "here.txt"), "here\n")
	sandboxFSProject(t, s, "sb-cross-src", "sbsrc", srcRepo, true)
	sandboxFSProject(t, s, "sb-cross-dst", "sbdst", dstRepo, true)

	status, res := fsOpsPost(t, s, "copy", "sb-cross-dst", "", map[string]any{
		"paths":       []string{sandbox.MountPath("sbsrc") + "/note.md"},
		"dest":        sandbox.MountPath("sbdst"),
		"fromProject": "sb-cross-src",
	})
	if status != http.StatusOK || len(res.Done) != 1 {
		t.Fatalf("paste between two sandboxed projects: status %d, done %+v", status, res.Done)
	}
	// The answer keeps the caller's spelling: a sandboxed browser is never handed a host path.
	if want := sandbox.MountPath("sbdst") + "/note.md"; res.Done[0].To != want {
		t.Errorf("to = %q, want %q", res.Done[0].To, want)
	}
	if got, err := os.ReadFile(filepath.Join(dstRepo, "note.md")); err != nil || string(got) != "note\n" {
		t.Errorf("the host bytes did not cross: %q, %v", got, err)
	}

	if status, _ := fsOpsPost(t, s, "copy", "sb-cross-dst", "", map[string]any{
		"paths":       []string{sandbox.MountPath("sbdst") + "/here.txt"},
		"dest":        sandbox.MountPath("sbdst"),
		"fromProject": "sb-cross-src",
	}); status == http.StatusOK {
		t.Error("a source path wearing the destination's mount was read out of the source project")
	}
}
