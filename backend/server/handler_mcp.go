package server

import (
	"net/http"

	"mike/backend/config"
	"mike/backend/httputil"
	"mike/backend/mcp"
)

// handleMCPTest dials one MCP server once and answers its reply, or a 4xx when the server cannot be
// reached.
func (s *Server) handleMCPTest(w http.ResponseWriter, r *http.Request) {
	// A frozen registry is refused before the address is dialed.
	if s.settings.RestrictMCP {
		httputil.JSONError(w, http.StatusForbidden, config.ErrMCPLocked.Error())
		return
	}
	var body mcp.TestRequest
	if !httputil.DecodeJSON(w, r, &body) {
		return
	}
	answer, err := s.mcpRegistry.ProbeForm(r.Context(), body)
	if err != nil {
		if r.Context().Err() != nil {
			// The browser gave up mid-dial; writing to a socket nobody is reading reports a fault nobody
			// sees.
			return
		}
		httputil.JSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	httputil.JSONResponse(w, http.StatusOK, answer)
}
