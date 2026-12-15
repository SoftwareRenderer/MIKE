package main

// writeselect: branch-aware GET selection.
//
// A handler registered for GET+POST+DELETE reports the writes in its POST branch as GET writes
// unless the rule follows the dispatch. 22 such false accusations appeared the moment the route table
// gained method prefixes, which is exactly the noise that makes a team ignore a gate — so the shapes
// are pinned individually, including the one where a GET write must still be caught.

import (
	"strings"
	"testing"
)

func TestRuleWriteselect_FindsTheGETThatWrites(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/server/routes.go": `package server

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/projects/{id}/tasks/{id}/diff", s.gitHandler.HandleTaskDiff)
	s.mux.HandleFunc("GET /api/projects/{id}/board", s.boardHandler.HandleBoard)
	s.mux.HandleFunc("POST /api/projects/{id}/tasks", s.taskHandler.HandleList)
}
`,
		"backend/server/server.go": `package server

import "mike/backend/api"

type Server struct {
	gitHandler  *api.GitHandler
	boardHandler *api.BoardHandler
	taskHandler *api.TaskHandler
}
`,
		"backend/api/git.go": `package api

import (
	"net/http"

	"mike/backend/stream"
)

type GitHandler struct{ store any }

func (h *GitHandler) HandleTaskDiff(w http.ResponseWriter, r *http.Request) {
	stream.MaterializeDoneTaskDiff(nil, nil, "", nil)
	h.diffCache.Store("x", "y")
}
`,
		"backend/api/board.go": `package api

import "net/http"

type BoardHandler struct{ store any }

func (h *BoardHandler) HandleBoard(w http.ResponseWriter, r *http.Request) {
	h.store.GetProject("x")
}
`,
		"backend/api/task.go": `package api

import "net/http"

type TaskHandler struct{ store any }

func (h *TaskHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	h.store.CreateTask(nil)
}
`,
	})
	findings, _, err := scanCancellableWrites(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	got := details(findings)
	// A store mutation on a GET route.
	if !contains(got, "MaterializeDoneTaskDiff") && !contains(got, "diffCache.Store") {
		t.Fatalf("the writable GET was not found: %v", got)
	}
	// A POST may write; that is the whole point of the rule's scoping. And a GET that only reads
	// must not be reported — the F19 first pass reported twelve, eleven of them wrong.
	if contains(got, "CreateTask") {
		t.Errorf("a POST write is not a cancellable-GET violation: %v", got)
	}
	if contains(got, "GetProject") {
		t.Errorf("a read-only GET was reported: %v", got)
	}
}

// dispatcherTree is a minimal backend with one handler serving three verbs, written in `shape`.
func dispatcherTree(t *testing.T, shape, where string) string {
	t.Helper()
	var dispatch string
	switch shape {
	case "switch":
		dispatch = `	switch r.Method {
	case http.MethodPost:
		s.store.CreateTask(nil)
		return
	case http.MethodDelete:
		s.store.DeleteTask(nil)
		return
	case http.MethodGet:
` + where + `
		return
	}
`
	case "if":
		dispatch = `	if r.Method == http.MethodPost {
		s.store.CreateTask(nil)
		return
	}
	if r.Method == http.MethodGet {
` + where + `
		return
	}
`
	case "guard":
		dispatch = `	if r.Method == http.MethodPost {
		s.store.CreateTask(nil)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "nope", http.StatusMethodNotAllowed)
		return
	}
` + where + `
`
	}
	return writeTree(t, map[string]string{
		"backend/server/server.go": `package server

type Server struct {
	store *store.Store
}
`,
		"backend/server/routes.go": `package server

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/projects/{projectID}/tasks", s.handleTasks)
	s.mux.HandleFunc("POST /api/projects/{projectID}/tasks", s.handleTasks)
	s.mux.HandleFunc("DELETE /api/projects/{projectID}/tasks", s.handleTasks)
}
`,
		"backend/server/handler.go": `package server

import "net/http"

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
` + dispatch + `}
`,
	})
}

func writeFindings(t *testing.T, root string) []string {
	t.Helper()
	findings, _, err := scanCancellableWrites(root)
	if err != nil {
		t.Fatalf("scanCancellableWrites: %v", err)
	}
	var out []string
	for _, f := range findings {
		out = append(out, f.Detail)
	}
	return out
}

// A write in a non-GET branch must never be reported as a GET write, in any dispatch shape.
func TestWriteselectIgnoresWritesInOtherVerbBranches(t *testing.T) {
	for _, shape := range []string{"switch", "if", "guard"} {
		t.Run(shape, func(t *testing.T) {
			// `where` is a line in the GET path that does not write.
			root := dispatcherTree(t, shape, "	_ = r")
			for _, d := range writeFindings(t, root) {
				if strings.Contains(d, "CreateTask") || strings.Contains(d, "DeleteTask") {
					t.Errorf("%s shape: reported another verb's write: %s", shape, d)
				}
			}
		})
	}
}

// The same tree, with the write moved into the GET path: the rule must find it. Without this the
// ignore-test above could pass because branch extraction returns nothing at all.
func TestWriteselectCatchesAWriteInTheGETBranch(t *testing.T) {
	for _, shape := range []string{"switch", "if", "guard"} {
		t.Run(shape, func(t *testing.T) {
			root := dispatcherTree(t, shape, "	s.store.UpsertTask(nil)")
			var found bool
			for _, d := range writeFindings(t, root) {
				if strings.Contains(d, "UpsertTask") {
					found = true
				}
			}
			if !found {
				t.Errorf("%s shape: a write in the GET branch went unreported (findings=%v)", shape, writeFindings(t, root))
			}
		})
	}
}

// A memo write on a read path is caught by the method name too: a memo writer named `put` is the same write.
func TestWriteselectCatchesACachePutInTheGETBranch(t *testing.T) {
	for _, shape := range []string{"switch", "if", "guard"} {
		t.Run(shape, func(t *testing.T) {
			root := dispatcherTree(t, shape, "	s.diffCache.put(id, value)")
			var found bool
			for _, d := range writeFindings(t, root) {
				if strings.Contains(d, ".diffCache.put(") {
					found = true
				}
			}
			if !found {
				t.Errorf("%s shape: a memo write in the GET branch went unreported (findings=%v)", shape, writeFindings(t, root))
			}
		})
	}
}

// A multi-verb handler with no recognisable dispatch is reported rather than passed: "cannot tell"
// must not read as "clean".
func TestWriteselectReportsAHandlerWhoseGETBranchItCannotFind(t *testing.T) {
	root := writeTree(t, map[string]string{
		"backend/server/server.go": "package server\n\ntype Server struct {\n\tstore *store.Store\n}\n",
		"backend/server/routes.go": `package server

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/odd", s.handleOdd)
	s.mux.HandleFunc("POST /api/odd", s.handleOdd)
}
`,
		"backend/server/handler.go": `package server

import "net/http"

func (s *Server) handleOdd(w http.ResponseWriter, r *http.Request) {
	dispatch(w, r, s.store)
}
`,
	})
	findings := writeFindings(t, root)
	if len(findings) == 0 {
		t.Fatal("a dispatcher the rule cannot read was reported as clean")
	}
	if !strings.Contains(findings[0], "no identifiable GET branch") {
		t.Errorf("expected the cannot-tell finding, got %q", findings[0])
	}
}

// A closure written in routes.go serves exactly the method it was written for. Four closures on one
// path (GET/PUT/PATCH/DELETE on /api/extensions/{id}) share nothing but the path, and keying them by
// path told the rule that each body answers four verbs.
func TestWriteselectTreatsEachInlineClosureAsItsOwnVerb(t *testing.T) {
	root := writeTree(t, map[string]string{
		"backend/server/server.go": "package server\n\ntype Server struct {\n\textHandler *extensions.ExtensionHandler\n}\n",
		"backend/server/routes.go": `package server

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/extensions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleGet(w, r)
	})
	s.mux.HandleFunc("PUT /api/extensions/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.extHandler.HandleUpdate(w, r)
	})
}
`,
	})
	if findings := writeFindings(t, root); len(findings) != 0 {
		t.Fatalf("separate per-method closures reported %v", findings)
	}
}
