package server

import (
	"encoding/json/v2"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"mike/backend/startup"
)

// TestSandboxDisableFollowsTheDangerZoneGrant gates the disable on the grant the process booted with.
// DANGER_ZONE=1 permits disabling sandboxing and never gates execution, so the grant is the only thing standing
// between the update and an unsandboxed project. The grant is a resolved configuration value here, never this
// test process's environment.
func TestSandboxDisableFollowsTheDangerZoneGrant(t *testing.T) {
	for _, tt := range []struct {
		name       string
		grant      bool
		wantStatus int
		wantErr    string // what the refusal must name; empty means the update landed
	}{
		{"BlockedWithoutDangerZone", false, http.StatusForbidden, "DANGER_ZONE"},
		{"AllowedWithDangerZone", true, http.StatusOK, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := testServerWith(t, func(c *startup.Config) { c.DangerZone = tt.grant })

			dir := t.TempDir()
			initGitRepo(t, dir)
			cookie, csrfToken := loginTestCSRF(t, s)
			netIso := true
			proj := map[string]any{
				"name":                      "sandbox-test-proj",
				"path":                      dir,
				"sandbox_enabled":           true,
				"sandbox_network_isolation": netIso,
			}
			req := testRequest("POST", "/api/projects", proj)
			withAuthCSRF(req, cookie, csrfToken)
			rr := testResponse(t, s, req)
			if rr.Code != http.StatusCreated {
				t.Fatalf("create project: %d %s", rr.Code, rr.Body.String())
			}
			projectID := mustJSON[map[string]any](t, rr.Body)["id"].(string)

			req = testRequest("PUT", "/api/projects/"+projectID, map[string]any{"sandbox_enabled": false})
			withAuthCSRF(req, cookie, csrfToken)
			rr = testResponse(t, s, req)
			if rr.Code != tt.wantStatus {
				t.Fatalf("grant=%v: got %d, want %d: %s", tt.grant, rr.Code, tt.wantStatus, rr.Body.String())
			}

			if tt.wantErr != "" {
				var errResp map[string]any
				json.UnmarshalRead(rr.Body, &errResp)
				errMsg, _ := errResp["error"].(string)
				if !strings.Contains(errMsg, tt.wantErr) {
					t.Fatalf("refusal must name %q, got: %s", tt.wantErr, errMsg)
				}
				return
			}
			if enabled, _ := mustJSON[map[string]any](t, rr.Body)["sandbox_enabled"].(bool); enabled {
				t.Fatal("expected sandbox_enabled to be false")
			}
		})
	}
}

// TestSandboxCreateDisabledBlockedWithoutDangerZone refuses a project created with sandboxing disabled
// with 403 when DANGER_ZONE is not set.
func TestSandboxCreateDisabledBlockedWithoutDangerZone(t *testing.T) {
	s := testServerWith(t, func(c *startup.Config) { c.DangerZone = false })

	dir := t.TempDir()
	initGitRepo(t, dir)
	cookie, csrfToken := loginTestCSRF(t, s)
	proj := map[string]any{
		"name":            "sandbox-test-proj-3",
		"path":            dir,
		"sandbox_enabled": false,
	}
	req := testRequest("POST", "/api/projects", proj)
	withAuthCSRF(req, cookie, csrfToken)
	rr := testResponse(t, s, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden, got %d: %s", rr.Code, rr.Body.String())
	}
	var errResp map[string]any
	json.UnmarshalRead(rr.Body, &errResp)
	errMsg, _ := errResp["error"].(string)
	if !strings.Contains(errMsg, "DANGER_ZONE") {
		t.Fatalf("expected error mentioning DANGER_ZONE, got: %s", errMsg)
	}

	// Enabling sandboxing needs no grant.
	netIso := true
	proj = map[string]any{
		"name":                      "sandbox-test-proj-4",
		"path":                      dir,
		"sandbox_enabled":           true,
		"sandbox_network_isolation": netIso,
	}
	req = testRequest("POST", "/api/projects", proj)
	withAuthCSRF(req, cookie, csrfToken)
	rr = testResponse(t, s, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("create project with sandbox enabled: expected 201, got %d: %s", rr.Code, rr.Body.String())
	}
}

// execOutput runs a command and returns its stdout, failing the test on error.
func execOutput(t *testing.T, cmd string, args ...string) string {
	t.Helper()
	c := exec.Command(cmd, args...)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v: %s", cmd, strings.Join(args, " "), err, out)
	}
	return string(out)
}
