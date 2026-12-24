package api

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mike/backend/git"
	"mike/backend/types"
	"mike/pkg/subproc"
)

// TestHandleCloneStreamsProgress streams clone progress events and finishes with a done
// event carrying the new project.
func TestHandleCloneStreamsProgress(t *testing.T) {
	h, _ := testProjectHandlerGranted(t)
	tmp := t.TempDir()
	src := makeCommittedRepo(t, filepath.Join(tmp, "my-remote-repo"), 20)
	workspace := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	body, _ := json.Marshal(types.CreateProjectRequest{Path: workspace, GitURL: src})
	req := httptest.NewRequest(http.MethodPost, "/api/projects/clone", strings.NewReader(string(body)))
	rr := httptest.NewRecorder()
	h.HandleClone(rr, req)

	if ct := rr.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}

	events := readSSEEvents(t, rr.Body)
	if len(events) == 0 {
		t.Fatal("no SSE events")
	}

	sawProgress := false
	sawReceived := false
	sawRate := false
	lastPct := -1
	var statuses []string
	for i, ev := range events {
		switch ev["type"] {
		case "progress":
			sawProgress = true
			pct, ok := ev["percent"].(float64)
			if !ok {
				t.Fatalf("event %d: percent not a number: %v", i, ev)
			}
			if pct < 0 || pct > 100 {
				t.Fatalf("event %d: percent out of range: %v", i, ev)
			}
			if int(pct) < lastPct {
				t.Fatalf("progress decreased at event %d: %v", i, events)
			}
			lastPct = int(pct)
			if value, exists := ev["received_bytes"]; exists {
				received, ok := value.(float64)
				if !ok || received < 0 {
					t.Fatalf("event %d: invalid received bytes: %v", i, ev)
				}
				sawReceived = true
			}
			if value, exists := ev["bytes_per_second"]; exists {
				rate, ok := value.(float64)
				if !ok || rate < 0 {
					t.Fatalf("event %d: invalid bytes per second: %v", i, ev)
				}
				sawRate = true
			}
		case "status":
			if m, ok := ev["message"].(string); ok {
				statuses = append(statuses, m)
			}
		case "done":
		case "error":
			t.Fatalf("unexpected error event: %v", ev)
		default:
			t.Fatalf("unknown event type: %v", ev)
		}
	}
	if !sawProgress {
		t.Fatal("no progress events")
	}
	if !sawReceived || !sawRate {
		t.Errorf("clone stream did not carry both transfer measurements (received=%v rate=%v)", sawReceived, sawRate)
	}
	// A percentage says how far, never what for: the phase line the percentage came from has to
	// reach the reader as its own frame, or the board can only show a bar with no words.
	if !slices.Contains(statuses, "Receiving objects...") {
		t.Errorf("no status frame named the phase the clone was in (statuses: %v)", statuses)
	}
	if lastPct != 100 {
		t.Fatalf("final progress = %d, want 100", lastPct)
	}
	last := events[len(events)-1]
	if last["type"] != "done" {
		t.Fatalf("last event = %v, want done", last)
	}
	proj, ok := last["project"].(map[string]any)
	if !ok {
		t.Fatalf("done event without project: %v", last)
	}
	if proj["name"] != "my-remote-repo" {
		t.Fatalf("project name = %v", proj["name"])
	}
	wantPath := filepath.Join(workspace, "my-remote-repo")
	if proj["path"] != wantPath {
		t.Fatalf("project path = %v, want %v", proj["path"], wantPath)
	}
	if !git.IsGitRepo(wantPath) {
		t.Fatal("clone target is not a git repository")
	}
	if _, err := h.store.Project(proj["id"].(string)); err != nil {
		t.Fatalf("project not persisted: %v", err)
	}
}

// A clone git itself refuses has to be readable, so the error frame carries git's own lines kept apart.
func TestHandleCloneFailureAnswersWithGitsOwnLines(t *testing.T) {
	h, _ := testProjectHandlerGranted(t)
	tmp := t.TempDir()
	workspace := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	body, _ := json.Marshal(types.CreateProjectRequest{Path: workspace, GitURL: "file://" + filepath.Join(tmp, "no-such-repo")})
	req := httptest.NewRequest(http.MethodPost, "/api/projects/clone", strings.NewReader(string(body)))
	rr := httptest.NewRecorder()
	h.HandleClone(rr, req)

	events := readSSEEvents(t, rr.Body)
	last := events[len(events)-1]
	if last["type"] != "error" {
		t.Fatalf("last event = %v, want an error", last)
	}
	detail, _ := last["detail"].(string)
	if !strings.Contains(detail, "does not appear to be a git repository") {
		t.Errorf("detail = %q, want git's own reason", detail)
	}
	if !strings.Contains(detail, "\n") {
		t.Errorf("detail = %q, want git's lines kept apart", detail)
	}
	projects, err := h.store.ListProjects()
	if err != nil {
		t.Fatalf("list projects: %v", err)
	}
	for _, p := range projects {
		if strings.HasPrefix(p.Path, workspace) {
			t.Errorf("a failed clone stored a project row for %s", p.Path)
		}
	}
}

// The detail is subprocess bytes into a browser: a typed credential is not echoed back, and a verbose
// failure is bounded.
func TestCloneFailureDetailRedactsAndBoundsGitsOutput(t *testing.T) {
	out := "Cloning into '/tmp/w/x'...\n" +
		"fatal: unable to access 'https://someone:sekret@github.com/someone/x/': Authentication failed\n" +
		"some noise\n" +
		"fatal: repository 'https://github.com/someone/x/' not found\n"
	detail := cloneFailureDetail(out)
	if strings.Contains(detail, "sekret") {
		t.Errorf("the credential in the address was echoed back: %q", detail)
	}
	if !strings.Contains(detail, "github.com/someone/x") {
		t.Errorf("the address itself did not survive: %q", detail)
	}
	if !strings.HasSuffix(detail, "not found") {
		t.Errorf("the line that explains the failure did not survive: %q", detail)
	}

	long := strings.Repeat("remote: Counting objects endlessly\n", 4000)
	if got := cloneFailureDetail(long); len(got) > subproc.AnswerTailMax+len("…") {
		t.Errorf("detail = %d bytes, want at most %d", len(got), subproc.AnswerTailMax)
	}

	if got := cloneFailureDetail(""); got != "" {
		t.Errorf("detail of nothing = %q, want nothing", got)
	}
}

// A clone that cannot run answers with one terminal error event naming the cause, and leaves no row
// behind: the board must never hold a project whose files are not there.
func TestHandleCloneRefusesWithOneTerminalErrorNamingTheCause(t *testing.T) {
	cases := []struct {
		name string
		// setup puts the workspace in the state the refusal is about and returns the URL to clone.
		setup func(t *testing.T, tmp, workspace string) string
		want  string // what the error event says
	}{
		{
			name: "the target directory is already there",
			setup: func(t *testing.T, tmp, workspace string) string {
				src := makeCommittedRepo(t, filepath.Join(tmp, "my-remote-repo"), 3)
				if err := os.MkdirAll(filepath.Join(workspace, "my-remote-repo"), 0o755); err != nil {
					t.Fatal(err)
				}
				return src
			},
			want: "already exists",
		},
		{
			name:  "the URL is a git flag",
			setup: func(t *testing.T, tmp, workspace string) string { return "-evil-flag" },
			want:  "dash",
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			h, _ := testProjectHandlerGranted(t)
			tmp := t.TempDir()
			workspace := filepath.Join(tmp, "workspace")
			if err := os.MkdirAll(workspace, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			url := tt.setup(t, tmp, workspace)

			body, _ := json.Marshal(types.CreateProjectRequest{Path: workspace, GitURL: url})
			req := httptest.NewRequest(http.MethodPost, "/api/projects/clone", strings.NewReader(string(body)))
			rr := httptest.NewRecorder()
			h.HandleClone(rr, req)

			events := readSSEEvents(t, rr.Body)
			if len(events) != 1 || events[0]["type"] != "error" {
				t.Fatalf("events = %v, want one terminal error event", events)
			}
			msg, _ := events[0]["message"].(string)
			if !strings.Contains(msg, tt.want) {
				t.Errorf("message = %q, want it to say %q", msg, tt.want)
			}
			projects, err := h.store.ListProjects()
			if err != nil {
				t.Fatalf("list projects: %v", err)
			}
			for _, p := range projects {
				if strings.HasPrefix(p.Path, workspace) {
					t.Errorf("a refused clone stored a project row for %s", p.Path)
				}
			}
		})
	}
}

// floatApprox fails the test unless got is within tol of want.
func floatApprox(t *testing.T, got, want, tol float64) {
	t.Helper()
	if got < want-tol || got > want+tol {
		t.Fatalf("float not approximately equal: got %.6f, want %.6f (tol %.6f)", got, want, tol)
	}
}

// TestHandleCreateCloneRejectsHelperTransport refuses an `ext::` URL with 400 and never
// executes the payload (no canary file), even though git itself would honour it on a host
// that enables protocol.ext.allow.
func TestHandleCreateCloneRejectsHelperTransport(t *testing.T) {
	h, _ := testProjectHandlerGranted(t)
	tmp := t.TempDir()
	canary := filepath.Join(tmp, "pwned")
	workspace := filepath.Join(tmp, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}

	body, _ := json.Marshal(types.CreateProjectRequest{
		Path:   workspace,
		GitURL: "ext::sh -c 'touch " + canary + "'",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/projects", strings.NewReader(string(body)))
	rr := httptest.NewRecorder()
	h.HandleCreate(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", rr.Code, rr.Body.String())
	}
	if _, err := os.Stat(canary); err == nil {
		t.Fatal("ext:: payload executed — the clone source was not validated")
	}
}
