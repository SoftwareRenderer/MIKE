package main

// routes: a route registered without a method, and the parser's own
// refusal to read fewer routes than the tree holds.

import (
	"strings"
	"testing"
)

func TestRuleRoutes_FindsEveryRegistrationShape(t *testing.T) {
	withSmallMinGoFiles(t)
	dirty := writeFixture(t, map[string]string{
		"backend/server/routes.go": `package server

func (s *Server) routes() {
	s.mux.HandleFunc("/api/inline", func(w any, r any) {})
	s.mux.HandleFunc("/api/manager", s.gitHandler.HandleCheckout)
	s.mux.HandleFunc("/api/local", s.handleAuthSession)
	s.mux.HandleFunc("POST /api/methoded", s.handlePost)
	s.mux.Handle("/api/plain", http.FileServer(nil))
}
`,
		"backend/server/server.go": `package server

import "mike/backend/api"

type Server struct {
	gitHandler *api.GitHandler
}
`,
		"backend/api/git.go": `package api

import "net/http"

type GitHandler struct{}

func (h *GitHandler) HandleCheckout(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
	}
}
`,
	})
	findings, checked, err := scanRoutes(dirty)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if checked != 5 {
		t.Fatalf("expected 5 routes examined, got %d", checked)
	}
	got := details(findings)
	// Four unprefixed registrations, whatever the handler shape. A matcher that only understood
	// s.field.Method reported 44 missing methods where there were 51 in the real tree.
	for _, want := range []string{"/api/inline", "/api/manager", "/api/local", "/api/plain"} {
		if !contains(got, want) {
			t.Errorf("unprefixed route %s not reported: %v", want, got)
		}
	}
	if contains(got, "/api/methoded") {
		t.Errorf("a route that already carries a method must be clean: %v", got)
	}
	// The dispatch finding must name the handler resolved through the Server struct field, not
	// through a method-name guess.
	if !contains(got, "GitHandler.HandleCheckout dispatches on r.Method") {
		t.Errorf("receiver type not resolved from the Server field: %v", got)
	}
}

func TestMethodBody_FindsAMethodDeclaredInAnotherFile(t *testing.T) {
	withSmallMinGoFiles(t)
	// *Server's methods live in twenty files while the struct lives in one. Resolving a receiver to
	// its declaration file — the obvious implementation — finds nothing for almost every handler, and
	// the rules that read handler bodies then report a clean tree. This is the bug the plural
	// goFilesByType exists to prevent, so a test pins it against regression.
	root := writeFixture(t, map[string]string{
		"backend/server/routes.go": `package server

func (s *Server) routes() {
	s.mux.HandleFunc("/api/messages", s.handleTaskMessages)
}
`,
		"backend/server/server.go": "package server\n\ntype Server struct{ mux any }\n",
		"backend/server/handler_message.go": `package server

import "net/http"

func (s *Server) handleTaskMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		s.deleteMessages(w, r)
	}
}
`,
	})
	findings, _, err := scanRoutes(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if !contains(details(findings), "Server.handleTaskMessages dispatches on r.Method") {
		t.Fatalf("a method in a sibling file was invisible: %v", details(findings))
	}
}

func TestRuleRoutes_RefusesToParseFewerRoutesThanExist(t *testing.T) {
	withSmallMinGoFiles(t)
	// A registration shape the matcher does not know must stop the run. Reporting a smaller debt
	// than exists is the same false "done" the whole gate exists to prevent.
	root := writeFixture(t, map[string]string{
		"backend/server/routes.go": `package server

func (s *Server) routes() {
	s.mux.HandleFunc(registerThroughAVariable)
}
`,
		"backend/server/server.go": "package server\n\ntype Server struct{ mux any }\n",
	})
	_, _, err := scanRoutes(root)
	if err == nil || !strings.Contains(err.Error(), "the matcher is blind") {
		t.Fatalf("expected a blindness failure, got %v", err)
	}
}
