package api

import (
	"net/http"

	"mike/backend/config"
	"mike/backend/httputil"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/types"
)

// BoardHandler answers the board route.
type BoardHandler struct {
	store       *store.Store
	configStore *config.ConfigStore
	sandboxMgr  sandboxOps
}

// sandboxOps is the container port reading the board refreshes from.
type sandboxOps interface {
	GetContainerPorts(taskID string) ([]types.AssignedPort, error)
}

func NewBoardHandler(store *store.Store, configStore *config.ConfigStore, sandboxMgr sandboxOps) *BoardHandler {
	return &BoardHandler{store: store, configStore: configStore, sandboxMgr: sandboxMgr}
}

// HandleBoard returns every task of one project.
func (h *BoardHandler) HandleBoard(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("projectID")
	if _, ok := resolveProject(w, r, h.store); !ok {
		return
	}

	tasks, err := h.store.GetTasksByProject(projectID)
	if err != nil {
		httputil.JSONError(w, http.StatusInternalServerError, "failed to get tasks")
		return
	}
	if tasks == nil {
		tasks = []types.Task{}
	}

	if h.configStore != nil {
		if cfg, err := h.configStore.GetConfig(); err == nil {
			EnrichWorktreeExists(tasks, cfg.WorkspaceDir)
		}
	}

	if h.sandboxMgr != nil {
		for i := range tasks {
			ports, err := h.sandboxMgr.GetContainerPorts(tasks[i].ID)
			if err == nil && ports != nil {
				tasks[i].AssignedPorts = ports
			}
		}
	}

	w.Header().Set("Cache-Control", "no-cache")
	httputil.JSONResponse(w, http.StatusOK, types.Board{Tasks: stream.BrowserRows(tasks)})
}
