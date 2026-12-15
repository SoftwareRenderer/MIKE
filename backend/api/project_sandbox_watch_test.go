package api

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/types"
)

// doSandboxWatchRequest asks for the build this project already has running.
func doSandboxWatchRequest(t *testing.T, mux *http.ServeMux, projectID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/projects/"+projectID+"/sandbox/build", nil)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func sandboxWatchMux(h *ProjectHandler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/projects/{projectID}/sandbox/build", h.HandleSandboxBuildWatch)
	mux.HandleFunc("/api/projects/{projectID}/sandbox/build/cancel", h.HandleSandboxBuildCancel)
	return mux
}

// TestHandleSandboxBuildWatchAnswersThePreparationTheProjectHolds: the sandbox dialog asks this before it
// draws anything, so the route answers whichever preparation the project holds — an idle project gets its
// own message rather than a fault the screen would show, and a running build gets its statuses in the
// order the preparation produced them. The screen reads its state from the phase and its log from the lines.
func TestHandleSandboxBuildWatchAnswersThePreparationTheProjectHolds(t *testing.T) {
	statuses := make(chan types.SandboxImageStatus, 3)
	statuses <- types.SandboxImageStatus{Phase: types.SandboxImagePhaseBuilding, Image: "localhost/sandbox-p1"}
	statuses <- types.SandboxImageStatus{Phase: types.SandboxImagePhaseBuilding, Line: "step 1/3"}
	statuses <- types.SandboxImageStatus{Phase: types.SandboxImagePhaseDone, Image: "localhost/sandbox-p1"}
	close(statuses)

	cases := []struct {
		name    string
		sandbox *recordingSandbox
		want    int
		check   func(t *testing.T, rr *httptest.ResponseRecorder)
	}{
		{
			name:    "an idle project",
			sandbox: &recordingSandbox{},
			want:    http.StatusNotFound,
			check: func(t *testing.T, rr *httptest.ResponseRecorder) {
				if !strings.Contains(rr.Body.String(), "no sandbox image build is running") {
					t.Errorf("body = %q, want the idle answer", rr.Body.String())
				}
			},
		},
		{
			name:    "a build in flight",
			sandbox: &recordingSandbox{watching: true, watch: statuses},
			want:    http.StatusOK,
			check: func(t *testing.T, rr *httptest.ResponseRecorder) {
				events := readSSEEvents(t, rr.Body)
				if len(events) != 3 {
					t.Fatalf("frames = %v, want the phase, the line and the ending", events)
				}
				if events[0]["phase"] != types.SandboxImagePhaseBuilding || events[0]["image"] != "localhost/sandbox-p1" {
					t.Errorf("first frame = %v, want the phase and the image it is for", events[0])
				}
				if events[1]["line"] != "step 1/3" {
					t.Errorf("second frame = %v, want the build's own line", events[1])
				}
				if events[2]["phase"] != types.SandboxImagePhaseDone {
					t.Errorf("last frame = %v, want %q", events[2], types.SandboxImagePhaseDone)
				}
			},
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			h, projID := testProjectHandler(t)
			h.sandboxMgr = tt.sandbox

			rr := doSandboxWatchRequest(t, sandboxWatchMux(h), projID)
			if rr.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", rr.Code, tt.want, rr.Body.String())
			}
			tt.check(t, rr)
		})
	}
}

// TestHandleSandboxBuildCancelAnswersWhetherItStoppedSomething: a cancel that found no build running asked for
// something that was already true, so it answers instead of failing, and a cancel that stopped a build says so
// once per click.
func TestHandleSandboxBuildCancelAnswersWhetherItStoppedSomething(t *testing.T) {
	for _, tt := range []struct {
		name  string
		stops bool
		want  bool
	}{{"a build in flight", true, true}, {"an idle project", false, false}} {
		t.Run(tt.name, func(t *testing.T) {
			h, projID := testProjectHandler(t)
			fake := &recordingSandbox{cancelled: tt.stops}
			h.sandboxMgr = fake

			req := httptest.NewRequest(http.MethodPost, "/api/projects/"+projID+"/sandbox/build/cancel", nil)
			rr := httptest.NewRecorder()
			sandboxWatchMux(h).ServeHTTP(rr, req)

			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
			}
			var frame buildCancelFrame
			if err := json.Unmarshal(rr.Body.Bytes(), &frame); err != nil {
				t.Fatalf("body = %q, want the cancelled frame: %v", rr.Body.String(), err)
			}
			if frame.Cancelled != tt.want {
				t.Errorf("cancelled = %v, want %v", frame.Cancelled, tt.want)
			}
			if fake.cancelCalls != 1 {
				t.Errorf("the sandbox was asked to cancel %d times, want 1", fake.cancelCalls)
			}
		})
	}
}
