package server

import (
	"errors"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"mike/backend/fsutil"
	"mike/backend/httputil"
	"mike/pkg/logging"
)

// Every path is checked against the jail of the tree it belongs to before any of them is touched, so a
// refused request moves nothing: the sources against `fromProject`/`fromTask`, the destination against
// `project`/`task`. The two root lists are never merged. A failure while running is reported for that one
// item and the rest go ahead.
//
// These work on the host filesystem even for a sandboxed project, because that is where the bind mount's
// bytes are. `fsScopeTarget()` converts a container path by its own scope's project.

// maxFSOpsBatch is the most paths one request may carry.
const maxFSOpsBatch = 100

// fsOpsRequest is the body of the three batch operations; `dest` is absent for the delete.
type fsOpsRequest struct {
	Paths []string `json:"paths"`
	Dest  string   `json:"dest"`
	// FromProject and FromTask name the tree the paths are read from, when that is not the tree being
	// written into. Absent means the request's own project and task.
	FromProject string `json:"fromProject,omitempty"`
	FromTask    string `json:"fromTask,omitempty"`
}

// fsOpsItem is one path of the answer, named the way the caller named it, so a caller browsing a
// sandboxed project never gets a host path back. The browser's copy of these keys is FsOpsItem in
// frontend/src/lib/api/fs-ops.ts.
type fsOpsItem struct {
	From    string `json:"from"`
	To      string `json:"to,omitempty"`
	Renamed bool   `json:"renamed,omitzero"`
	Reason  string `json:"reason,omitempty"`
}

// fsOpsResponse is a finished batch. Both lists are always sent, even when empty.
type fsOpsResponse struct {
	Done   []fsOpsItem `json:"done"`
	Failed []fsOpsItem `json:"failed"`
}

// addDone records one item that landed. to is where it ended up, and empty for an operation with no
// destination — a delete, or a move into the folder the path already sits in.
func (r *fsOpsResponse) addDone(from, to string) {
	r.Done = append(r.Done, fsOpsItem{From: from, To: to})
}

// addRenamed records an item that landed in to under a name the destination folder chose, because the
// asked name was taken there.
func (r *fsOpsResponse) addRenamed(from, to string) {
	r.Done = append(r.Done, fsOpsItem{From: from, To: to, Renamed: true})
}

func (r *fsOpsResponse) addFailure(from, op string, err error) {
	r.Failed = append(r.Failed, fsOpsItem{From: from, Reason: fsOpsReason(op, err)})
}

// fsOpsReason is the message beside one failed item. The fsutil errors are already words for a
// person and name no path; anything else is logged and answered with a general sentence.
func fsOpsReason(op string, err error) string {
	switch {
	case errors.Is(err, fsutil.ErrGitPath),
		errors.Is(err, fsutil.ErrProtectedPath),
		errors.Is(err, fsutil.ErrCopyIntoItself),
		errors.Is(err, fsutil.ErrCopyTooLarge):
		return err.Error()
	case errors.Is(err, os.ErrNotExist):
		return "it no longer exists"
	default:
		logging.For(logging.HTTP).Errorf("fs %s failed: %v", op, err)
		return "the server could not do it"
	}
}

type fsOpsPath struct {
	asked  string
	target fsTarget
}

type fsOpsBatch struct {
	paths []fsOpsPath
	dest  fsOpsPath
	// protected is fsDeletionProtections for both scopes.
	protected []string
	// sameTree is whether the sources and the destination are one tree; only then may a move rename.
	sameTree bool
}

// scopesAreOne is whether two scopes name the same tree — the only case where os.Rename is an honest move.
func scopesAreOne(a, b fsScope) bool {
	return a.project != nil && b.project != nil && a.project.ID == b.project.ID && a.worktreePath == b.worktreePath
}

// fsSourceScope is the tree a batch reads from; with neither field set it is the tree it writes into. A
// task without a project is refused: a scope with no project has no jail.
func (s *Server) fsSourceScope(w http.ResponseWriter, req fsOpsRequest, into fsScope) (fsScope, bool) {
	if req.FromProject == "" && req.FromTask == "" {
		return into, true
	}
	if req.FromProject == "" {
		JSONError(w, http.StatusBadRequest, "fromTask requires fromProject")
		return fsScope{}, false
	}
	project, err := s.store.Project(req.FromProject)
	if err != nil {
		JSONError(w, http.StatusBadRequest, "project not found")
		return fsScope{}, false
	}
	return s.fsScopeForTask(w, project, req.FromTask)
}

// decodeFSOpsDeleteBatch decodes a delete: paths alone, read from and written into the request's own tree.
func (s *Server) decodeFSOpsDeleteBatch(w http.ResponseWriter, r *http.Request) (fsOpsBatch, bool) {
	return s.decodeFSOpsBatch(w, r, false, false)
}

// decodeFSOpsPasteBatch decodes a copy or a move: a destination is required, and the paths may come from
// another tree.
func (s *Server) decodeFSOpsPasteBatch(w http.ResponseWriter, r *http.Request) (fsOpsBatch, bool) {
	return s.decodeFSOpsBatch(w, r, true, true)
}

// decodeFSOpsBatch decodes a batch and resolves every path against its own scope's jail before any of them
// is touched. The two flags say what the endpoint's own verb requires of the body; the named entry points
// above are the only ones that pick them.
func (s *Server) decodeFSOpsBatch(w http.ResponseWriter, r *http.Request, needDest, allowFrom bool) (fsOpsBatch, bool) {
	var req fsOpsRequest
	if !httputil.DecodeJSON(w, r, &req) {
		return fsOpsBatch{}, false
	}
	if len(req.Paths) == 0 {
		JSONError(w, http.StatusBadRequest, "paths is required")
		return fsOpsBatch{}, false
	}
	if len(req.Paths) > maxFSOpsBatch {
		JSONError(w, http.StatusBadRequest, "too many paths (max "+strconv.Itoa(maxFSOpsBatch)+")")
		return fsOpsBatch{}, false
	}
	if needDest && req.Dest == "" {
		JSONError(w, http.StatusBadRequest, "dest is required")
		return fsOpsBatch{}, false
	}
	project, ok := s.requiredProject(w, r)
	if !ok {
		return fsOpsBatch{}, false
	}
	destScope, ok := s.fsRequestScope(w, r, project)
	if !ok {
		return fsOpsBatch{}, false
	}
	srcScope := destScope
	if allowFrom {
		if srcScope, ok = s.fsSourceScope(w, req, destScope); !ok {
			return fsOpsBatch{}, false
		}
	} else if req.FromProject != "" || req.FromTask != "" {
		// Only the paste reads and writes two trees.
		JSONError(w, http.StatusBadRequest, "this operation reads and writes one tree")
		return fsOpsBatch{}, false
	}

	batch := fsOpsBatch{
		sameTree:  scopesAreOne(srcScope, destScope),
		protected: s.fsDeletionProtections(srcScope.roots, destScope.roots),
	}
	for _, p := range req.Paths {
		target, err := s.fsScopeTarget(srcScope, p)
		if err != nil {
			JSONError(w, http.StatusBadRequest, err.Error())
			return fsOpsBatch{}, false
		}
		batch.paths = append(batch.paths, fsOpsPath{asked: p, target: target})
	}
	if !needDest {
		return batch, true
	}
	dest, err := s.fsScopeTarget(destScope, req.Dest)
	if err != nil {
		JSONError(w, http.StatusBadRequest, err.Error())
		return fsOpsBatch{}, false
	}
	if !requireNoGitSegment(w, dest) {
		return fsOpsBatch{}, false
	}
	info, err := os.Stat(dest.path)
	if err != nil {
		if os.IsNotExist(err) {
			JSONError(w, http.StatusNotFound, "destination folder no longer exists")
			return fsOpsBatch{}, false
		}
		Fault(w, "stat destination folder", err)
		return fsOpsBatch{}, false
	}
	if !info.IsDir() {
		JSONError(w, http.StatusBadRequest, "destination is not a folder")
		return fsOpsBatch{}, false
	}
	batch.dest = fsOpsPath{asked: req.Dest, target: dest}
	return batch, true
}

// handleFSDelete removes every path it is given, a folder together with everything under it.
func (s *Server) handleFSDelete(w http.ResponseWriter, r *http.Request) {
	batch, ok := s.decodeFSOpsDeleteBatch(w, r)
	if !ok {
		return
	}
	res := fsOpsResponse{Done: []fsOpsItem{}, Failed: []fsOpsItem{}}
	for _, p := range batch.paths {
		if err := gitSegmentRefusal(p.target.path); err != nil {
			res.addFailure(p.asked, "delete", err)
			continue
		}
		// A project's checkout and a task's worktree are directories this server made and removes
		// elsewhere.
		if err := fsutil.RemoveTree(p.target.path, batch.protected); err != nil {
			res.addFailure(p.asked, "delete", err)
			continue
		}
		res.addDone(p.asked, "")
	}
	JSONResponse(w, http.StatusOK, res)
}

// pasteMode is which half of the paste a request asked for.
type pasteMode int

const (
	pasteCopy pasteMode = iota // the sources stay where they are
	pasteMove                  // the destination takes them away
)

// handleFSCopyPaths copies every path it is given into the destination folder.
func (s *Server) handleFSCopyPaths(w http.ResponseWriter, r *http.Request) {
	s.fsOpsPaste(w, r, pasteCopy)
}

// handleFSMovePaths moves every path it is given into the destination folder.
func (s *Server) handleFSMovePaths(w http.ResponseWriter, r *http.Request) {
	s.fsOpsPaste(w, r, pasteMove)
}

// fsOpsPaste is the paste. A name the destination already has is neither an error nor an overwrite:
// the item lands as `name copy`, `name copy2`, … and the answer says which.
func (s *Server) fsOpsPaste(w http.ResponseWriter, r *http.Request, mode pasteMode) {
	batch, ok := s.decodeFSOpsPasteBatch(w, r)
	if !ok {
		return
	}
	op, run := "copy", fsutil.CopyTree
	if mode == pasteMove {
		op = "move"
		if batch.sameTree {
			run = func(src, dst string) error { return fsutil.MovePath(src, dst, batch.protected) }
		} else {
			run = func(src, dst string) error { return fsutil.MoveAcrossTrees(src, dst, batch.protected) }
		}
	}
	res := fsOpsResponse{Done: []fsOpsItem{}, Failed: []fsOpsItem{}}
	for _, p := range batch.paths {
		if err := gitSegmentRefusal(p.target.path); err != nil {
			res.addFailure(p.asked, op, err)
			continue
		}
		// Moving a file into the folder it is already in does nothing. Copying it there makes a
		// duplicate, so only the move stops here.
		if mode == pasteMove && filepath.Dir(p.target.path) == batch.dest.target.path {
			res.addDone(p.asked, "")
			continue
		}
		finalName, renamed, err := fsutil.UniqueName(batch.dest.target.path, filepath.Base(p.target.path))
		if err != nil {
			res.addFailure(p.asked, op, err)
			continue
		}
		if err := run(p.target.path, filepath.Join(batch.dest.target.path, finalName)); err != nil {
			res.addFailure(p.asked, op, err)
			continue
		}
		placed := path.Join(batch.dest.asked, finalName)
		if renamed {
			res.addRenamed(p.asked, placed)
		} else {
			res.addDone(p.asked, placed)
		}
	}
	JSONResponse(w, http.StatusOK, res)
}

// handleFSRenamePath gives one path a new name in its own folder. A name that is taken there is
// refused rather than changed, because the person typing it chose it.
func (s *Server) handleFSRenamePath(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if !httputil.DecodeJSON(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if req.Path == "" || name == "" {
		JSONError(w, http.StatusBadRequest, "path and name are required")
		return
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		JSONError(w, http.StatusBadRequest, "invalid name")
		return
	}
	project, ok := s.requiredProject(w, r)
	if !ok {
		return
	}
	scope, ok := s.fsRequestScope(w, r, project)
	if !ok {
		return
	}
	target, err := s.fsScopeTarget(scope, req.Path)
	if err != nil {
		JSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !requireNoGitSegment(w, target) {
		return
	}
	dir := filepath.Dir(target.path)
	if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
		JSONError(w, http.StatusConflict, "that name is already taken in this folder")
		return
	}
	if err := fsutil.MovePath(target.path, filepath.Join(dir, name), s.fsDeletionProtections(scope.roots)); err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			JSONError(w, http.StatusNotFound, "file not found")
		case errors.Is(err, os.ErrExist):
			JSONError(w, http.StatusConflict, "that name is already taken in this folder")
		default:
			Fault(w, "rename", err)
		}
		return
	}
	JSONResponse(w, http.StatusOK, map[string]string{"path": path.Join(path.Dir(req.Path), name)})
}
