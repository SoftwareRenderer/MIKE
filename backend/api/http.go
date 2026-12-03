package api

// Every task-scoped handler opens the same way: the {projectID}/{taskID} pair in the
// path becomes a task, then the worktree directory that task owns. Each step answers its
// own failure.

import (
	"net/http"

	"mike/backend/httputil"
	"mike/backend/types"

	"mike/backend/git"
)

// taskGetter is the store call the shared preambles need.
type taskGetter interface {
	GetTask(projectID, taskID string) (*types.Task, error)
}

func resolveProject(w http.ResponseWriter, r *http.Request, store httputil.ProjectGetter) (*types.Project, bool) {
	return httputil.ResolveProjectID(w, store, r.PathValue("projectID"))
}

// resolveTask returns the task the path names, having answered its failure.
func resolveTask(w http.ResponseWriter, r *http.Request, store taskGetter) (*types.Task, bool) {
	task, err := store.GetTask(r.PathValue("projectID"), r.PathValue("taskID"))
	if err != nil {
		httputil.Fail(w, err, "get task", "task not found")
		return nil, false
	}
	return task, true
}

// requireWorktreeMgr answers 500 when no worktree manager is wired, and returns false.
func requireWorktreeMgr(w http.ResponseWriter, mgr *git.WorktreeManager) bool {
	if mgr == nil {
		httputil.JSONError(w, http.StatusInternalServerError, "worktree manager not available")
		return false
	}
	return true
}

func resolveWorktree(w http.ResponseWriter, r *http.Request, mgr *git.WorktreeManager) (string, bool) {
	if !requireWorktreeMgr(w, mgr) {
		return "", false
	}
	path, err := mgr.WorktreePath(r.PathValue("taskID"))
	if err != nil {
		httputil.Fail(w, err, "resolve worktree", "task worktree not found")
		return "", false
	}
	return path, true
}

// resolveTaskWithWorktree runs both preambles for one path.
func resolveTaskWithWorktree(w http.ResponseWriter, r *http.Request, store taskGetter, mgr *git.WorktreeManager) (*types.Task, bool) {
	task, ok := resolveTask(w, r, store)
	if !ok {
		return nil, false
	}
	if !requireWorktreeMgr(w, mgr) {
		return nil, false
	}
	return task, true
}
